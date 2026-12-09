# KubeVirt VM Testing

KubeVirt VMIs in UDN-enabled namespaces **must** use `l2bridge` binding, not `masquerade`.

The `masquerade` binding installs nftables rules in the virt-launcher pod that drop inbound traffic on UDN interfaces (`ovn-udn1`). This blocks both IPv4 and IPv6 connectivity to the VM from other pods and external hosts.

VM spec (relevant sections):

```yaml
spec:
  domain:
    devices:
      interfaces:
        - name: default
          binding:
            name: l2bridge
  networks:
    - name: default
      pod: {}
```

| Binding | Inbound to VM (UDN) | Outbound from VM |
|---------|---------------------|------------------|
| masquerade | Blocked by nftables | Works |
| bridge | Works | Works |

For a VM migration test using Migration Toolkit for Virtualization (MTV) see [test-mtv-cudn.md](test-mtv-cudn.md).

## Automated VM e2e (E2E-AWS-09)

The suite has an automated VM spec: `E2E-AWS-09` in `test/e2e/aws/aws_e2e_test.go`, with the cloud-neutral VM helpers in `test/e2e/vm.go`. It creates a VM on the advertised CUDN (l2bridge, per the constraint above) and probes it from the external client with the same `/clientip` machinery the netexec pods are probed with — the guest runs a small HTTP server installed by cloud-init, so `CheckAnswers` sees `"<ip>:<port>"` from the VM exactly as from a pod, and the answer's source proves the client's address was not rewritten.

The spec runs only where OpenShift Virtualization is installed; everywhere else it reports `Skipped`. To make a cluster a VM lane:

```
hack/install-cnv.sh          # installs CNV (stable channel); enables useEmulation when no /dev/kvm
make test-e2e-aws <profile>  # E2E-AWS-09 now runs with the rest of the suite
```

In CI, the `e2e-aws-metal-operator` job sets `E2E_INSTALL_CNV=1`, which `hack/ci-e2e-aws-run.sh` turns into that same script, and runs the suite on bare-metal workers (real `/dev/kvm`, and same-CPU nodes for the live-migration spec that follows).
