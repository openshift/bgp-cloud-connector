#!/usr/bin/env bash
#
# Install OpenShift Virtualization (CNV): subscribe to the stable
# channel of kubevirt-hyperconverged, wait for it to be deployed, and
# pick the virtualization mode the workers can actually run.
#
# The VM spec in the e2e suite (E2E-AWS-09) needs this. It skips itself
# when KubeVirt is absent, so a cluster without this script stays a
# valid place to run the rest of the suite.
#
# Called by hack/ci-e2e-aws-run.sh, only in the job whose env sets
# E2E_INSTALL_CNV=1 -- the metal lane, whose workers have a real
# /dev/kvm. Standalone against a cluster you already have:
#
#   KUBECONFIG=<cluster>/auth/kubeconfig hack/install-cnv.sh
#
# Everything it applies is idempotent, so re-running after a failure
# resumes rather than starts over. It does not uninstall; the operator
# stays for the cluster's lifetime.
#
# Virtualization mode (see CORENET-7782):
#
#   /dev/kvm present on the workers   hardware virtualization, nothing
#                                    to configure. The preferred state.
#   no /dev/kvm                      software emulation, enabled via
#                                    the developerConfiguration/useEmulation
#                                    patch on the HyperConverged CR.
#                                    VMs run but nothing about their
#                                    performance is guaranteed -- a boot
#                                    that takes a minute with KVM can
#                                    take many without it. The e2e suite
#                                    sizes its VM boot timeout for exactly
#                                    that, not for the metal lane.
#
# The live-migration follow-up needs the migration targets to share a
# CPU model. A cluster whose workers are one instance type has that by
# construction, which is why the metal lane does not pin one here.
#
# It gives up after 900s per stage and prints what it last saw, so a
# failure names the thing that never happened rather than the command
# that timed out.

set -o nounset
set -o errexit
set -o pipefail

# shellcheck source=hack/lib/common.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")/lib" && pwd)/common.sh"

cnv_namespace=openshift-cnv

require_cmd oc
require_cluster

csv_wait_secs=900
hco_wait_secs=900

# -------------------------------------------------------------------
# The operator: Namespace + OperatorGroup + Subscription. One apply of
# all three, because none is meaningful alone and a partially-applied
# subscription is what an intermittent failure between three oc calls
# would otherwise leave behind.
# -------------------------------------------------------------------

info "subscribing to kubevirt-hyperconverged (channel stable)"
oc apply -f - <<YAML
apiVersion: v1
kind: Namespace
metadata:
  name: ${cnv_namespace}
---
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: kubevirt-hyperconverged-group
  namespace: ${cnv_namespace}
spec:
  targetNamespaces:
    - ${cnv_namespace}
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: hco-operatorhub
  namespace: ${cnv_namespace}
spec:
  source: redhat-operators
  sourceNamespace: openshift-marketplace
  name: kubevirt-hyperconverged
  channel: stable
  installPlanApproval: Automatic
YAML

# -------------------------------------------------------------------
# The CSV. currentCSV is unset until the catalog resolves the
# subscription, and the CSV itself spends an unbounded while in
# Installing on a cold cluster, so both halves get waited on together.
# -------------------------------------------------------------------

csv_succeeded() {
    local csv phase
    csv="$(oc get subscription hco-operatorhub -n "${cnv_namespace}" \
        -o jsonpath='{.status.currentCSV}' 2>/dev/null)" || return 1
    [[ -n "${csv}" ]] || return 1
    phase="$(oc get csv "${csv}" -n "${cnv_namespace}" \
        -o jsonpath='{.status.phase}' 2>/dev/null)" || return 1
    [[ "${phase}" == "Succeeded" ]] && return 0
    # A CSV that went backwards is not going to come right by waiting.
    [[ "${phase}" == "Failed" ]] && return 2
    return 1
}

info "waiting for the operator's CSV (up to ${csv_wait_secs}s)"
rc=0
wait_until "${csv_wait_secs}" 10 "the CSV to reach Succeeded" csv_succeeded || rc=$?
case ${rc} in
    0) ;;
    2) die "the CNV operator's CSV went Failed" \
           "Last seen phase is printed above. Check the subscription:" \
           "  oc get subscription hco-operatorhub -n ${cnv_namespace} -o yaml" ;;
    *) die "no CSV reached Succeeded in ${csv_wait_secs}s" \
           "Check the marketplace pod and the install plan:" \
           "  oc get csv -n ${cnv_namespace}" \
           "  oc get installplan -n ${cnv_namespace}" ;;
esac
csv="$(oc get subscription hco-operatorhub -n "${cnv_namespace}" \
    -o jsonpath='{.status.currentCSV}')"
ok "operator CSV ready: ${csv}"

# -------------------------------------------------------------------
# The virt stack: one HyperConverged CR, empty spec. HyperConverged is
# create-or-error -- the CR is a singleton the operator owns from the
# moment it exists -- so create ignoring already-exists rather than
# apply, which would fight the operator over fields it filled in.
# -------------------------------------------------------------------

if ! oc get hyperconverged kubevirt-hyperconverged -n "${cnv_namespace}" >/dev/null 2>&1; then
    info "creating the HyperConverged CR"
    oc create -f - <<YAML
apiVersion: hco.kubevirt.io/v1beta1
kind: HyperConverged
metadata:
  name: kubevirt-hyperconverged
  namespace: ${cnv_namespace}
spec: {}
YAML
else
    info "HyperConverged CR already present"
fi

hco_deployed() {
    local avail phase
    avail="$(oc get hyperconverged kubevirt-hyperconverged -n "${cnv_namespace}" \
        -o jsonpath='{.status.conditions[?(@.type=="Available")].status}' 2>/dev/null)" || return 1
    phase="$(oc get kubevirt kubevirt-kubevirt-hyperconverged -n "${cnv_namespace}" \
        -o jsonpath='{.status.phase}' 2>/dev/null)" || return 1
    [[ "${avail}" == "True" && "${phase}" == "Deployed" ]]
}

info "waiting for the virt stack to deploy (up to ${hco_wait_secs}s)"
rc=0
wait_until "${hco_wait_secs}" 10 "HyperConverged to become available" hco_deployed || rc=$?
if (( rc != 0 )); then
    oc get hyperconverged kubevirt-hyperconverged -n "${cnv_namespace}" >&2
    oc -n "${cnv_namespace}" get deployments,pods >&2 || true
    die "HyperConverged did not become Available with KubeVirt Deployed in ${hco_wait_secs}s"
fi
ok "virt stack deployed"

# -------------------------------------------------------------------
# Virtualization mode. A worker without /dev/kvm cannot run hardware
# virtualization whatever CNV wants, so the script asks the nodes -- via
# the allocatable device virt-handler reports, which is a fact about the
# machine rather than a label someone could have set.
#
# The jsonpatch annotation is HCO's supported way to add to its
# otherwise-opinionated spec. Toggling it redeploys virt-handler and
# virt-controller and restarts every virt-launcher, which is fine here:
# nothing has a VM yet.
# -------------------------------------------------------------------

kvm="$(oc get nodes \
    -o jsonpath='{range .items[*]}{.status.allocatable.devices\.kubevirt\.io/kvm}{"\n"}{end}' \
    | grep -v '^$' || true)"

if [[ -n "${kvm}" ]]; then
    info "workers report /dev/kvm: hardware virtualization, nothing to configure"
else
    info "no worker reports /dev/kvm (allocatable is empty on all of them)"
    info "enabling software emulation -- VMs run, their performance is not guaranteed"
    oc annotate hyperconverged kubevirt-hyperconverged -n "${cnv_namespace}" \
        kubevirt.kubevirt.io/jsonpatch='[{"op":"add","path":"/spec/configuration/developerConfiguration/useEmulation","value":true}]' \
        --overwrite
    ok "useEmulation enabled"
fi

oc get kubevirt kubevirt-kubevirt-hyperconverged -n "${cnv_namespace}" \
    -o jsonpath='{range .status.conditions[*]}{.type}={.status} {end}'; echo
ok "OpenShift Virtualization is installed"
