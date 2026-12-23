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

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	networkingapi "github.com/openshift/bgp-cloud-connector/api/v1beta1"
)

func routingTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		panic(err)
	}
	if err := networkingapi.AddToScheme(s); err != nil {
		panic(err)
	}

	s.AddKnownTypeWithName(ClusterUDNGVK.GroupVersion().WithKind("ClusterUserDefinedNetwork"), &unstructured.Unstructured{})
	s.AddKnownTypeWithName(ClusterUDNGVK.GroupVersion().WithKind("ClusterUserDefinedNetworkList"), &unstructured.UnstructuredList{})
	s.AddKnownTypeWithName(RouteAdvertisementsGVK.GroupVersion().WithKind("RouteAdvertisements"), &unstructured.Unstructured{})
	s.AddKnownTypeWithName(RouteAdvertisementsGVK.GroupVersion().WithKind("RouteAdvertisementsList"), &unstructured.UnstructuredList{})
	return s
}

func newTestBGPRouting() *networkingapi.BGPRouting {
	return &networkingapi.BGPRouting{
		ObjectMeta: metav1.ObjectMeta{
			Name: "prod",
		},
		Spec: networkingapi.BGPRoutingSpec{
			Network: &networkingapi.NetworkConfig{
				Name:    "prod",
				Subnets: []string{"10.100.0.0/16"},
			},
		},
	}
}

func newReadyBGPCloudConfiguration() *networkingapi.BGPCloudConfiguration {
	return &networkingapi.BGPCloudConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: networkingapi.BGPCloudConfigurationSpec{
			Platform: networkingapi.PlatformManual,
			BGP: networkingapi.BGPConfig{
				LocalASN:          65001,
				LivenessDetection: networkingapi.LivenessDetectionBGPKeepalive,
				PeerGroups: []networkingapi.PeerGroup{
					{
						NodeSelector: map[string]string{"bgp_router_subnet": "1"},
						Neighbors:    []networkingapi.BGPNeighbor{{Address: "10.0.1.47", RemoteASN: 64512}},
					},
				},
			},
			RouterNodeSelector: map[string]string{"bgp_router": "true"},
		},
		Status: networkingapi.BGPCloudConfigurationStatus{
			Phase: networkingapi.PhaseReady,
		},
	}
}

func TestRoutingReconcile_FullReconcile(t *testing.T) {
	routing := newTestBGPRouting()
	routing.Generation = 1
	config := newReadyBGPCloudConfiguration()
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "app1",
			Labels: map[string]string{
				LabelPrimaryUDN: "",
				LabelClusterUDN: "prod",
			},
		},
	}

	const cudnUID = types.UID("provisioned-cudn-uid")
	failAdvertisement := true
	s := routingTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(routing, config, ns).
		WithStatusSubresource(routing, config).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				switch obj.GetObjectKind().GroupVersionKind() {
				case ClusterUDNGVK:
					obj.SetUID(cudnUID)
				case RouteAdvertisementsGVK:
					if failAdvertisement {
						return errors.New("test RouteAdvertisements create failure")
					}
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).Build()

	r := &BGPRoutingReconciler{Client: c, Scheme: s}

	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(routing)}
	updated := &networkingapi.BGPRouting{}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), req.NamespacedName, updated); err != nil {
		t.Fatal(err)
	}
	wantNetwork := networkingapi.ResolvedRoutingNetwork{
		Name: "cluster-udn-prod", UID: string(cudnUID), Role: primaryNetworkRole, Topology: layer2Topology,
	}
	if updated.Status.Phase != networkingapi.PhaseDegraded || updated.Status.RouteAdvertisementsRef != nil ||
		updated.Status.NetworkRef == nil || *updated.Status.NetworkRef != wantNetwork ||
		updated.Status.ObservedGeneration != routing.Generation {
		t.Fatalf("unexpected status when advertisement creation fails: %+v", updated.Status)
	}

	failAdvertisement = false
	result, err := r.Reconcile(t.Context(), req)
	if err != nil {
		t.Fatalf("reconcile error: %v", err)
	}
	if result.RequeueAfter != 5*time.Minute {
		t.Errorf("expected 5m resync requeue, got %v", result.RequeueAfter)
	}

	if err := c.Get(context.Background(), types.NamespacedName{Name: "prod"}, updated); err != nil {
		t.Fatalf("failed to get updated BGPRouting: %v", err)
	}
	if updated.Status.Phase != networkingapi.PhaseReady {
		t.Errorf("expected Ready, got %s", updated.Status.Phase)
	}
	if updated.Status.NetworkRef == nil || *updated.Status.NetworkRef != wantNetwork ||
		updated.Status.RouteAdvertisementsRef == nil || updated.Status.RouteAdvertisementsRef.Name != RouteAdvertisementName {
		t.Fatalf("unexpected provisioning references: %+v", updated.Status)
	}
	// 2 per-step conditions + the 3 aggregate summary conditions.
	if len(updated.Status.Conditions) != 5 {
		t.Errorf("expected 5 conditions, got %d", len(updated.Status.Conditions))
	}
	assertSummary(t, updated.Status.Conditions, metav1.ConditionTrue, metav1.ConditionFalse, metav1.ConditionFalse)

	// Verify ClusterUDN created
	cudn := &unstructured.Unstructured{}
	cudn.SetGroupVersionKind(ClusterUDNGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster-udn-prod"}, cudn); err != nil {
		t.Fatalf("ClusterUDN not created: %v", err)
	}

	// Verify RouteAdvertisements created
	ra := &unstructured.Unstructured{}
	ra.SetGroupVersionKind(RouteAdvertisementsGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: RouteAdvertisementName}, ra); err != nil {
		t.Fatalf("RouteAdvertisements not created: %v", err)
	}
}

func TestRoutingReconcile_CUDNFailureMakesRoutingUnavailable(t *testing.T) {
	routing := newTestBGPRouting()
	routing.Finalizers = []string{RoutingFinalizerName}
	config := newReadyBGPCloudConfiguration()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "app1",
		Labels: map[string]string{LabelPrimaryUDN: "", LabelClusterUDN: "prod"},
	}}

	s := routingTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(routing, config, ns).
		WithStatusSubresource(routing, config).
		Build()
	if _, err := EnsureClusterUDN(context.Background(), c, routing); err != nil {
		t.Fatalf("ensure CUDN: %v", err)
	}
	cudn := &unstructured.Unstructured{}
	cudn.SetGroupVersionKind(ClusterUDNGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: ClusterUDNNamePrefix + "prod"}, cudn); err != nil {
		t.Fatalf("get CUDN: %v", err)
	}
	if err := unstructured.SetNestedSlice(cudn.Object, []interface{}{
		map[string]interface{}{
			"type":    "NetworkCreated",
			"status":  "False",
			"reason":  "NetworkAttachmentDefinitionSyncError",
			"message": "invalid primary network state for namespace app-partial",
		},
	}, "status", "conditions"); err != nil {
		t.Fatalf("set CUDN status: %v", err)
	}
	if err := c.Update(context.Background(), cudn); err != nil {
		t.Fatalf("update CUDN status: %v", err)
	}

	r := &BGPRoutingReconciler{Client: c, Scheme: s}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "prod"}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	updated := &networkingapi.BGPRouting{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "prod"}, updated); err != nil {
		t.Fatalf("get routing: %v", err)
	}
	if updated.Status.Phase != networkingapi.PhaseDegraded {
		t.Fatalf("phase = %s, want Degraded", updated.Status.Phase)
	}
	assertSummary(t, updated.Status.Conditions, metav1.ConditionFalse, metav1.ConditionFalse, metav1.ConditionTrue)
	condition := meta.FindStatusCondition(updated.Status.Conditions, networkingapi.ConditionNetworkCreated)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != ReasonCUDNFailed {
		t.Fatalf("NetworkCreated condition = %#v, want False/%s", condition, ReasonCUDNFailed)
	}
	if !strings.Contains(condition.Message, "NetworkAttachmentDefinitionSyncError") {
		t.Errorf("NetworkCreated message = %q, want CUDN failure reason", condition.Message)
	}
}

// TestRoutingReconcile_DegradedMessageFitsTheCondition: a ClusterUDN failure
// whose message is longer than the API's 32768-byte condition message limit
// must still produce a BGPRouting status the API accepts.
func TestRoutingReconcile_DegradedMessageFitsTheCondition(t *testing.T) {

	routing := newTestBGPRouting()
	routing.Finalizers = []string{RoutingFinalizerName}
	config := newReadyBGPCloudConfiguration()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "app1",
		Labels: map[string]string{LabelPrimaryUDN: "", LabelClusterUDN: "prod"},
	}}

	s := routingTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(routing, config, ns).
		WithStatusSubresource(routing, config).
		Build()
	if err := EnsureClusterUDN(context.Background(), c, routing); err != nil {
		t.Fatalf("ensure CUDN: %v", err)
	}

	cudn := &unstructured.Unstructured{}
	cudn.SetGroupVersionKind(ClusterUDNGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: ClusterUDNNamePrefix + "prod"}, cudn); err != nil {
		t.Fatalf("get CUDN: %v", err)
	}

	if err := unstructured.SetNestedSlice(cudn.Object, []interface{}{
		map[string]interface{}{
			"type":    "NetworkCreated",
			"status":  "False",
			"reason":  "NetworkAttachmentDefinitionSyncError",
			"message": strings.Repeat("invalid primary network state for namespace app-partial; ", 700),
		},
	}, "status", "conditions"); err != nil {
		t.Fatalf("set CUDN status: %v", err)
	}

	if err := c.Update(context.Background(), cudn); err != nil {
		t.Fatalf("update CUDN status: %v", err)
	}

	r := &BGPRoutingReconciler{Client: c, Scheme: s}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "prod"}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	updated := &networkingapi.BGPRouting{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "prod"}, updated); err != nil {
		t.Fatalf("get routing: %v", err)
	}

	if updated.Status.Phase != networkingapi.PhaseDegraded {
		t.Fatalf("phase = %s, want Degraded", updated.Status.Phase)
	}

	for _, cond := range updated.Status.Conditions {
		if len(cond.Message) > maxConditionMessage {
			t.Errorf("%s message is %d bytes, over the %d-byte limit", cond.Type, len(cond.Message), maxConditionMessage)
		}
	}

	cond := meta.FindStatusCondition(updated.Status.Conditions, networkingapi.ConditionNetworkCreated)
	if cond == nil || cond.Reason != ReasonCUDNFailed {
		t.Fatalf("NetworkCreated = %#v, want reason %s", cond, ReasonCUDNFailed)
	}

	if !strings.Contains(cond.Message, "NetworkAttachmentDefinitionSyncError") {
		t.Errorf("NetworkCreated message lost the failure reason: %q", cond.Message[:min(len(cond.Message), 200)])
	}

	// A cut lands at most three bytes short of the limit, backing off to a
	// rune boundary; anything shorter has lost text it had room for.
	if len(cond.Message) < maxConditionMessage-3 {
		t.Errorf("%s message is %d bytes, want it cut at the %d-byte limit", cond.Type, len(cond.Message), maxConditionMessage)
	}
}

func TestRoutingReconcile_RepeatedReconcile_DoesNotRewriteSharedRouteAdvertisements(t *testing.T) {
	config := newReadyBGPCloudConfiguration()
	routingProd := newTestBGPRouting()
	routingStaging := &networkingapi.BGPRouting{
		ObjectMeta: metav1.ObjectMeta{Name: "staging"},
		Spec: networkingapi.BGPRoutingSpec{
			Network: &networkingapi.NetworkConfig{Name: "staging", Subnets: []string{"10.200.0.0/16"}},
		},
	}
	nsProd := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "app1", Labels: map[string]string{LabelPrimaryUDN: "", LabelClusterUDN: "prod"}},
	}
	nsStaging := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "app2", Labels: map[string]string{LabelPrimaryUDN: "", LabelClusterUDN: "staging"}},
	}

	s := routingTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(routingProd, routingStaging, config, nsProd, nsStaging).
		WithStatusSubresource(routingProd, routingStaging, config).
		Build()

	r := &BGPRoutingReconciler{Client: c, Scheme: s}

	prodReq := reconcile.Request{NamespacedName: types.NamespacedName{Name: "prod"}}
	stagingReq := reconcile.Request{NamespacedName: types.NamespacedName{Name: "staging"}}

	// Drive both CRs to Ready with a single shared RouteAdvertisements object.
	_, _ = r.Reconcile(context.Background(), prodReq)
	if _, err := r.Reconcile(context.Background(), prodReq); err != nil {
		t.Fatalf("prod reconcile error: %v", err)
	}
	_, _ = r.Reconcile(context.Background(), stagingReq)
	if _, err := r.Reconcile(context.Background(), stagingReq); err != nil {
		t.Fatalf("staging reconcile error: %v", err)
	}

	ra := &unstructured.Unstructured{}
	ra.SetGroupVersionKind(RouteAdvertisementsGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: RouteAdvertisementName}, ra); err != nil {
		t.Fatalf("RouteAdvertisements not created: %v", err)
	}
	resourceVersionAfterFirstPass := ra.GetResourceVersion()

	// Reconcile both CRs again with no external state changed. This is the
	// scenario that used to loop forever: mapRAToRouting fans the shared
	// RA object's watch out to every BGPRouting CR, and each one used
	// to rewrite RA unconditionally, re-triggering all the others again.
	if _, err := r.Reconcile(context.Background(), prodReq); err != nil {
		t.Fatalf("prod repeat reconcile error: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), stagingReq); err != nil {
		t.Fatalf("staging repeat reconcile error: %v", err)
	}

	if err := c.Get(context.Background(), types.NamespacedName{Name: RouteAdvertisementName}, ra); err != nil {
		t.Fatalf("get RouteAdvertisements after repeat reconciles: %v", err)
	}
	if ra.GetResourceVersion() != resourceVersionAfterFirstPass {
		t.Fatalf("expected no rewrite of shared RouteAdvertisements across repeated reconciles of multiple CRs, resourceVersion changed from %q to %q",
			resourceVersionAfterFirstPass, ra.GetResourceVersion())
	}
}

func TestRoutingReconcile_DeleteLastRemovesRA(t *testing.T) {
	now := metav1.Now()
	routing := newTestBGPRouting()
	routing.Finalizers = []string{RoutingFinalizerName}
	routing.DeletionTimestamp = &now

	ra := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "k8s.ovn.org/v1",
			"kind":       "RouteAdvertisements",
			"metadata": map[string]interface{}{
				"name":   RouteAdvertisementName,
				"labels": map[string]interface{}{LabelManagedBy: LabelManagedByVal},
			},
		},
	}

	s := routingTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(routing, ra).
		WithStatusSubresource(routing).
		Build()

	r := &BGPRoutingReconciler{Client: c, Scheme: s}
	_, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "prod"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// RA should be deleted since this was the last routing CR
	raCheck := &unstructured.Unstructured{}
	raCheck.SetGroupVersionKind(RouteAdvertisementsGVK)
	err = c.Get(context.Background(), types.NamespacedName{Name: RouteAdvertisementName}, raCheck)
	if err == nil {
		t.Error("RouteAdvertisements should be deleted when last routing CR is removed")
	}
}

func TestRoutingReconcile_DeleteKeepsRAWhenOthersExist(t *testing.T) {
	now := metav1.Now()
	routing := newTestBGPRouting()
	routing.Finalizers = []string{RoutingFinalizerName}
	routing.DeletionTimestamp = &now

	other := &networkingapi.BGPRouting{
		ObjectMeta: metav1.ObjectMeta{Name: "staging"},
		Spec: networkingapi.BGPRoutingSpec{
			Network: &networkingapi.NetworkConfig{
				Name: "staging", Subnets: []string{"10.200.0.0/16"},
			},
		},
	}

	ra := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "k8s.ovn.org/v1",
			"kind":       "RouteAdvertisements",
			"metadata": map[string]interface{}{
				"name":   RouteAdvertisementName,
				"labels": map[string]interface{}{LabelManagedBy: LabelManagedByVal},
			},
		},
	}

	s := routingTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(routing, other, ra).
		WithStatusSubresource(routing, other).
		Build()

	r := &BGPRoutingReconciler{Client: c, Scheme: s}
	_, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "prod"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// RA should still exist since "staging" routing CR remains
	raCheck := &unstructured.Unstructured{}
	raCheck.SetGroupVersionKind(RouteAdvertisementsGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: RouteAdvertisementName}, raCheck); err != nil {
		t.Error("RouteAdvertisements should be kept when other routing CRs exist")
	}
}

func TestRoutingReconcile_DuplicateNetworkName(t *testing.T) {
	existing := &networkingapi.BGPRouting{
		ObjectMeta: metav1.ObjectMeta{Name: "existing-prod"},
		Spec: networkingapi.BGPRoutingSpec{
			Network: &networkingapi.NetworkConfig{
				Name: "prod", Subnets: []string{"10.100.0.0/16"},
			},
		},
	}
	duplicate := newTestBGPRouting()
	duplicate.Finalizers = []string{RoutingFinalizerName}
	config := newReadyBGPCloudConfiguration()

	s := routingTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(existing, duplicate, config).
		WithStatusSubresource(existing, duplicate, config).
		Build()

	r := &BGPRoutingReconciler{Client: c, Scheme: s}
	result, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "prod"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// DuplicateNetwork is terminal — no requeue after status update.
	if result.RequeueAfter != 0 {
		t.Errorf("expected no requeue for terminal DuplicateNetwork, got %v", result.RequeueAfter)
	}

	updated := &networkingapi.BGPRouting{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "prod"}, updated); err != nil {
		t.Fatalf("failed to get updated BGPRouting: %v", err)
	}
	if updated.Status.Phase != networkingapi.PhaseDegraded {
		t.Errorf("expected Degraded, got %s", updated.Status.Phase)
	}
}

// After the conflicting CR is deleted, the degraded duplicate recovers to Ready
// on the next reconcile (triggered in production by enqueueAllRoutings).
func TestRoutingReconcile_DuplicateNetwork_RecoversOnConflictDelete(t *testing.T) {
	existing := &networkingapi.BGPRouting{
		ObjectMeta: metav1.ObjectMeta{Name: "existing-prod"},
		Spec: networkingapi.BGPRoutingSpec{
			Network: &networkingapi.NetworkConfig{
				Name: "prod", Subnets: []string{"10.100.0.0/16"},
			},
		},
	}
	duplicate := newTestBGPRouting()
	duplicate.Finalizers = []string{RoutingFinalizerName}
	config := newReadyBGPCloudConfiguration()
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "app1",
			Labels: map[string]string{
				LabelPrimaryUDN: "",
				LabelClusterUDN: "prod",
			},
		},
	}

	s := routingTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(existing, duplicate, config, ns).
		WithStatusSubresource(existing, duplicate, config).
		Build()

	r := &BGPRoutingReconciler{Client: c, Scheme: s}

	result, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "prod"},
	})
	if err != nil {
		t.Fatalf("first reconcile error: %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Errorf("expected no requeue for terminal DuplicateNetwork, got %v", result.RequeueAfter)
	}
	before := &networkingapi.BGPRouting{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "prod"}, before); err != nil {
		t.Fatalf("failed to get BGPRouting before recovery: %v", err)
	}
	if before.Status.Phase != networkingapi.PhaseDegraded {
		t.Fatalf("expected Degraded after duplicate, got %s", before.Status.Phase)
	}

	if err := c.Delete(context.Background(), existing); err != nil {
		t.Fatalf("failed to delete existing-prod: %v", err)
	}

	result2, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "prod"},
	})
	if err != nil {
		t.Fatalf("recovery reconcile error: %v", err)
	}
	if result2.RequeueAfter != 5*time.Minute {
		t.Errorf("expected 5m resync after recovery, got %v", result2.RequeueAfter)
	}

	recovered := &networkingapi.BGPRouting{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "prod"}, recovered); err != nil {
		t.Fatalf("failed to get recovered BGPRouting: %v", err)
	}
	if recovered.Status.Phase != networkingapi.PhaseReady {
		t.Errorf("expected Ready after conflict resolution, got %s", recovered.Status.Phase)
	}
}

// TestRoutingReconcile_WaitForConfig_DoesNotChurnStatus guards the hot loop that
// wiping and rebuilding the summary conditions every requeue would cause: the
// conditions would come back with a fresh LastTransitionTime, the status write
// would differ from etcd, and the 10s requeue would rewrite status forever. A
// settled wait must not write status.
func TestRoutingReconcile_WaitForConfig_DoesNotChurnStatus(t *testing.T) {
	routing := newTestBGPRouting()
	routing.Finalizers = []string{RoutingFinalizerName}
	config := newReadyBGPCloudConfiguration()
	config.Status.Phase = networkingapi.PhaseConfiguring // not Ready

	s := routingTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(routing, config).
		WithStatusSubresource(routing, config).
		Build()

	r := &BGPRoutingReconciler{Client: c, Scheme: s}
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "prod"}}

	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	first := &networkingapi.BGPRouting{}
	if err := c.Get(context.Background(), req.NamespacedName, first); err != nil {
		t.Fatalf("get after first reconcile: %v", err)
	}
	if first.Status.Phase != networkingapi.PhasePending {
		t.Fatalf("expected Pending while config not Ready, got %s", first.Status.Phase)
	}
	assertSummary(t, first.Status.Conditions, metav1.ConditionFalse, metav1.ConditionTrue, metav1.ConditionFalse)
	rv := first.ResourceVersion

	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	second := &networkingapi.BGPRouting{}
	if err := c.Get(context.Background(), req.NamespacedName, second); err != nil {
		t.Fatalf("get after second reconcile: %v", err)
	}
	if second.ResourceVersion != rv {
		t.Errorf("waiting-for-config reconcile rewrote status: resourceVersion %s -> %s", rv, second.ResourceVersion)
	}
}

// TestEnqueueAllRoutings verifies the mapper returns a reconcile.Request for every CR.
func TestEnqueueAllRoutings(t *testing.T) {
	routing1 := newTestBGPRouting()
	routing2 := &networkingapi.BGPRouting{
		ObjectMeta: metav1.ObjectMeta{Name: "staging"},
		Spec: networkingapi.BGPRoutingSpec{
			Network: &networkingapi.NetworkConfig{Name: "staging", Subnets: []string{"10.200.0.0/16"}},
		},
	}
	s := routingTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(routing1, routing2).Build()
	r := &BGPRoutingReconciler{Client: c, Scheme: s}

	reqs := r.enqueueAllRoutings(context.Background(), routing1)
	if len(reqs) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(reqs))
	}
	names := map[string]bool{}
	for _, req := range reqs {
		names[req.Name] = true
	}
	if !names["prod"] || !names["staging"] {
		t.Errorf("expected requests for prod and staging, got %v", names)
	}
}

func TestMapClusterUDNToRouting_Managed(t *testing.T) {
	routing := newTestBGPRouting()
	s := routingTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(routing).Build()
	r := &BGPRoutingReconciler{Client: c, Scheme: s}

	cudn := &unstructured.Unstructured{}
	cudn.SetName(ClusterUDNNamePrefix + "prod")
	cudn.SetLabels(map[string]string{LabelManagedBy: LabelManagedByVal})

	requests := r.mapClusterUDNToRouting(context.Background(), cudn)
	if len(requests) != 1 {
		t.Fatalf("expected 1 request, got %d", len(requests))
	}
	if requests[0].Name != "prod" {
		t.Errorf("expected request for 'prod', got %q", requests[0].Name)
	}
}

func TestMapClusterUDNToRouting_Unmanaged(t *testing.T) {
	routing := newTestBGPRouting()
	s := routingTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(routing).Build()
	r := &BGPRoutingReconciler{Client: c, Scheme: s}

	cudn := &unstructured.Unstructured{}
	cudn.SetName(ClusterUDNNamePrefix + "prod")
	cudn.SetLabels(map[string]string{"other": "label"})

	requests := r.mapClusterUDNToRouting(context.Background(), cudn)
	if len(requests) != 0 {
		t.Errorf("expected 0 requests for unmanaged ClusterUDN, got %d", len(requests))
	}
}

// TestRoutingReconcile_CUDNSpecInvalid_NoRequeue: an invalid ClusterUDN spec (e.g. bad CIDR)
// is terminal — the user must correct spec.network in the BGPRouting.
func TestRoutingReconcile_CUDNSpecInvalid_NoRequeue(t *testing.T) {
	routing := newTestBGPRouting()
	routing.Finalizers = []string{RoutingFinalizerName}
	config := newReadyBGPCloudConfiguration()
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "app1",
			Labels: map[string]string{
				LabelPrimaryUDN: "",
				LabelClusterUDN: "prod",
			},
		},
	}

	invalidErr := apierrors.NewInvalid(
		schema.GroupKind{Group: "k8s.ovn.org", Kind: "ClusterUserDefinedNetwork"},
		"cluster-udn-prod",
		nil,
	)

	s := routingTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(routing, config, ns).
		WithStatusSubresource(routing, config).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetName() == ClusterUDNNamePrefix+"prod" {
					return invalidErr
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).
		Build()

	r := &BGPRoutingReconciler{Client: c, Scheme: s}
	result, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "prod"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Errorf("expected no requeue for terminal CUDNSpecInvalid, got %v", result.RequeueAfter)
	}

	updated := &networkingapi.BGPRouting{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "prod"}, updated); err != nil {
		t.Fatalf("failed to get updated BGPRouting: %v", err)
	}
	if updated.Status.Phase != networkingapi.PhaseDegraded {
		t.Errorf("expected Degraded, got %s", updated.Status.Phase)
	}
	for _, cond := range updated.Status.Conditions {
		if cond.Type == networkingapi.ConditionNetworkCreated {
			if cond.Reason != ReasonCUDNSpecInvalid {
				t.Errorf("expected reason CUDNSpecInvalid, got %s", cond.Reason)
			}
			return
		}
	}
	t.Error("NetworkCreated condition with CUDNSpecInvalid reason not found")
}
