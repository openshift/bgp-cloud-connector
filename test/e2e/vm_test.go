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
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// vmScheme is what the suites build for the fake client: the standard
// kinds plus the unstructured ones the VM helpers talk to.
func vmScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	for _, gvk := range []schema.GroupVersionKind{
		VirtualMachineGVK, VirtualMachineInstanceGVK, CustomResourceDefinitionGVK,
	} {
		s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	return s
}

// TestVMUserDataIsCloudInitThatStartsTheServer decodes the cloud-init
// payload as its consumer will: YAML into JSON-shaped maps. Heredoc
// assembled from a Go string breaks quietly -- a line one space short
// folds the python into another field, and nothing else fails before
// a VM does, on a cluster, twenty minutes in.
func TestVMUserDataIsCloudInitThatStartsTheServer(t *testing.T) {
	var doc map[string]any
	dec := yamlutil.NewYAMLOrJSONDecoder(bytes.NewReader([]byte(vmUserData())), 4096)
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("userData is not YAML: %v\n%s", err, vmUserData())
	}

	files, ok := doc["write_files"].([]any)
	if !ok || len(files) != 1 {
		t.Fatalf("write_files = %#v, want one file", doc["write_files"])
	}
	file, ok := files[0].(map[string]any)
	if !ok || file["path"] != "/root/clientip.py" {
		t.Fatalf("write_files[0].path = %#v, want /root/clientip.py", files[0])
	}

	// The block scalar stripped the uniform indent: the program starts
	// at the beginning of its first line or python will not run it.
	content, _ := file["content"].(string)
	if !strings.HasPrefix(content, "from http.server import") {
		t.Errorf("the server program does not start a line 0:\n%q", content)
	}
	if !strings.Contains(content,
		`HTTPServer(("0.0.0.0", `+strconv.Itoa(NetexecPort)+`), H).serve_forever()`) {
		t.Errorf("the server program does not listen on %d:\n%s", NetexecPort, content)
	}

	runcmd, ok := doc["runcmd"].([]any)
	if !ok || len(runcmd) != 2 {
		t.Fatalf("runcmd = %#v, want two commands", doc["runcmd"])
	}
	last, _ := runcmd[len(runcmd)-1].(string)
	if !strings.Contains(last, "python3 /root/clientip.py") {
		t.Errorf("the last runcmd does not start the server: %q", last)
	}
	// The password must not expire, or logging in to debug the guest
	// is a password change first.
	if chpasswd, _ := doc["chpasswd"].(map[string]any); chpasswd["expire"] != false {
		t.Errorf("chpasswd = %#v, want expire: false", doc["chpasswd"])
	}
}

// TestEnsureVMBuildsAProxiedVM applies through a fake client, which
// runs the same decode-and-inject path a live cluster does, and reads
// the object back: the binding must be l2bridge (see
// docs/kubevirt-testing.md) or the guest drops every inbound probe.
func TestEnsureVMBuildsAProxiedVM(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(vmScheme(t)).Build()
	ctx := context.Background()

	if err := EnsureVM(ctx, c, "app1", map[string]string{"bgp_router": "true"}); err != nil {
		t.Fatalf("EnsureVM: %v", err)
	}
	if err := EnsureVM(ctx, c, "app1", map[string]string{"bgp_router": "true"}); err != nil {
		t.Fatalf("EnsureVM on an existing VM should adopt, not fail: %v", err)
	}

	vm := &unstructured.Unstructured{}
	vm.SetGroupVersionKind(VirtualMachineGVK)
	if err := c.Get(ctx, client.ObjectKey{Name: VMName, Namespace: "app1"}, vm); err != nil {
		t.Fatalf("reading the VM back: %v", err)
	}

	if runStrategy, _, _ := unstructured.NestedString(vm.Object, "spec", "runStrategy"); runStrategy != "Always" {
		t.Errorf("runStrategy = %q, want Always", runStrategy)
	}
	if eviction, _, _ := unstructured.NestedString(vm.Object,
		"spec", "template", "spec", "evictionStrategy"); eviction != "LiveMigrate" {
		t.Errorf("evictionStrategy = %q, want LiveMigrate", eviction)
	}
	// The list-valued pieces -- interfaces, networks, volumes -- are
	// read structurally off the marshalled object, which is the exact
	// bytes a live cluster would receive. The top level is the VM
	// itself, so the path into the template carries two "spec" hops.
	var stored struct {
		Spec struct {
			Template struct {
				Spec struct {
					NodeSelector map[string]string `json:"nodeSelector"`
					Networks     []struct {
						Name string    `json:"name"`
						Pod  *struct{} `json:"pod"`
					} `json:"networks"`
					Domain struct {
						Devices struct {
							Interfaces []struct {
								Name    string `json:"name"`
								Binding struct {
									Name string `json:"name"`
								} `json:"binding"`
							} `json:"interfaces"`
						} `json:"devices"`
					} `json:"domain"`
					Volumes []struct {
						Name          string `json:"name"`
						ContainerDisk *struct {
							Image string `json:"image"`
						} `json:"containerDisk"`
						CloudInitNoCloud *struct {
							UserData string `json:"userData"`
						} `json:"cloudInitNoCloud"`
					} `json:"volumes"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	raw, err := vm.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("the VM is not the shape KubeVirt expects: %v\n%s", err, raw)
	}

	guest := stored.Spec.Template.Spec
	if got := guest.NodeSelector; len(got) != 1 || got["bgp_router"] != "true" {
		t.Errorf("nodeSelector = %v, want the router selector verbatim", got)
	}
	if len(guest.Networks) != 1 ||
		guest.Networks[0].Name != "default" ||
		guest.Networks[0].Pod == nil {
		t.Errorf("networks = %#v, want one pod network named default", guest.Networks)
	}
	ifaces := guest.Domain.Devices.Interfaces
	if len(ifaces) != 1 || ifaces[0].Name != "default" || ifaces[0].Binding.Name != "l2bridge" {
		t.Errorf("interfaces = %#v, want default on l2bridge\nbytes as stored:\n%s", ifaces, raw)
	}
	if len(guest.Volumes) != 2 ||
		guest.Volumes[0].ContainerDisk == nil ||
		guest.Volumes[0].ContainerDisk.Image != vmImage ||
		guest.Volumes[1].CloudInitNoCloud == nil {
		t.Errorf("volumes = %#v, want a containerDisk of %q and a cloudinit", guest.Volumes, vmImage)
	}
	if ud := guest.Volumes[1].CloudInitNoCloud.UserData; !strings.Contains(ud, "clientip.py") {
		t.Errorf("userData does not install the server:\n%s\nbytes as stored:\n%s", ud, raw)
	}
}

// TestKubeVirtInstalledGatesOnAnEstablishedCRD: skipping is the whole
// compatibility story for jobs without CNV, so the gate has to see a
// half-installed operator as absent rather than try it anyway.
func TestKubeVirtInstalledGatesOnAnEstablishedCRD(t *testing.T) {
	crd := func(condition string) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(CustomResourceDefinitionGVK)
		obj.SetName(vmiCRDName)
		obj.Object["status"] = map[string]any{"conditions": []any{map[string]any{
			"type":   "Established",
			"status": condition,
		}}}
		return obj
	}

	bare := func() *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(CustomResourceDefinitionGVK)
		obj.SetName(vmiCRDName)
		return obj
	}

	for _, tc := range []struct {
		name string
		objs []client.Object
		want bool
	}{
		{"no CRD at all", nil, false},
		{"CRD without status yet", []client.Object{bare()}, false},
		{"established", []client.Object{crd("True")}, true},
		{"not established", []client.Object{crd("False")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(vmScheme(t)).WithObjects(tc.objs...).Build()
			if got := KubeVirtInstalled(context.Background(), c); got != tc.want {
				t.Errorf("KubeVirtInstalled = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestVMAddressReadsTheLauncherPod: the address comes from the OVN
// annotation of the ready launcher, exactly like a netexec pod's, and
// a launcher that is not serving yet does not count.
func TestVMAddressReadsTheLauncherPod(t *testing.T) {
	launcher := func(ready bool) *corev1.Pod {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "virt-launcher-bgp-vm-0",
				Namespace: "app1",
				Labels:    map[string]string{vmLauncherLabel: VMName},
				Annotations: map[string]string{"k8s.ovn.org/pod-networks": `{"app1/cluster-udn-prod":` +
					`{"ip_addresses":["10.100.0.42/16"],"role":"primary"}}`},
			},
			Spec:   corev1.PodSpec{NodeName: "worker-b"},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}},
		}
	}

	c := fake.NewClientBuilder().WithScheme(vmScheme(t)).WithObjects(launcher(true)).Build()
	addr, node, err := VMAddress(context.Background(), c, "app1")
	if err != nil {
		t.Fatalf("VMAddress: %v", err)
	}
	if addr != "10.100.0.42" || node != "worker-b" {
		t.Errorf("VMAddress = %q, %q; want 10.100.0.42 on worker-b", addr, node)
	}

	c = fake.NewClientBuilder().WithScheme(vmScheme(t)).WithObjects(launcher(false)).Build()
	if _, _, err := VMAddress(context.Background(), c, "app1"); err == nil {
		t.Error("VMAddress should wait for a ready launcher, not report a guest that is still booting")
	}
}

// TestDeleteVMKeepsErroringWhileTheInstanceLingers: the VM's instance
// goes away on the operator's time, not the caller's, and a cleanup
// that returned while it was still up would let the next spec delete
// the network out from under a running guest.
func TestDeleteVMKeepsErroringWhileTheInstanceLingers(t *testing.T) {
	ctx := context.Background()

	vm := &unstructured.Unstructured{}
	vm.SetGroupVersionKind(VirtualMachineGVK)
	vm.SetName(VMName)
	vm.SetNamespace("app1")

	vmi := &unstructured.Unstructured{}
	vmi.SetGroupVersionKind(VirtualMachineInstanceGVK)
	vmi.SetName(VMName)
	vmi.SetNamespace("app1")

	// No instance: the VM delete is the whole story.
	c := fake.NewClientBuilder().WithScheme(vmScheme(t)).WithObjects(vm).Build()
	if err := DeleteVM(ctx, c, "app1"); err != nil {
		t.Fatalf("DeleteVM with no VMI: %v", err)
	}

	// Instance still up: keep erroring. The fake client has no
	// owner cascade, which is exactly the linger being described.
	c = fake.NewClientBuilder().WithScheme(vmScheme(t)).WithObjects(vm, vmi).Build()
	if err := DeleteVM(ctx, c, "app1"); err == nil {
		t.Fatal("DeleteVM reported done while the VMI is still present")
	}

	// Once the instance is gone the answer is done, VM already or not.
	c = fake.NewClientBuilder().WithScheme(vmScheme(t)).Build()
	if err := DeleteVM(ctx, c, "app1"); err != nil {
		t.Fatalf("DeleteVM with nothing to delete: %v", err)
	}
}
