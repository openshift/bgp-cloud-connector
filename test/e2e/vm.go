/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The VM half of the data-plane check: a KubeVirt VM on the advertised
// network, answering the probe with the same /clientip reply netexec
// gives, so the client machinery and CheckAnswers treat it exactly
// like a pod.
//
// KubeVirt is an option a run may not have -- only the VM lane
// installs it, so whether it is there decides run versus skip. The
// specs make that decision through KubeVirtInstalled in a BeforeAll.
//
// The VM runs a containerDisk image rather than a PVC boot source: no
// CDI import to wait on, and it is live-migratable from the start for
// the migration spec this one leaves room for.

const (
	// VMName is the VirtualMachine and VirtualMachineInstance name.
	VMName = "bgp-vm"

	// vmImage is the guest: CNV QE's Fedora test image, publicly
	// pullable. It carries cloud-init and python3 (cloud-init needs it,
	// and the /clientip server is python), and iperf3, which the
	// migration spec wants and this one does not use.
	vmImage = "quay.io/openshift-cnv/qe-cnv-tests-fedora:41"

	// vmiCRDName is the CRD whose presence decides whether the VM specs
	// run. The CRD rather than a deployment: what the specs need is the
	// API, and the CRD is what "the API exists" is.
	vmiCRDName = "virtualmachineinstances.kubevirt.io"

	// vmLauncherLabel is the virt-launcher pod label naming the VMI it
	// launches.
	vmLauncherLabel = "kubevirt.io/domain"

	// vmCloudInitIndex is the position of the cloudInitNoCloud volume
	// in the manifest below; the userData is set onto it after decoding.
	vmCloudInitIndex = 1
)

// VirtualMachineGVK and VirtualMachineInstanceGVK are what the specs
// and this file read and write KubeVirt objects as. The suites
// register them as unstructured types, like every kind the repo does
// not import.
var (
	VirtualMachineGVK = schema.GroupVersionKind{
		Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachine",
	}
	VirtualMachineInstanceGVK = schema.GroupVersionKind{
		Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineInstance",
	}
	CustomResourceDefinitionGVK = schema.GroupVersionKind{
		Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition",
	}
)

// KubeVirtInstalled reports whether KubeVirt's VMI API is established
// on the cluster. A CRD that is still being created does not count:
// a spec that ran against a half-installed CNV would fail rather than
// skip, which is the hard way to learn the operator is mid-install.
func KubeVirtInstalled(ctx context.Context, c client.Client) bool {
	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(CustomResourceDefinitionGVK)
	if err := c.Get(ctx, client.ObjectKey{Name: vmiCRDName}, crd); err != nil {
		return false
	}
	conditions, found, err := unstructured.NestedSlice(crd.Object, "status", "conditions")
	if err != nil || !found {
		return false
	}
	for _, raw := range conditions {
		cond, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if t, _, _ := unstructured.NestedString(cond, "type"); t != "Established" {
			continue
		}
		if s, _, _ := unstructured.NestedString(cond, "status"); s == "True" {
			return true
		}
	}
	return false
}

// vmManifest is the VirtualMachine the specs run, kept in manifest
// shape because the one load-bearing, non-obvious line -- the l2bridge
// binding, which a UDN guest must use (masquerade's nftables rules in
// virt-launcher drop inbound traffic on a UDN interface; see
// docs/kubevirt-testing.md) -- stays diffable against the reference
// manifests on CORENET-7783 that way.
//
// evictionStrategy is for the migration spec that follows; without it
// a VM is not live-migratable at all, and retrofitting it would change
// what the connectivity spec had been proving.
//
// pod: {} is the whole point: in a namespace whose primary network is
// the CUDN, a plain pod network interface -- the only way a VM can be
// on it at all -- is the CUDN, so the guest's address is advertised
// over BGP by the operator like any pod's.
const vmManifest = `
apiVersion: kubevirt.io/v1
kind: VirtualMachine
metadata:
  name: bgp-vm
spec:
  runStrategy: Always
  template:
    metadata:
      labels:
        kubevirt.io/domain: bgp-vm
    spec:
      evictionStrategy: LiveMigrate
      domain:
        cpu:
          cores: 1
        memory:
          guest: 2Gi
        devices:
          disks:
            - name: rootdisk
              disk:
                bus: virtio
            - name: cloudinit
              disk:
                bus: virtio
          interfaces:
            - name: default
              binding:
                name: l2bridge
          rng: {}
      networks:
        - name: default
          pod: {}
      volumes:
        - name: rootdisk
          containerDisk:
            image: quay.io/openshift-cnv/qe-cnv-tests-fedora:41
        - name: cloudinit
          cloudInitNoCloud:
            userData: ''
`

// clientipServer is the guest-side program answering the probe.
// netexec's /clientip replies with the request's source "<ip>:<port>"
// as the pod saw it, and CheckAnswers compares that against the
// client's own address; one guest playing the same part lets a VM be
// probed by the exact machinery the pods are probed with. python,
// because cloud-init already requires it -- no package install, no
// egress needed.
//
// HTTP/1.0 by http.server's default, so the end of the body is the
// close of the connection and no Content-Length arithmetic is needed.
const clientipServer = `
from http.server import BaseHTTPRequestHandler, HTTPServer

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        body = ("%s:%s" % self.client_address[:2]).encode()
        self.send_response(200)
        self.end_headers()
        self.wfile.write(body)

HTTPServer(("0.0.0.0", CLIENTIP_PORT), H).serve_forever()
`

// vmUserData builds the cloud-init payload: write the server to a file
// -- a block scalar, where the uniform indent of every line up to
// cloud-init's own strip is the whole trick -- then start it from
// runcmd as one quoted shell line, where no YAML plain-scalar rule can
// misread a redirect or a backgrounding ampersand. The firewall not
// being there to stop the probe is worth one line: a stock Fedora
// cloud image runs one, and the probe would time out rather than say
// why.
func vmUserData() string {
	// Substituted with a search-and-replace rather than a format verb:
	// the server program is python, its own %s belongs to python, and a
	// format string that happened to contain another language's verbs
	// is how a build breaks over a string it never meant to print.
	server := strings.Replace(clientipServer, "CLIENTIP_PORT",
		strconv.Itoa(NetexecPort), 1)

	var b strings.Builder
	for _, line := range strings.Split(strings.TrimSpace(server), "\n") {
		fmt.Fprintf(&b, "      %s\n", line)
	}
	return fmt.Sprintf(`#cloud-config
password: fedora
chpasswd: { expire: false }
write_files:
  - path: /root/clientip.py
    content: |
%s
runcmd:
  - "systemctl stop firewalld 2>/dev/null || true"
  - "nohup python3 /root/clientip.py >/var/log/clientip-server.log 2>&1 &"
`, b.String())
}

// EnsureVM creates the VM the data-plane check runs, in the advertised
// network's namespace, pinned to the nodes the caller selects -- the
// BGP speakers, for the connectivity specs, because a VM on a
// non-forwarding interface is unreachable through no fault of its own.
//
// A VM that already exists is left exactly as it is, like CreateOrReuse
// for the CRs, so a re-run against a live estate adopts rather than
// re-creates.
func EnsureVM(ctx context.Context, c client.Client, namespace string, nodeSelector map[string]string) error {
	vm := &unstructured.Unstructured{}
	decoder := yamlutil.NewYAMLOrJSONDecoder(
		bytes.NewReader([]byte(vmManifest)), 4096)
	if err := decoder.Decode(vm); err != nil {
		return fmt.Errorf("decoding the built-in VM manifest: %w", err)
	}
	vm.SetGroupVersionKind(VirtualMachineGVK)
	vm.SetNamespace(namespace)

	// userData is dropped into the manifest's cloudinit volume after
	// decoding, through NestedFieldNoCopy and plain type assertions:
	// in this apimachinery, NestedSlice and NestedMap hand back deep
	// copies, and writing through them would set the field on a tree
	// nobody ever looks at again -- exactly what a test here caught.
	volumesAny, found, err := unstructured.NestedFieldNoCopy(vm.Object,
		"spec", "template", "spec", "volumes")
	if err != nil || !found {
		return fmt.Errorf("the built-in VM manifest has no volumes: found=%v err=%v", found, err)
	}
	volumes, ok := volumesAny.([]any)
	if !ok || len(volumes) <= vmCloudInitIndex {
		return fmt.Errorf("the built-in VM manifest's volumes are %T (len %d), not long enough for %d",
			volumesAny, len(volumes), vmCloudInitIndex)
	}
	volume, ok := volumes[vmCloudInitIndex].(map[string]any)
	if !ok || volume["name"] != "cloudinit" {
		return fmt.Errorf("the built-in VM manifest's volume %d is %q, not \"cloudinit\"",
			vmCloudInitIndex, volume["name"])
	}
	cloudInitAny, found, err := unstructured.NestedFieldNoCopy(volume, "cloudInitNoCloud")
	if err != nil || !found {
		return fmt.Errorf("the built-in VM manifest's cloudinit volume has no cloudInitNoCloud: found=%v err=%v", found, err)
	}
	cloudInit, ok := cloudInitAny.(map[string]any)
	if !ok {
		return fmt.Errorf("the built-in VM manifest's cloudInitNoCloud is %T, not a map", cloudInitAny)
	}
	cloudInit["userData"] = vmUserData()
	if len(nodeSelector) > 0 {
		if err := unstructured.SetNestedStringMap(vm.Object, nodeSelector,
			"spec", "template", "spec", "nodeSelector"); err != nil {
			return fmt.Errorf("setting nodeSelector: %w", err)
		}
	}
	if err := c.Create(ctx, vm); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return err
	}
	return nil
}

// VMAddress returns the VM's address on its primary network and the
// node its launcher runs on. It errors rather than waits -- the callers
// poll with Eventually, which is where the timeout belongs.
//
// The address comes from the launcher pod's OVN annotation, the same
// source as the netexec pods: the guest's lease reported to the pod
// network. KubeVirt also carries it on the VMI's
// status.interfaces[].ipAddress, but the annotation is the suite's
// established way to say "the address on the UDN, not the default
// network", and it stays one code path for pods and VMs.
//
// The guest counts as up only once its interface has an address,
// because the probe needs the server, not the emulator: a VM can be
// Running and still seconds away from listening.
func VMAddress(ctx context.Context, c client.Client, namespace string) (address, launcherNode string, err error) {
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(namespace),
		client.MatchingLabels{vmLauncherLabel: VMName}); err != nil {
		return "", "", err
	}
	var launcher *corev1.Pod
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp != nil || !podReady(pod) {
			continue
		}
		launcher = pod
		break
	}
	if launcher == nil {
		return "", "", fmt.Errorf("no ready virt-launcher pod for %s in %s yet", VMName, namespace)
	}
	addr, err := primaryNetworkAddress(launcher)
	if err != nil {
		return "", "", err
	}
	return addr, launcher.Spec.NodeName, nil
}

// DeleteVM removes the VM and its instance, and keeps erroring until
// the instance is gone: a later spec's cleanup should not have to
// delete the network out from under a VM nobody remembered. Call it
// from an Eventually inside a DeferCleanup.
func DeleteVM(ctx context.Context, c client.Client, namespace string) error {
	vm := &unstructured.Unstructured{}
	vm.SetGroupVersionKind(VirtualMachineGVK)
	vm.SetName(VMName)
	vm.SetNamespace(namespace)
	if err := c.Delete(ctx, vm); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	vmi := &unstructured.Unstructured{}
	vmi.SetGroupVersionKind(VirtualMachineInstanceGVK)
	err := c.Get(ctx, client.ObjectKey{Name: VMName, Namespace: namespace}, vmi)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("vmi %s is still present; the launcher is shutting down", VMName)
}
