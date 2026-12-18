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
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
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
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	networkingapi "github.com/openshift/bgp-cloud-connector/api/v1beta1"
	"github.com/openshift/bgp-cloud-connector/internal/platform"
	awsplatform "github.com/openshift/bgp-cloud-connector/internal/platform/aws"
)

const wrongName = "wrong-name"

const routerName = "router"

// forwardingLabel is what the forwarding tests select with
// forwardingNodeSelector.
var forwardingLabel = map[string]string{"cudn": "true"}

func configTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = networkingapi.AddToScheme(s)

	s.AddKnownTypeWithName(NetworkGVK, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(NetworkGVK.GroupVersion().WithKind("NetworkList"), &unstructured.UnstructuredList{})

	s.AddKnownTypeWithName(FRRConfigurationGVK.GroupVersion().WithKind("FRRConfiguration"), &unstructured.Unstructured{})
	s.AddKnownTypeWithName(FRRConfigurationGVK.GroupVersion().WithKind("FRRConfigurationList"), &unstructured.UnstructuredList{})
	return s
}

func newTestBGPCloudConfiguration() *networkingapi.BGPCloudConfiguration {
	return &networkingapi.BGPCloudConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
		Spec: networkingapi.BGPCloudConfigurationSpec{
			Platform: networkingapi.PlatformManual,
			BGP: networkingapi.BGPConfig{
				LocalASN:          65001,
				LivenessDetection: networkingapi.LivenessDetectionBGPKeepalive,
				PeerGroups: []networkingapi.PeerGroup{
					{
						NodeSelector: map[string]string{"bgp_router_subnet": "1"},
						Neighbors: []networkingapi.BGPNeighbor{
							{Address: "10.0.1.47", RemoteASN: 64512},
							{Address: "10.0.1.183", RemoteASN: 64512},
						},
					},
				},
			},
			RouterNodeSelector: map[string]string{"bgp_router": "true"},
		},
	}
}

func TestConfigReconcile_FullReconcile(t *testing.T) {
	config := newTestBGPCloudConfiguration()
	s := configTestScheme()

	network := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.openshift.io/v1",
			"kind":       "Network",
			"metadata":   map[string]interface{}{"name": "cluster"},
			"spec":       map[string]interface{}{},
		},
	}

	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "frr-k8s-pod",
			Namespace: FRRNamespace,
			Labels:    map[string]string{"app": "frr-k8s"},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	node := newRouterNode("node-1", "10.0.1.10", "", "")

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, network, frrNS, frrPod, node).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}

	// First reconcile adds finalizer
	_, _ = r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "cluster"},
	})

	// Second reconcile does full 3-phase
	result, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "cluster"},
	})
	if err != nil {
		t.Fatalf("reconcile error: %v", err)
	}
	if result.RequeueAfter != 30*time.Second {
		t.Errorf("expected 30s BGP health resync, got %v", result.RequeueAfter)
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated); err != nil {
		t.Fatalf("failed to get config: %v", err)
	}
	if updated.Status.Phase != networkingapi.PhaseReady {
		t.Errorf("expected phase Ready, got %s", updated.Status.Phase)
	}

	// 4 per-step/health conditions + the 3 aggregate summary conditions.
	if len(updated.Status.Conditions) != 8 {
		t.Errorf("expected 8 conditions, got %d", len(updated.Status.Conditions))
	}
	assertSummary(t, updated.Status.Conditions, metav1.ConditionTrue, metav1.ConditionFalse, metav1.ConditionFalse)

	// Verify FRRConfiguration was created
	frrConfig := &unstructured.Unstructured{}
	frrConfig.SetGroupVersionKind(FRRConfigurationGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: "bgp-cc-1", Namespace: FRRNamespace}, frrConfig); err != nil {
		t.Fatalf("FRRConfiguration not created: %v", err)
	}
	if updated.Status.FRRProviderOwnership != networkingapi.NetworkPatchOwnershipOwned ||
		updated.Status.RouteAdvertisementsOwnership != networkingapi.NetworkPatchOwnershipOwned {
		t.Error("expected both Network fields Owned when neither was pre-existing")
	}
}

// A transition into Degraded emits a Warning Event carrying the reason, so the
// cause reaches `kubectl describe` and `kubectl get events`, not just status.
func TestConfigReconcile_EmitsEventOnDegraded(t *testing.T) {
	config := newTestBGPCloudConfiguration()
	config.Name = wrongName

	s := configTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config).
		WithStatusSubresource(config).
		Build()

	rec := record.NewFakeRecorder(10)
	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s, Recorder: rec}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: wrongName},
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	select {
	case ev := <-rec.Events:
		if !strings.Contains(ev, corev1.EventTypeWarning) || !strings.Contains(ev, ReasonInvalidName) {
			t.Errorf("expected a Warning/%s event, got %q", ReasonInvalidName, ev)
		}
	default:
		t.Error("expected a degraded event to be recorded")
	}
}

// singleton name mismatch → Degraded, no requeue (terminal).
func TestConfigReconcile_InvalidName_NoRequeue(t *testing.T) {
	config := newTestBGPCloudConfiguration()
	config.Name = wrongName

	s := configTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}
	result, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: wrongName},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Errorf("expected no requeue for terminal InvalidName, got %v", result.RequeueAfter)
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	_ = c.Get(context.Background(), types.NamespacedName{Name: wrongName}, updated)
	if updated.Status.Phase != networkingapi.PhaseDegraded {
		t.Errorf("expected phase Degraded, got %s", updated.Status.Phase)
	}
	assertSummary(t, updated.Status.Conditions, metav1.ConditionFalse, metav1.ConditionFalse, metav1.ConditionTrue)
	for _, cond := range updated.Status.Conditions {
		if cond.Type == networkingapi.ConditionNetworkOperatorPatched {
			if cond.Reason != ReasonInvalidName {
				t.Errorf("expected reason InvalidName, got %s", cond.Reason)
			}
			return
		}
	}
	t.Error("NetworkOperatorPatched condition with InvalidName reason not found")
}

// second reconcile of InvalidName still returns no requeue (regression guard).
func TestConfigReconcile_InvalidName_SecondReconcileNoRequeue(t *testing.T) {
	config := newTestBGPCloudConfiguration()
	config.Name = wrongName

	s := configTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}

	result1, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: wrongName},
	})
	if err != nil {
		t.Fatalf("first reconcile error: %v", err)
	}
	if result1.RequeueAfter != 0 {
		t.Errorf("expected no requeue after first reconcile, got %v", result1.RequeueAfter)
	}

	result2, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: wrongName},
	})
	if err != nil {
		t.Fatalf("second reconcile error: %v", err)
	}
	if result2.RequeueAfter != 0 {
		t.Errorf("expected no requeue after second reconcile, got %v", result2.RequeueAfter)
	}
}

func TestConfigReconcile_DeleteBlockedByRouting(t *testing.T) {
	now := metav1.Now()
	config := newTestBGPCloudConfiguration()
	config.Finalizers = []string{ConfigFinalizerName}
	config.DeletionTimestamp = &now

	routing := &networkingapi.BGPRouting{
		ObjectMeta: metav1.ObjectMeta{Name: "prod"},
		Spec: networkingapi.BGPRoutingSpec{
			Network: networkingapi.NetworkConfig{
				Name: "prod", Subnets: []string{"10.100.0.0/16"},
			},
		},
	}

	s := configTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, routing).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}
	result, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "cluster"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter == 0 {
		t.Error("expected requeue when routing CRs still exist")
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	_ = c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated)
	found := false
	for _, f := range updated.Finalizers {
		if f == ConfigFinalizerName {
			found = true
		}
	}
	if !found {
		t.Error("finalizer should not be removed while routing CRs exist")
	}
}

// --- Phase 4: Controller AWS Integration (Mocked Platform) ---

type mockPlatform struct {
	discoverResult          *platform.DiscoveryResult
	discoverErr             error
	discoverCalled          bool
	discoverCallCount       int
	reconcileNodesCalled    bool
	reconcileNodesCallCount int
	reconcileNodesArgs      []platform.RouterNode
	reconcileNodesErr       error
	cleanupCalled           bool
	cleanupErr              error
}

func (m *mockPlatform) DiscoverEndpoints(_ context.Context) (*platform.DiscoveryResult, error) {
	m.discoverCalled = true
	m.discoverCallCount++
	if m.discoverErr != nil {
		return nil, m.discoverErr
	}
	if m.discoverResult != nil {
		return m.discoverResult, nil
	}
	return &platform.DiscoveryResult{
		PeerGroups: []platform.PeerGroup{
			{
				Key:          "us-east-1a",
				NodeSelector: map[string]string{"topology.kubernetes.io/zone": "us-east-1a"},
				Neighbors:    []platform.DiscoveredNeighbor{{Address: "10.0.1.47", ASN: 64512}},
			},
		},
	}, nil
}

func (m *mockPlatform) ReconcileNodes(_ context.Context, nodes []platform.RouterNode) error {
	m.reconcileNodesCalled = true
	m.reconcileNodesCallCount++
	m.reconcileNodesArgs = nodes
	return m.reconcileNodesErr
}

func (m *mockPlatform) Cleanup(_ context.Context) error {
	m.cleanupCalled = true
	return m.cleanupErr
}

func newTestBGPCloudConfigurationWithAWS() *networkingapi.BGPCloudConfiguration {
	return &networkingapi.BGPCloudConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
		Spec: networkingapi.BGPCloudConfigurationSpec{
			Platform: networkingapi.PlatformAWS,
			BGP: networkingapi.BGPConfig{
				LocalASN:          65001,
				LivenessDetection: networkingapi.LivenessDetectionBGPKeepalive,
			},
			RouterNodeSelector: map[string]string{"bgp_router": "true"},
			AWS: &networkingapi.AWSConfig{
				Region:         "us-east-1",
				RouteServerIDs: []string{"rs-1"},
			},
		},
	}
}

func newRouterNode(name, ip, az, providerID string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{"bgp_router": "true", "topology.kubernetes.io/zone": az},
		},
		Spec: corev1.NodeSpec{ProviderID: providerID},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}},
		},
	}
}

func TestConfigReconcile_AWSFullReconcile(t *testing.T) {
	mock := &mockPlatform{}
	config := newTestBGPCloudConfigurationWithAWS()
	s := configTestScheme()

	network := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.openshift.io/v1",
			"kind":       "Network",
			"metadata":   map[string]interface{}{"name": "cluster"},
			"spec":       map[string]interface{}{},
		},
	}
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	node := newRouterNode("node-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001")

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, network, frrNS, frrPod, node).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: s,
		PlatformBuilder: func(_ context.Context, _ client.Client, _ *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return mock, nil
		},
	}

	// First reconcile adds finalizer
	_, _ = r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}})
	// Second reconcile does full 5-phase
	result, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}})
	if err != nil {
		t.Fatalf("reconcile error: %v", err)
	}
	if result.RequeueAfter != 30*time.Second {
		t.Errorf("expected 30s BGP health resync, got %v", result.RequeueAfter)
	}
	if !mock.discoverCalled {
		t.Fatal("expected DiscoverEndpoints to be called")
	}
	if !mock.reconcileNodesCalled {
		t.Fatal("expected ReconcileNodes to be called")
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	_ = c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated)
	if updated.Status.Phase != networkingapi.PhaseReady {
		t.Errorf("expected Ready, got %s", updated.Status.Phase)
	}
	// 6 per-step conditions + the 3 aggregate summary conditions.
	if len(updated.Status.Conditions) != 10 {
		t.Errorf("expected 10 conditions, got %d", len(updated.Status.Conditions))
	}
	assertSummary(t, updated.Status.Conditions, metav1.ConditionTrue, metav1.ConditionFalse, metav1.ConditionFalse)
	// The discovered plan is reported cloud-neutrally: what FRR was told to
	// peer with, rather than the route servers one cloud happens to have.
	if len(updated.Status.PeerGroups) != 1 {
		t.Fatalf("expected 1 peer group in status, got %d", len(updated.Status.PeerGroups))
	}
	if got := updated.Status.PeerGroups[0].Key; got != "us-east-1a" {
		t.Errorf("peer group key = %q, want %q", got, "us-east-1a")
	}
	if got := updated.Status.PeerGroups[0].Neighbors; len(got) != 1 || got[0].Address != "10.0.1.47" {
		t.Errorf("peer group neighbours = %v, want one at 10.0.1.47", got)
	}

	for _, cond := range updated.Status.Conditions {
		if cond.Type == networkingapi.ConditionCloudEndpointsDiscovered {
			if cond.Status != metav1.ConditionTrue {
				t.Errorf("expected CloudEndpointsDiscovered=True, got %s", cond.Status)
			}
		}
		if cond.Type == networkingapi.ConditionCloudResourcesReconciled {
			if cond.Status != metav1.ConditionTrue {
				t.Errorf("expected CloudResourcesReconciled=True, got %s", cond.Status)
			}
		}
		if cond.Type == networkingapi.ConditionCompleteNodeInventory {
			if cond.Status != metav1.ConditionTrue || cond.Reason != "Complete" {
				t.Errorf("expected CompleteNodeInventory=True/Complete, got %s/%s", cond.Status, cond.Reason)
			}
		}
	}

	// Verify FRR was created from discovery
	frrConfig := &unstructured.Unstructured{}
	frrConfig.SetGroupVersionKind(FRRConfigurationGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: "bgp-cc-1", Namespace: FRRNamespace}, frrConfig); err != nil {
		t.Fatalf("FRRConfiguration not created from discovery: %v", err)
	}
}

// frr-k8s is a DaemonSet on every node, masters and non-routers included, so
// a node that never finishes starting its pod leaves one frr-k8s pod Pending
// for as long as that node is unhealthy. The router nodes' cloud resources --
// peers for routers that joined, removal of peers for routers that left,
// SourceDestCheck -- must still be reconciled meanwhile.
func TestConfigReconcile_PendingFRRPodOnNonRouterDoesNotBlockCloudReconcile(t *testing.T) {
	mock := &mockPlatform{}
	config := newTestBGPCloudConfigurationWithAWS()
	s := configTestScheme()

	network := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.openshift.io/v1",
			"kind":       "Network",
			"metadata":   map[string]interface{}{"name": "cluster"},
			"spec":       map[string]interface{}{},
		},
	}
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	router := newRouterNode("router-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001")
	worker := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "worker-2",
		Labels: map[string]string{"topology.kubernetes.io/zone": "us-east-1a"},
	}}
	routerFRRPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-router", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Spec:       corev1.PodSpec{NodeName: router.Name},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	workerFRRPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-worker", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Spec:       corev1.PodSpec{NodeName: worker.Name},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, network, frrNS, router, worker, routerFRRPod, workerFRRPod).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: s,
		PlatformBuilder: func(_ context.Context, _ client.Client, _ *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return mock, nil
		},
	}

	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}
	// First reconcile adds the finalizer.
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}

	if !mock.reconcileNodesCalled {
		t.Fatal("ReconcileNodes was not called: a Pending frr-k8s pod on a non-router node blocked the router's cloud reconcile")
	}
	if len(mock.reconcileNodesArgs) != 1 || mock.reconcileNodesArgs[0].Name != router.Name {
		t.Errorf("ReconcileNodes nodes = %v, want only %s", mock.reconcileNodesArgs, router.Name)
	}
}

// FRR counts as deployed once one frr-k8s pod is Running. Until then the
// controller waits in Phase 2 and touches no cloud resources. A pod being
// deleted keeps phase Running until it is gone, so it does not count: an old
// pod terminating while its replacements are Pending leaves no speaker.
func TestConfigReconcile_WaitsForFRRUntilOnePodIsRunning(t *testing.T) {
	frrPod := func(name string, phase corev1.PodPhase) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
			Status:     corev1.PodStatus{Phase: phase},
		}
	}

	terminating := frrPod("frr-k8s-old", corev1.PodRunning)
	terminating.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	terminating.Finalizers = []string{"test.example.com/hold"}

	cases := []struct {
		name string
		pods []client.Object
	}{
		{name: "no frr-k8s pods"},
		{name: "only Pending pods", pods: []client.Object{frrPod("frr-k8s-a", corev1.PodPending), frrPod("frr-k8s-b", corev1.PodPending)}},
		{name: "a Running pod being deleted", pods: []client.Object{terminating, frrPod("frr-k8s-new", corev1.PodPending)}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := &mockPlatform{}
			config := newTestBGPCloudConfigurationWithAWS()
			s := configTestScheme()
			frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
			router := newRouterNode("router-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001")
			objects := append([]client.Object{config, newEmptyNetwork(), frrNS, router}, tc.pods...)

			c := fake.NewClientBuilder().WithScheme(s).
				WithObjects(objects...).
				WithStatusSubresource(config).
				Build()

			r := &BGPCloudConfigurationReconciler{
				Client: c, Scheme: s,
				PlatformBuilder: func(_ context.Context, _ client.Client, _ *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
					return mock, nil
				},
			}

			req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}
			// First reconcile adds the finalizer.
			if _, err := r.Reconcile(context.Background(), req); err != nil {
				t.Fatalf("first reconcile: %v", err)
			}
			if _, err := r.Reconcile(context.Background(), req); err != nil {
				t.Fatalf("second reconcile: %v", err)
			}

			if mock.reconcileNodesCalled {
				t.Error("ReconcileNodes was called before any frr-k8s pod was running")
			}

			updated := &networkingapi.BGPCloudConfiguration{}
			if err := c.Get(context.Background(), req.NamespacedName, updated); err != nil {
				t.Fatalf("getting config: %v", err)
			}

			cond := meta.FindStatusCondition(updated.Status.Conditions, networkingapi.ConditionFRRNamespaceReady)
			if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != ReasonWaitingForFRR {
				t.Errorf("FRRNamespaceReady = %+v, want False/%s", cond, ReasonWaitingForFRR)
			}
		})
	}
}

func TestConfigReconcile_RetriesCloudFailureAfterSpecChange(t *testing.T) {
	config := newTestBGPCloudConfigurationWithAWS()
	config.Finalizers = []string{ConfigFinalizerName}
	config.Generation = 1
	node := newRouterNode("node-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001")
	mock := &mockPlatform{}
	scheme := configTestScheme()
	objects := append([]client.Object{config, newEmptyNetwork(), node}, newRunningFRRCluster()...)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(objects...).
		WithStatusSubresource(config).
		Build()
	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: scheme,
		PlatformBuilder: func(context.Context, client.Client, *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return mock, nil
		},
	}
	reconcileConfig := func() *networkingapi.BGPCloudConfiguration {
		t.Helper()
		if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: config.Name}}); err != nil {
			t.Fatal(err)
		}
		current := &networkingapi.BGPCloudConfiguration{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(config), current); err != nil {
			t.Fatal(err)
		}
		return current
	}

	ready := reconcileConfig()
	if ready.Status.Phase != networkingapi.PhaseReady || mock.reconcileNodesCallCount != 1 {
		t.Fatalf("initial state: phase=%s cloud attempts=%d", ready.Status.Phase, mock.reconcileNodesCallCount)
	}
	ready.Spec.BGP.LocalASN++
	ready.Generation++
	if err := c.Update(context.Background(), ready); err != nil {
		t.Fatal(err)
	}
	mock.reconcileNodesErr = fmt.Errorf("transient cloud API failure")
	failed := reconcileConfig()
	if failed.Status.Phase != networkingapi.PhaseDegraded || mock.reconcileNodesCallCount != 2 {
		t.Fatalf("failed spec reconcile: phase=%s cloud attempts=%d", failed.Status.Phase, mock.reconcileNodesCallCount)
	}

	mock.reconcileNodesErr = nil
	retried := reconcileConfig()
	condition := meta.FindStatusCondition(retried.Status.Conditions, networkingapi.ConditionCloudResourcesReconciled)
	if mock.reconcileNodesCallCount != 3 || retried.Status.Phase != networkingapi.PhaseReady ||
		condition == nil || condition.Status != metav1.ConditionTrue {
		t.Fatalf("expected successful cloud retry: phase=%s cloud attempts=%d condition=%+v",
			retried.Status.Phase, mock.reconcileNodesCallCount, condition)
	}
}

// TestConfigReconcile_RetriesCloudPassWhilePeersPending pins how the
// controller waits out platform.ErrPeersPending: not as a fault, and not as
// a finished pass either. Recorded as finished, the unchanged inventory
// keeps every later pass off the cloud until the five-minute resync, and the
// node it was waiting on stays unpeered until then.
func TestConfigReconcile_RetriesCloudPassWhilePeersPending(t *testing.T) {
	config := newTestBGPCloudConfigurationWithAWS()
	config.Finalizers = []string{ConfigFinalizerName}
	node := newRouterNode("node-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001")
	mock := &mockPlatform{reconcileNodesErr: fmt.Errorf("reconciling route server peers: %w", platform.ErrPeersPending)}
	scheme := configTestScheme()
	objects := append([]client.Object{config, newEmptyNetwork(), node}, newRunningFRRCluster()...)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(objects...).
		WithStatusSubresource(config).
		Build()
	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: scheme,
		PlatformBuilder: func(context.Context, client.Client, *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return mock, nil
		},
	}
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: config.Name}}

	result, err := r.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("reconcile returned %v; a pending peer is not an error", err)
	}

	pending := &networkingapi.BGPCloudConfiguration{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(config), pending); err != nil {
		t.Fatal(err)
	}

	if pending.Status.Phase == networkingapi.PhaseDegraded {
		t.Errorf("phase is Degraded while waiting for a peer to finish deleting")
	}

	if result.RequeueAfter <= 0 || result.RequeueAfter > 10*time.Second {
		t.Errorf("requeue after %v, want at most 10s while a peer is pending", result.RequeueAfter)
	}

	mock.reconcileNodesErr = nil
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}

	if mock.reconcileNodesCallCount != 2 {
		t.Errorf("cloud reconciled %d times, want 2: the pass after a pending one must go back to the cloud "+
			"even though the inventory has not changed", mock.reconcileNodesCallCount)
	}
}

// reconcilePeersPending runs one pass of config against a platform that
// reports a peer waiting on a deleting one, and returns the stored config.
func reconcilePeersPending(t *testing.T, config *networkingapi.BGPCloudConfiguration) *networkingapi.BGPCloudConfiguration {
	t.Helper()
	config.Finalizers = []string{ConfigFinalizerName}
	node := newRouterNode("node-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001")
	mock := &mockPlatform{reconcileNodesErr: fmt.Errorf("reconciling route server peers: %w: 10.0.1.10 on ep-a1",
		platform.ErrPeersPending)}
	scheme := configTestScheme()
	objects := append([]client.Object{config, newEmptyNetwork(), node}, newRunningFRRCluster()...)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(objects...).
		WithStatusSubresource(config).
		Build()
	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: scheme,
		PlatformBuilder: func(context.Context, client.Client, *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return mock, nil
		},
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: config.Name}}); err != nil {
		t.Fatalf("reconcile returned %v; a pending peer is not an error", err)
	}

	stored := &networkingapi.BGPCloudConfiguration{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(config), stored); err != nil {
		t.Fatal(err)
	}

	return stored
}

// TestConfigReconcile_ReportsPeersPendingWithoutLeavingReady pins what a
// pending peer looks like in status: the cloud resources are not reported
// reconciled, and the message names what is being waited for, but the
// phase stays Ready. Every BGPRouting waits for the config to be Ready, so
// a phase change here would take them all out for the length of the wait.
func TestConfigReconcile_ReportsPeersPendingWithoutLeavingReady(t *testing.T) {
	stored := reconcilePeersPending(t, newTestBGPCloudConfigurationWithAWS())

	if stored.Status.Phase != networkingapi.PhaseReady {
		t.Errorf("phase is %s, want Ready while a peer is pending", stored.Status.Phase)
	}

	cond := meta.FindStatusCondition(stored.Status.Conditions, networkingapi.ConditionCloudResourcesReconciled)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != ReasonPeersPending {
		t.Fatalf("CloudResourcesReconciled = %+v, want False/PeersPending", cond)
	}

	if !strings.Contains(cond.Message, "10.0.1.10 on ep-a1") {
		t.Errorf("message %q does not say which peer is pending", cond.Message)
	}
}

// TestConfigReconcile_PeersPendingShowsInProgressing pins the summary
// conditions during a wait. The phase stays Ready, so Available stays True,
// but Progressing says what is being waited for, and goes back to AsExpected
// once the wait is over.
func TestConfigReconcile_PeersPendingShowsInProgressing(t *testing.T) {
	config := newTestBGPCloudConfigurationWithAWS()
	node := newRouterNode("node-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001")
	mock, _, reconcileOnce := newPeersPendingHarness(t, config, node)

	_, stored := reconcileOnce()

	available := meta.FindStatusCondition(stored.Status.Conditions, ConditionAvailable)
	if available == nil || available.Status != metav1.ConditionTrue {
		t.Errorf("Available = %+v, want True while a peer is pending", available)
	}

	progressing := meta.FindStatusCondition(stored.Status.Conditions, ConditionProgressing)
	if progressing == nil || progressing.Status != metav1.ConditionTrue || progressing.Reason != ReasonPeersPending {
		t.Fatalf("Progressing = %+v, want True/PeersPending", progressing)
	}

	if !strings.Contains(progressing.Message, "10.0.1.10 on ep-a1") {
		t.Errorf("Progressing message %q does not say which peer is pending", progressing.Message)
	}

	mock.reconcileNodesErr = nil
	_, stored = reconcileOnce()

	progressing = meta.FindStatusCondition(stored.Status.Conditions, ConditionProgressing)
	if progressing == nil || progressing.Status != metav1.ConditionFalse || progressing.Reason != ReasonAsExpected {
		t.Errorf("Progressing = %+v, want False/AsExpected once the wait is over", progressing)
	}
}

// TestConfigReconcile_LongPeersPendingIsNotDegraded pins that a wait is
// reported only as a wait, however long it lasts. The condition names the
// peer and is False for as long as the wait goes on; the config is not
// Degraded, so the BGPRoutings stay Ready.
func TestConfigReconcile_LongPeersPendingIsNotDegraded(t *testing.T) {
	config := newTestBGPCloudConfigurationWithAWS()
	config.Status.Conditions = []metav1.Condition{{
		Type:               networkingapi.ConditionCloudResourcesReconciled,
		Status:             metav1.ConditionFalse,
		Reason:             ReasonPeersPending,
		Message:            "waiting since two hours ago",
		LastTransitionTime: metav1.NewTime(time.Now().Add(-2 * time.Hour)),
	}}

	stored := reconcilePeersPending(t, config)

	if stored.Status.Phase != networkingapi.PhaseReady {
		t.Errorf("phase is %s, want Ready after two hours of PeersPending", stored.Status.Phase)
	}

	cond := meta.FindStatusCondition(stored.Status.Conditions, networkingapi.ConditionCloudResourcesReconciled)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != ReasonPeersPending {
		t.Errorf("CloudResourcesReconciled = %+v, want False/PeersPending so the wait is still named", cond)
	}
}

// TestConfigReconcile_LongPeersPendingBacksOff pins the retry interval of a
// wait that has gone on for more than two minutes. A peer EC2 never finishes
// deleting would otherwise be retried every ten seconds for as long as it
// stays, each retry a full cloud pass.
func TestConfigReconcile_LongPeersPendingBacksOff(t *testing.T) {
	config := newTestBGPCloudConfigurationWithAWS()
	config.Status.Conditions = []metav1.Condition{{
		Type:               networkingapi.ConditionCloudResourcesReconciled,
		Status:             metav1.ConditionFalse,
		Reason:             ReasonPeersPending,
		Message:            "waiting since three minutes ago",
		LastTransitionTime: metav1.NewTime(time.Now().Add(-3 * time.Minute)),
	}}
	node := newRouterNode("node-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001")
	_, _, reconcileOnce := newPeersPendingHarness(t, config, node)

	result, _ := reconcileOnce()

	if result.RequeueAfter != 30*time.Second {
		t.Errorf("requeue after %v, want 30s once a wait is over two minutes old", result.RequeueAfter)
	}
}

// newPeersPendingHarness builds a reconciler over config and nodes whose
// platform reports a peer waiting on a deleting one until mock's error is
// changed, and returns a function that runs one pass and the stored config.
func newPeersPendingHarness(t *testing.T, config *networkingapi.BGPCloudConfiguration, nodes ...client.Object) (
	*mockPlatform, client.Client, func() (reconcile.Result, *networkingapi.BGPCloudConfiguration),
) {
	t.Helper()
	config.Finalizers = []string{ConfigFinalizerName}
	mock := &mockPlatform{reconcileNodesErr: fmt.Errorf("reconciling route server peers: %w: 10.0.1.10 on ep-a1",
		platform.ErrPeersPending)}
	scheme := configTestScheme()
	objects := append([]client.Object{config, newEmptyNetwork()}, nodes...)
	objects = append(objects, newRunningFRRCluster()...)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(objects...).
		WithStatusSubresource(config).
		Build()
	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: scheme,
		PlatformBuilder: func(context.Context, client.Client, *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return mock, nil
		},
	}

	reconcileOnce := func() (reconcile.Result, *networkingapi.BGPCloudConfiguration) {
		t.Helper()
		result, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: config.Name}})
		if err != nil {
			t.Fatal(err)
		}

		stored := &networkingapi.BGPCloudConfiguration{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(config), stored); err != nil {
			t.Fatal(err)
		}

		return result, stored
	}

	return mock, c, reconcileOnce
}

// TestConfigReconcile_RetriesAPendingPassThatWasNotDueForItsInventory pins
// that a pending pass is retried on the cloud whatever made it due. Here a
// spec change brought the cloud step round with the inventory already
// recorded and recently, so nothing but the pending peer makes the retry
// due, and without it the node waits for the five-minute resync.
func TestConfigReconcile_RetriesAPendingPassThatWasNotDueForItsInventory(t *testing.T) {
	config := newTestBGPCloudConfigurationWithAWS()
	node := newRouterNode("node-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001")
	mock, c, reconcileOnce := newPeersPendingHarness(t, config, node)

	mock.reconcileNodesErr = nil
	_, ready := reconcileOnce()
	if ready.Status.Phase != networkingapi.PhaseReady || mock.reconcileNodesCallCount != 1 {
		t.Fatalf("initial pass: phase=%s cloud passes=%d", ready.Status.Phase, mock.reconcileNodesCallCount)
	}

	ready.Spec.BGP.LocalASN++
	ready.Generation++
	if err := c.Update(context.Background(), ready); err != nil {
		t.Fatal(err)
	}

	mock.reconcileNodesErr = fmt.Errorf("reconciling route server peers: %w: 10.0.1.10 on ep-a1", platform.ErrPeersPending)
	reconcileOnce()
	if mock.reconcileNodesCallCount != 2 {
		t.Fatalf("the spec change did not bring the cloud step round: cloud passes=%d", mock.reconcileNodesCallCount)
	}

	mock.reconcileNodesErr = nil
	reconcileOnce()
	if mock.reconcileNodesCallCount != 3 {
		t.Errorf("cloud passes=%d, want 3: the pass after a pending one must go back to the cloud", mock.reconcileNodesCallCount)
	}
}

// TestConfigReconcile_PendingPeerDoesNotShortenTheDegradedRetry pins that
// the quick retry for a pending peer applies only while the config is not
// Degraded. Degraded passes retry every thirty seconds; a pending peer in the
// same pass must not make that ten.
func TestConfigReconcile_PendingPeerDoesNotShortenTheDegradedRetry(t *testing.T) {
	config := newTestBGPCloudConfigurationWithAWS()
	config.Status.Conditions = []metav1.Condition{{
		Type:               networkingapi.ConditionCompleteNodeInventory,
		Status:             metav1.ConditionFalse,
		Reason:             ReasonNodesIncomplete,
		Message:            "node-2 has no providerID",
		LastTransitionTime: metav1.NewTime(time.Now().Add(-6 * time.Minute)),
	}}
	complete := newRouterNode("node-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001")
	incomplete := newRouterNode("node-2", "10.0.2.10", "us-east-1b", "")
	_, _, reconcileOnce := newPeersPendingHarness(t, config, complete, incomplete)

	result, stored := reconcileOnce()

	if stored.Status.Phase != networkingapi.PhaseDegraded {
		t.Fatalf("phase is %s, want Degraded after six minutes of NodesIncomplete", stored.Status.Phase)
	}

	if result.RequeueAfter != 30*time.Second {
		t.Errorf("requeue after %v, want the Degraded retry of 30s", result.RequeueAfter)
	}
}

// TestConfigReconcile_PeersPendingMessageFitsTheCondition pins that a long
// pending list cannot break the status write. The message names every
// address and endpoint, the CRD limits a condition message to 32768
// characters, and the API server rejects the whole update beyond it, so the
// wait would never be recorded. The fake client does not enforce the limit,
// so the length is checked directly.
func TestConfigReconcile_PeersPendingMessageFitsTheCondition(t *testing.T) {
	const maxConditionMessage = 32768
	pending := strings.Repeat("10.0.1.10 on rse-0123456789abcdef0, ", 1200)
	config := newTestBGPCloudConfigurationWithAWS()
	node := newRouterNode("node-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001")
	mock, _, reconcileOnce := newPeersPendingHarness(t, config, node)
	mock.reconcileNodesErr = fmt.Errorf("reconciling route server peers: %w: %s", platform.ErrPeersPending, pending)

	_, stored := reconcileOnce()

	cond := meta.FindStatusCondition(stored.Status.Conditions, networkingapi.ConditionCloudResourcesReconciled)
	if cond == nil || cond.Reason != ReasonPeersPending {
		t.Fatalf("CloudResourcesReconciled = %+v, want PeersPending", cond)
	}

	if len(cond.Message) > maxConditionMessage {
		t.Errorf("message is %d characters, over the CRD limit of %d", len(cond.Message), maxConditionMessage)
	}
}

func TestConfigReconcile_RepeatedReconcile_DoesNotRewriteFRRConfiguration(t *testing.T) {
	mock := &mockPlatform{}
	config := newTestBGPCloudConfigurationWithAWS()
	s := configTestScheme()

	network := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.openshift.io/v1",
			"kind":       "Network",
			"metadata":   map[string]interface{}{"name": "cluster"},
			"spec":       map[string]interface{}{},
		},
	}
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	node := newRouterNode("node-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001")

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, network, frrNS, frrPod, node).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: s,
		PlatformBuilder: func(_ context.Context, _ client.Client, _ *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return mock, nil
		},
	}

	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}

	// First reconcile adds finalizer; second does the full 5-phase reconcile
	// (matches the two-call convention used by TestConfigReconcile_AWSFullReconcile).
	_, _ = r.Reconcile(context.Background(), req)
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile error: %v", err)
	}

	frrConfig := &unstructured.Unstructured{}
	frrConfig.SetGroupVersionKind(FRRConfigurationGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: "bgp-cc-1", Namespace: FRRNamespace}, frrConfig); err != nil {
		t.Fatalf("FRRConfiguration not created from discovery: %v", err)
	}
	discoverCallsAfterFirstPass := mock.discoverCallCount
	reconcileNodesCallsAfterFirstPass := mock.reconcileNodesCallCount

	// Simulate drift of a managed dependent object. A normal reconcile must
	// repair it even while the BGPCloudConfiguration is already Ready.
	if err := c.Delete(context.Background(), frrConfig); err != nil {
		t.Fatalf("delete FRRConfiguration to simulate drift: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile after FRRConfiguration drift: %v", err)
	}

	if err := c.Get(context.Background(), types.NamespacedName{Name: "bgp-cc-1", Namespace: FRRNamespace}, frrConfig); err != nil {
		t.Fatalf("get repaired FRRConfiguration: %v", err)
	}
	// A repeated reconcile repairs managed FRR resources without rebuilding the
	// provider plan while the cloud reconciliation deadline is still fresh.
	if mock.discoverCallCount != discoverCallsAfterFirstPass {
		t.Errorf("expected DiscoverEndpoints to remain throttled, got %d calls after repeat (was %d)",
			mock.discoverCallCount, discoverCallsAfterFirstPass)
	}
	if mock.reconcileNodesCallCount != reconcileNodesCallsAfterFirstPass {
		t.Errorf("expected ReconcileNodes not to run for unchanged inventory, got %d calls after repeat (was %d)",
			mock.reconcileNodesCallCount, reconcileNodesCallsAfterFirstPass)
	}

	// A router inventory change bypasses the cloud deadline so provider-side
	// settings converge promptly after a node event.
	updatedNode := &corev1.Node{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "node-1"}, updatedNode); err != nil {
		t.Fatalf("get router node: %v", err)
	}
	updatedNode.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.1.99"}}
	if err := c.Status().Update(context.Background(), updatedNode); err != nil {
		t.Fatalf("update router node: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile after router inventory change: %v", err)
	}
	if mock.reconcileNodesCallCount != reconcileNodesCallsAfterFirstPass+1 {
		t.Errorf("expected inventory change to reconcile nodes, got %d calls (want %d)",
			mock.reconcileNodesCallCount, reconcileNodesCallsAfterFirstPass+1)
	}
}

func TestConfigReconcile_AWSCredentialFailure(t *testing.T) {
	config := newTestBGPCloudConfigurationWithAWS()
	config.Finalizers = []string{ConfigFinalizerName}
	s := configTestScheme()

	network := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.openshift.io/v1",
			"kind":       "Network",
			"metadata":   map[string]interface{}{"name": "cluster"},
			"spec":       map[string]interface{}{},
		},
	}
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, network, frrNS, frrPod).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: s,
		PlatformBuilder: func(_ context.Context, _ client.Client, _ *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return nil, &platform.CredentialError{Msg: "invalid credentials"}
		},
	}

	result, _ := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}})
	// CloudCredentialsInvalid is terminal — user must fix the credentials, not time.
	if result.RequeueAfter != 0 {
		t.Errorf("expected no requeue for terminal CloudCredentialsInvalid, got %v", result.RequeueAfter)
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	_ = c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated)
	if updated.Status.Phase != networkingapi.PhaseDegraded {
		t.Errorf("expected Degraded, got %s", updated.Status.Phase)
	}
	for _, cond := range updated.Status.Conditions {
		if cond.Type == networkingapi.ConditionCloudEndpointsDiscovered {
			if cond.Reason != ReasonCloudCredentialsInvalid {
				t.Errorf("expected reason CloudCredentialsInvalid, got %s", cond.Reason)
			}
			return
		}
	}
	t.Error("CloudEndpointsDiscovered condition not found")
}

// TestConfigReconcile_RouteServerNotFound_NoRequeue: non-existent route server ID is
// terminal — user must correct spec.aws.routeServerIDs.
func TestConfigReconcile_RouteServerNotFound_NoRequeue(t *testing.T) {
	mock := &mockPlatform{discoverErr: &awsplatform.RouteServerNotFoundError{ID: "rs-deadbeef"}}
	config := newTestBGPCloudConfigurationWithAWS()
	config.Finalizers = []string{ConfigFinalizerName}
	s := configTestScheme()

	network := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.openshift.io/v1",
			"kind":       "Network",
			"metadata":   map[string]interface{}{"name": "cluster"},
			"spec":       map[string]interface{}{},
		},
	}
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, network, frrNS, frrPod).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: s,
		PlatformBuilder: func(_ context.Context, _ client.Client, _ *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return mock, nil
		},
	}

	result, _ := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}})
	if result.RequeueAfter != 0 {
		t.Errorf("expected no requeue for terminal RouteServerNotFound, got %v", result.RequeueAfter)
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	_ = c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated)
	if updated.Status.Phase != networkingapi.PhaseDegraded {
		t.Errorf("expected Degraded, got %s", updated.Status.Phase)
	}
	for _, cond := range updated.Status.Conditions {
		if cond.Type == networkingapi.ConditionCloudEndpointsDiscovered {
			if cond.Reason != ReasonRouteServerNotFound {
				t.Errorf("expected reason RouteServerNotFound, got %s", cond.Reason)
			}
			return
		}
	}
	t.Error("CloudEndpointsDiscovered condition not found")
}

// TestConfigReconcile_AWSDiscovery_TransientStillRequeues: a generic AWS API error
// (not a missing route server) must remain transient and requeue after 30s.
func TestConfigReconcile_AWSDiscovery_TransientStillRequeues(t *testing.T) {
	mock := &mockPlatform{discoverErr: fmt.Errorf("ec2: request throttled")}
	config := newTestBGPCloudConfigurationWithAWS()
	config.Finalizers = []string{ConfigFinalizerName}
	s := configTestScheme()

	network := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.openshift.io/v1",
			"kind":       "Network",
			"metadata":   map[string]interface{}{"name": "cluster"},
			"spec":       map[string]interface{}{},
		},
	}
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, network, frrNS, frrPod).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: s,
		PlatformBuilder: func(_ context.Context, _ client.Client, _ *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return mock, nil
		},
	}

	result, _ := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}})
	if result.RequeueAfter != 30*time.Second {
		t.Errorf("generic AWS discovery failure must remain transient (30s), got %v", result.RequeueAfter)
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	_ = c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated)
	if updated.Status.Phase != networkingapi.PhaseDegraded {
		t.Errorf("expected Degraded, got %s", updated.Status.Phase)
	}
	for _, cond := range updated.Status.Conditions {
		if cond.Type == networkingapi.ConditionCloudEndpointsDiscovered {
			if cond.Reason != ReasonCloudDiscoveryFailed {
				t.Errorf("expected reason CloudDiscoveryFailed, got %s", cond.Reason)
			}
			return
		}
	}
	t.Error("CloudEndpointsDiscovered condition not found")
}

// TestConfigReconcile_DegradedMessageFitsTheCondition: a failure whose error
// is longer than the API's 32768-byte condition message limit must still
// produce a status the API accepts, in the failing condition and in the
// summary conditions that repeat its message.
func TestConfigReconcile_DegradedMessageFitsTheCondition(t *testing.T) {

	mock := &mockPlatform{discoverErr: fmt.Errorf("%s", strings.Repeat("ec2: request throttled; ", 2000))}
	config := newTestBGPCloudConfigurationWithAWS()
	config.Finalizers = []string{ConfigFinalizerName}
	s := configTestScheme()

	network := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.openshift.io/v1",
			"kind":       "Network",
			"metadata":   map[string]interface{}{"name": "cluster"},
			"spec":       map[string]interface{}{},
		},
	}
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, network, frrNS, frrPod).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: s,
		PlatformBuilder: func(_ context.Context, _ client.Client, _ *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return mock, nil
		},
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated); err != nil {
		t.Fatalf("getting config: %v", err)
	}

	if updated.Status.Phase != networkingapi.PhaseDegraded {
		t.Fatalf("phase is %s, want Degraded", updated.Status.Phase)
	}

	for _, cond := range updated.Status.Conditions {
		if len(cond.Message) > maxConditionMessage {
			t.Errorf("%s message is %d bytes, over the %d-byte limit", cond.Type, len(cond.Message), maxConditionMessage)
		}
	}

	cond := meta.FindStatusCondition(updated.Status.Conditions, networkingapi.ConditionCloudEndpointsDiscovered)
	if cond == nil || cond.Reason != ReasonCloudDiscoveryFailed {
		t.Fatalf("CloudEndpointsDiscovered = %#v, want reason %s", cond, ReasonCloudDiscoveryFailed)
	}

	if !strings.Contains(cond.Message, "ec2: request throttled; ec2: request throttled") {
		t.Errorf("CloudEndpointsDiscovered message lost the failure: %q", cond.Message[:min(len(cond.Message), 200)])
	}

	// A cut lands at most three bytes short of the limit, backing off to a
	// rune boundary; anything shorter has lost text it had room for.
	if len(cond.Message) < maxConditionMessage-3 {
		t.Errorf("%s message is %d bytes, want it cut at the %d-byte limit", cond.Type, len(cond.Message), maxConditionMessage)
	}
}

// Credentials that have been asked for and not yet minted are a wait,
// not a fault: CCO takes a few seconds, and reporting the operator
// Degraded in that window sends people looking for a problem that is
// about to solve itself.
func TestConfigReconcile_CredentialsPendingIsAWait(t *testing.T) {
	config := newTestBGPCloudConfigurationWithAWS()
	config.Finalizers = []string{ConfigFinalizerName}
	s := configTestScheme()

	network := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.openshift.io/v1",
			"kind":       "Network",
			"metadata":   map[string]interface{}{"name": "cluster"},
			"spec":       map[string]interface{}{},
		},
	}
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, network, frrNS, frrPod).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: s,
		PlatformBuilder: func(_ context.Context, _ client.Client, _ *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return nil, fmt.Errorf("%w: ROLEARN must be set", platform.ErrCredentialsPending)
		},
	}

	result, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}})
	if err != nil {
		t.Fatalf("expected no error while waiting, got %v", err)
	}
	if result.RequeueAfter != 10*time.Second {
		t.Errorf("expected a 10s requeue, got %v", result.RequeueAfter)
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated); err != nil {
		// Every assertion below reads this object. Left unchecked, a failed
		// read leaves it zero and the loop over its conditions finds nothing
		// to assert, so the test passes without having looked at anything.
		t.Fatalf("reading back the BGPCloudConfiguration: %v", err)
	}
	if updated.Status.Phase == networkingapi.PhaseDegraded {
		t.Errorf("expected %s, got Degraded", networkingapi.PhaseConfiguring)
	}
	for _, cond := range updated.Status.Conditions {
		if cond.Type == networkingapi.ConditionCloudEndpointsDiscovered {
			if cond.Status != metav1.ConditionFalse {
				t.Errorf("expected CloudEndpointsDiscovered=False, got %s", cond.Status)
			}
			if cond.Reason != "WaitingForCloudCredentials" {
				t.Errorf("expected reason WaitingForCloudCredentials, got %s", cond.Reason)
			}
			// The reason is a constant; the message is the only place the
			// cause reaches an administrator, so it has to carry what the
			// resolver said rather than a fixed sentence.
			if !strings.Contains(cond.Message, "ROLEARN must be set") {
				t.Errorf("the condition message discards what the resolver said: %q", cond.Message)
			}
			return
		}
	}
	t.Error("CloudEndpointsDiscovered condition not found")
}

func TestConfigReconcile_AWSReconcileFailure(t *testing.T) {
	mock := &mockPlatform{reconcileNodesErr: fmt.Errorf("ec2 API timeout")}
	config := newTestBGPCloudConfigurationWithAWS()
	config.Finalizers = []string{ConfigFinalizerName}
	s := configTestScheme()

	network := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.openshift.io/v1",
			"kind":       "Network",
			"metadata":   map[string]interface{}{"name": "cluster"},
			"spec":       map[string]interface{}{},
		},
	}
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	node := newRouterNode("node-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001")

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, network, frrNS, frrPod, node).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: s,
		PlatformBuilder: func(_ context.Context, _ client.Client, _ *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return mock, nil
		},
	}

	result, _ := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}})
	if result.RequeueAfter != 30*time.Second {
		t.Errorf("expected 30s degraded requeue, got %v", result.RequeueAfter)
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	_ = c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated)
	if updated.Status.Phase != networkingapi.PhaseDegraded {
		t.Errorf("expected Degraded, got %s", updated.Status.Phase)
	}
	for _, cond := range updated.Status.Conditions {
		if cond.Type == networkingapi.ConditionCloudResourcesReconciled {
			if cond.Reason != ReasonCloudReconcileFailed {
				t.Errorf("expected reason CloudReconcileFailed, got %s", cond.Reason)
			}
			return
		}
	}
	t.Error("CloudResourcesReconciled condition not found")
}

func TestConfigReconcile_AWSNodeFiltering(t *testing.T) {
	mock := &mockPlatform{}
	config := newTestBGPCloudConfigurationWithAWS()
	config.Finalizers = []string{ConfigFinalizerName}
	s := configTestScheme()

	network := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.openshift.io/v1",
			"kind":       "Network",
			"metadata":   map[string]interface{}{"name": "cluster"},
			"spec":       map[string]interface{}{},
		},
	}
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}

	completeNodes := []*corev1.Node{
		newRouterNode("node-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001"),
		newRouterNode("node-2", "10.0.2.10", "us-east-1b", "aws:///us-east-1b/i-002"),
		newRouterNode("node-3", "10.0.3.10", "us-east-1c", "aws:///us-east-1c/i-003"),
	}
	missingIP := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-no-ip",
			Labels: map[string]string{"bgp_router": "true", "topology.kubernetes.io/zone": "us-east-1a"},
		},
		Spec: corev1.NodeSpec{ProviderID: "aws:///us-east-1a/i-004"},
	}
	missingAZ := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-no-az",
			Labels: map[string]string{"bgp_router": "true"},
		},
		Spec: corev1.NodeSpec{ProviderID: "aws:///us-east-1a/i-005"},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.4.10"}},
		},
	}

	missingProviderID := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-no-provider",
			Labels: map[string]string{"bgp_router": "true", "topology.kubernetes.io/zone": "us-east-1a"},
		},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.5.10"}},
		},
	}

	objs := []client.Object{config, network, frrNS, frrPod, missingIP, missingAZ, missingProviderID}
	for _, n := range completeNodes {
		objs = append(objs, n)
	}

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(objs...).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: s,
		PlatformBuilder: func(_ context.Context, _ client.Client, _ *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return mock, nil
		},
	}

	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}})
	if err != nil {
		t.Fatalf("reconcile error: %v", err)
	}
	if !mock.reconcileNodesCalled {
		t.Fatal("expected ReconcileNodes to be called")
	}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}); err != nil {
		t.Fatalf("second reconcile error: %v", err)
	}
	if mock.discoverCallCount != 1 {
		t.Errorf("expected incomplete inventory retry to avoid cloud discovery, got %d calls", mock.discoverCallCount)
	}
	if mock.reconcileNodesCallCount != 1 {
		t.Errorf("expected incomplete inventory retry to avoid cloud reconciliation, got %d calls", mock.reconcileNodesCallCount)
	}
	if len(mock.reconcileNodesArgs) != 3 {
		t.Errorf("expected 3 nodes passed to ReconcileNodes, got %d", len(mock.reconcileNodesArgs))
	}
	wantNodes := map[string]bool{"node-1": true, "node-2": true, "node-3": true}
	for _, n := range mock.reconcileNodesArgs {
		if !wantNodes[n.Name] {
			t.Errorf("unexpected node passed to ReconcileNodes: %s", n.Name)
		}
		delete(wantNodes, n.Name)
	}
	if len(wantNodes) != 0 {
		t.Errorf("missing nodes in ReconcileNodes: %v", wantNodes)
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated); err != nil {
		t.Fatalf("get updated config: %v", err)
	}
	if updated.Status.Phase != networkingapi.PhaseConfiguring {
		t.Errorf("expected Configuring, got %s", updated.Status.Phase)
	}
	// Incomplete nodes are a transient wait, not a fault: Progressing, not Degraded.
	assertSummary(t, updated.Status.Conditions, metav1.ConditionFalse, metav1.ConditionTrue, metav1.ConditionFalse)
	for _, cond := range updated.Status.Conditions {
		if cond.Type == networkingapi.ConditionCompleteNodeInventory {
			if cond.Status != metav1.ConditionFalse || cond.Reason != "NodesIncomplete" {
				t.Errorf("expected CompleteNodeInventory=False/NodesIncomplete, got %s/%s", cond.Status, cond.Reason)
			}
			if !strings.Contains(cond.Message, "node-no-ip") ||
				!strings.Contains(cond.Message, "node-no-az") ||
				!strings.Contains(cond.Message, "node-no-provider") {
				t.Errorf("expected message to list incomplete nodes, got %q", cond.Message)
			}
			return
		}
	}
	t.Error("CompleteNodeInventory condition not found")
}

// incompleteInventoryObjects returns an AWS configuration with one complete
// router node and one router node that has no InternalIP.
func incompleteInventoryObjects() []client.Object {
	config := newTestBGPCloudConfigurationWithAWS()
	config.Finalizers = []string{ConfigFinalizerName}
	network := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "operator.openshift.io/v1",
		"kind":       "Network",
		"metadata":   map[string]interface{}{"name": SingletonName},
		"spec":       map[string]interface{}{},
	}}
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "frr-k8s-pod",
			Namespace: FRRNamespace,
			Labels:    map[string]string{"app": "frr-k8s"},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	missingIP := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-no-ip",
			Labels: map[string]string{"bgp_router": "true", "topology.kubernetes.io/zone": "us-east-1a"},
		},
		Spec: corev1.NodeSpec{ProviderID: "aws:///us-east-1a/i-004"},
	}
	return []client.Object{
		config,
		network,
		frrNS,
		frrPod,
		missingIP,
		newRouterNode("node-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001"),
	}
}

// conflictingStatusUpdates makes the next n BGPCloudConfiguration status
// updates fail as if a concurrent writer changed the object first.
func conflictingStatusUpdates(n *int) interceptor.Funcs {
	return interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if _, ok := obj.(*networkingapi.BGPCloudConfiguration); ok && *n > 0 {
				*n = *n - 1
				return apierrors.NewConflict(
					schema.GroupResource{Group: "networking.openshift.io", Resource: "bgpcloudconfigurations"},
					SingletonName,
					fmt.Errorf("the object has been modified"),
				)
			}
			return cl.SubResource(sub).Update(ctx, obj, opts...)
		},
	}
}

func warningCounts(rec *record.FakeRecorder) map[string]int {
	counts := map[string]int{}
	for {
		select {
		case event := <-rec.Events:
			fields := strings.Fields(event)
			if len(fields) > 1 && fields[0] == corev1.EventTypeWarning {
				counts[fields[1]]++
			}
		default:
			return counts
		}
	}
}

func reconcileIncompleteInventory(t *testing.T, mock *mockPlatform, conflicts *int, passes int) map[string]int {
	t.Helper()
	objects := incompleteInventoryObjects()
	s := configTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(objects...).
		WithStatusSubresource(objects[0]).
		WithInterceptorFuncs(conflictingStatusUpdates(conflicts)).
		Build()
	rec := record.NewFakeRecorder(20)
	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: s, Recorder: rec,
		PlatformBuilder: func(context.Context, client.Client, *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return mock, nil
		},
	}
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: SingletonName}}
	for range passes {
		_, _ = r.Reconcile(context.Background(), req)
	}
	return warningCounts(rec)
}

func TestConfigReconcile_NodesIncompleteEmittedOnceAcrossStatusConflict(t *testing.T) {
	conflicts := 1
	got := reconcileIncompleteInventory(t, &mockPlatform{}, &conflicts, 2)
	if got[ReasonNodesIncomplete] != 1 {
		t.Errorf("NodesIncomplete warnings across a conflicted pass and a clean pass = %d, want 1", got[ReasonNodesIncomplete])
	}
}

func TestConfigReconcile_NodesIncompleteEmittedOnceWhenDegradedWriteConflicts(t *testing.T) {
	conflicts := 1
	got := reconcileIncompleteInventory(t, &mockPlatform{reconcileNodesErr: fmt.Errorf("ec2 API timeout")}, &conflicts, 2)
	if got[ReasonNodesIncomplete] != 1 {
		t.Errorf("NodesIncomplete warnings across a conflicted degraded pass and a clean pass = %d, want 1", got[ReasonNodesIncomplete])
	}
}

func TestConfigReconcile_IncompleteAndReconcileFailureEachReportedOnce(t *testing.T) {
	conflicts := 0
	got := reconcileIncompleteInventory(t, &mockPlatform{reconcileNodesErr: fmt.Errorf("ec2 API timeout")}, &conflicts, 2)
	if got[ReasonNodesIncomplete] != 1 || got[ReasonCloudReconcileFailed] != 1 {
		t.Errorf("warnings over two passes = %v, want NodesIncomplete=1 CloudReconcileFailed=1", got)
	}
}

func TestConfigReconcile_ForwardingNodesAreNotPeered(t *testing.T) {
	config := newTestBGPCloudConfigurationWithAWS()
	config.Finalizers = []string{ConfigFinalizerName}
	config.Spec.ForwardingNodeSelector = forwardingLabel

	router := newRouterNode(routerName, "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-router")
	maps.Copy(router.Labels, forwardingLabel)
	worker := newForwardingNode("worker", "10.0.1.20", "us-east-1a", "aws:///us-east-1a/i-worker")
	bystander := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "bystander",
			Labels: map[string]string{"topology.kubernetes.io/zone": "us-east-1a"},
		},
		Spec: corev1.NodeSpec{ProviderID: "aws:///us-east-1a/i-other"},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.1.30"}},
		},
	}
	r, c, mock := newMockCloudReconciler(config, router, worker, bystander)

	cond := reconcileInventory(t, r, c)
	if len(mock.reconcileNodesArgs) != 2 {
		t.Fatalf("ReconcileNodes = %v, want router and worker", nodeNames(mock.reconcileNodesArgs))
	}
	got := map[string]bool{}
	for _, n := range mock.reconcileNodesArgs {
		got[n.Name] = n.ForwardingOnly
	}
	if forwardingOnly, ok := got[routerName]; !ok || forwardingOnly {
		t.Errorf("router ForwardingOnly=%v present=%v, want a speaker", forwardingOnly, ok)
	}
	if forwardingOnly, ok := got["worker"]; !ok || !forwardingOnly {
		t.Errorf("worker ForwardingOnly=%v present=%v, want forwarding-only", forwardingOnly, ok)
	}
	if _, ok := got["bystander"]; ok {
		t.Errorf("bystander was passed to ReconcileNodes")
	}
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("CompleteNodeInventory = %+v, want True", cond)
	}
}

// TestConfigReconcile_ForwardingSelectorWithoutMatchesAddsNoNodes checks that
// a forwarding selector that is unset or matches no nodes leaves only the
// speakers in the inventory, and that the inventory is still complete.
func TestConfigReconcile_ForwardingSelectorWithoutMatchesAddsNoNodes(t *testing.T) {
	tests := []struct {
		name     string
		selector map[string]string
	}{
		{
			name:     "unset",
			selector: nil,
		},
		{
			name:     "matches no nodes",
			selector: map[string]string{"cudn": "typo"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := newTestBGPCloudConfigurationWithAWS()
			config.Finalizers = []string{ConfigFinalizerName}
			config.Spec.ForwardingNodeSelector = tt.selector
			router := newRouterNode(routerName, "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-router")
			worker := newForwardingNode("worker", "10.0.1.20", "us-east-1a", "aws:///us-east-1a/i-worker")
			r, c, mock := newMockCloudReconciler(config, router, worker)

			cond := reconcileInventory(t, r, c)
			if len(mock.reconcileNodesArgs) != 1 || mock.reconcileNodesArgs[0].Name != routerName || mock.reconcileNodesArgs[0].ForwardingOnly {
				t.Fatalf("ReconcileNodes = %+v, want speaker [router]", mock.reconcileNodesArgs)
			}
			if cond == nil || cond.Status != metav1.ConditionTrue {
				t.Errorf("CompleteNodeInventory = %+v, want True", cond)
			}
		})
	}
}

// TestConfigReconcile_IncompleteForwardingNodeHoldsInventory checks that a
// forwarding-only node without the metadata the cloud needs makes the
// inventory incomplete, as an incomplete speaker does, while the complete
// nodes are still reconciled.
func TestConfigReconcile_IncompleteForwardingNodeHoldsInventory(t *testing.T) {
	config := newTestBGPCloudConfigurationWithAWS()
	config.Finalizers = []string{ConfigFinalizerName}
	config.Spec.ForwardingNodeSelector = forwardingLabel
	router := newRouterNode(routerName, "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-router")
	worker := newForwardingNode("worker", "10.0.1.20", "us-east-1a", "")
	r, c, mock := newMockCloudReconciler(config, router, worker)

	cond := reconcileInventory(t, r, c)
	if len(mock.reconcileNodesArgs) != 1 || mock.reconcileNodesArgs[0].Name != routerName {
		t.Fatalf("ReconcileNodes = %v, want [router]", nodeNames(mock.reconcileNodesArgs))
	}
	want := "1 selected node(s) incomplete: worker (missing providerID)"
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Message != want {
		t.Errorf("CompleteNodeInventory = %+v, want False with %q", cond, want)
	}
}

// TestConfigReconcile_ForwardingNodePromotedToSpeaker checks that a node
// initially selected only by forwardingNodeSelector is promoted to a speaker
// when it gains the routerNodeSelector labels, and the inventory hash changes.
func TestConfigReconcile_ForwardingNodePromotedToSpeaker(t *testing.T) {
	config := newTestBGPCloudConfigurationWithAWS()
	config.Finalizers = []string{ConfigFinalizerName}
	config.Spec.ForwardingNodeSelector = forwardingLabel

	router := newRouterNode(routerName, "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-router")
	forwarder := newForwardingNode("forwarder", "10.0.1.30", "us-east-1b", "aws:///us-east-1b/i-forwarder")
	r, c, mock := newMockCloudReconciler(config, router, forwarder)

	// First reconcile: forwarder is forwarding-only.
	reconcileInventory(t, r, c)
	firstNodes := make(map[string]bool, len(mock.reconcileNodesArgs))
	for _, n := range mock.reconcileNodesArgs {
		firstNodes[n.Name] = n.ForwardingOnly
	}
	if !firstNodes["forwarder"] {
		t.Fatalf("first pass: forwarder ForwardingOnly=%v, want true", firstNodes["forwarder"])
	}

	// Promote forwarder to speaker by adding the router label.
	ctx := context.Background()
	node := &corev1.Node{}
	if err := c.Get(ctx, types.NamespacedName{Name: "forwarder"}, node); err != nil {
		t.Fatalf("get forwarder: %v", err)
	}
	node.Labels["bgp_router"] = "true"
	if err := c.Update(ctx, node); err != nil {
		t.Fatalf("update forwarder labels: %v", err)
	}

	// Second reconcile: forwarder should now be a speaker.
	reconcileInventory(t, r, c)
	secondNodes := make(map[string]bool, len(mock.reconcileNodesArgs))
	for _, n := range mock.reconcileNodesArgs {
		secondNodes[n.Name] = n.ForwardingOnly
	}
	if secondNodes["forwarder"] {
		t.Errorf("second pass: forwarder ForwardingOnly=%v, want false (promoted to speaker)", secondNodes["forwarder"])
	}
	if _, ok := secondNodes["forwarder"]; !ok {
		t.Errorf("second pass: forwarder missing from ReconcileNodes")
	}
}

// TestConfigReconcile_ForwardingSelectorRemovedDropsForwardingNodes checks
// that removing forwardingNodeSelector from the spec reduces the reconciled
// set to speakers only — the controller does not attempt to revert the
// cloud-side forwarding flag.
func TestConfigReconcile_ForwardingSelectorRemovedDropsForwardingNodes(t *testing.T) {
	config := newTestBGPCloudConfigurationWithAWS()
	config.Finalizers = []string{ConfigFinalizerName}
	config.Spec.ForwardingNodeSelector = forwardingLabel

	router := newRouterNode(routerName, "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-router")
	worker := newForwardingNode("worker", "10.0.1.20", "us-east-1a", "aws:///us-east-1a/i-worker")
	r, c, mock := newMockCloudReconciler(config, router, worker)

	// First reconcile: both nodes present.
	reconcileInventory(t, r, c)
	if len(mock.reconcileNodesArgs) != 2 {
		t.Fatalf("first pass: ReconcileNodes got %v, want [router, worker]", nodeNames(mock.reconcileNodesArgs))
	}

	// Remove the forwarding selector from the config.
	ctx := context.Background()
	cfg := &networkingapi.BGPCloudConfiguration{}
	if err := c.Get(ctx, types.NamespacedName{Name: "cluster"}, cfg); err != nil {
		t.Fatalf("get config: %v", err)
	}
	cfg.Spec.ForwardingNodeSelector = nil
	if err := c.Update(ctx, cfg); err != nil {
		t.Fatalf("update config: %v", err)
	}

	// Second reconcile: only the speaker should remain.
	reconcileInventory(t, r, c)
	if len(mock.reconcileNodesArgs) != 1 || mock.reconcileNodesArgs[0].Name != routerName {
		t.Errorf("second pass: ReconcileNodes got %v, want [router]", nodeNames(mock.reconcileNodesArgs))
	}
	if mock.reconcileNodesArgs[0].ForwardingOnly {
		t.Errorf("second pass: router ForwardingOnly=true, want false")
	}
}

func TestRouterInventoryHash(t *testing.T) {
	speaker := platform.RouterNode{
		Name:       "node-1",
		PrivateIP:  "10.0.1.10",
		Zone:       "us-east-1a",
		ProviderID: "aws:///us-east-1a/i-001",
	}
	forwarding := speaker
	forwarding.ForwardingOnly = true
	other := platform.RouterNode{
		Name:       "node-2",
		PrivateIP:  "10.0.1.11",
		Zone:       "us-east-1b",
		ProviderID: "aws:///us-east-1b/i-002",
	}

	// preRoleHash is the hash before the role was added to it.
	preRoleHash := func(n platform.RouterNode) string {
		h := sha256.New()
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00", n.Name, n.PrivateIP, n.Zone, n.ProviderID)
		return fmt.Sprintf("%x", h.Sum(nil))
	}

	tests := []struct {
		name      string
		inventory []platform.RouterNode
		compareTo string
		wantEqual bool
	}{
		{
			name:      "node order does not matter",
			inventory: []platform.RouterNode{other, speaker},
			compareTo: routerInventoryHash([]platform.RouterNode{speaker, other}, nil),
			wantEqual: true,
		},
		{
			name:      "role change changes the hash",
			inventory: []platform.RouterNode{forwarding},
			compareTo: routerInventoryHash([]platform.RouterNode{speaker}, nil),
			wantEqual: false,
		},
		{
			// Otherwise every upgraded cluster gets one extra cloud pass.
			name:      "inventory without forwarding-only nodes keeps the pre-role hash",
			inventory: []platform.RouterNode{speaker},
			compareTo: preRoleHash(speaker),
			wantEqual: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := routerInventoryHash(tt.inventory, nil)
			if (got == tt.compareTo) != tt.wantEqual {
				t.Errorf("hash = %s, compareTo = %s, want equal = %v", got, tt.compareTo, tt.wantEqual)
			}
		})
	}
}

func nodeNames(nodes []platform.RouterNode) []string {
	names := make([]string, len(nodes))
	for i, n := range nodes {
		names[i] = n.Name
	}
	return names
}

func TestConfigReconcile_DeleteSucceedsWithCredentialFailure(t *testing.T) {
	now := metav1.Now()
	config := newTestBGPCloudConfigurationWithAWS()
	config.Finalizers = []string{ConfigFinalizerName}
	config.DeletionTimestamp = &now

	s := configTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: s,
		PlatformBuilder: func(_ context.Context, _ client.Client, _ *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return nil, &platform.CredentialError{Msg: "invalid credentials"}
		},
	}

	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}})
	if err != nil {
		t.Fatalf("deletion should succeed even with credential failure, got: %v", err)
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	_ = c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated)
	for _, f := range updated.Finalizers {
		if f == ConfigFinalizerName {
			t.Error("finalizer should be removed even when AWS credentials are invalid")
		}
	}
}

func TestConfigReconcile_DeleteSuccessful(t *testing.T) {
	mock := &mockPlatform{}
	now := metav1.Now()
	config := newTestBGPCloudConfigurationWithAWS()
	config.UID = testConfigUID
	config.Finalizers = []string{ConfigFinalizerName}
	config.DeletionTimestamp = &now

	frrObj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "frrk8s.metallb.io/v1beta1",
			"kind":       "FRRConfiguration",
			"metadata": map[string]interface{}{
				"name":      "bgp-cc-1",
				"namespace": FRRNamespace,
				"labels":    map[string]interface{}{LabelManagedBy: LabelManagedByVal},
			},
		},
	}
	withBGPCloudConfigurationOwner(frrObj, config)

	s := configTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, frrObj).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: s,
		PlatformBuilder: func(_ context.Context, _ client.Client, _ *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return mock, nil
		},
	}

	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !mock.discoverCalled {
		t.Error("expected DiscoverEndpoints to be called before cleanup")
	}
	if !mock.cleanupCalled {
		t.Error("expected Cleanup to be called during deletion")
	}

	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(FRRConfigurationGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: "bgp-cc-1", Namespace: FRRNamespace}, obj); err == nil {
		t.Error("FRRConfiguration should be deleted during cleanup")
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	_ = c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated)
	for _, f := range updated.Finalizers {
		if f == ConfigFinalizerName {
			t.Error("finalizer should be removed after successful deletion")
		}
	}
}

// TestDefaultPlatformBuilder_EveryEnumValueDispatches walks the enum itself
// rather than a list maintained beside it.
//
// A value added to the API and never given a builder is the failure this
// exists for: every other test injects a fake through PlatformBuilder and
// never reaches this switch, so a missing arm compiles, passes and then fails
// on a cluster with "no platform implementation".
//
// An error is expected here rather than a platform, because building one reads
// Infrastructure/cluster and the fake client has none. What must not happen is
// falling through to the default arm.
func TestDefaultPlatformBuilder_EveryEnumValueDispatches(t *testing.T) {
	for _, p := range networkingapi.AllPlatforms {
		if p == networkingapi.PlatformManual {
			continue // Manual builds no platform by design.
		}
		t.Run(string(p), func(t *testing.T) {
			config := newTestBGPCloudConfigurationWithAWS()
			config.Spec.Platform = p
			c := fake.NewClientBuilder().WithScheme(configTestScheme()).Build()

			_, err := defaultPlatformBuilder(context.Background(), c, config)
			if err != nil && strings.Contains(err.Error(), "no platform implementation") {
				t.Errorf("%s reached the default arm: %v", p, err)
			}
		})
	}
}

// TestConfigReconcile_ManualSkipsPlatform pins that a Manual configuration
// constructs no cloud platform and reports none of the cloud conditions, so it
// needs no cloud credentials.
//
// The gate moved from "is spec.aws set" to "is the platform Manual", and that
// expression is the only thing standing between a Manual cluster and an
// attempt to reach a cloud API it has no business calling.
func TestConfigReconcile_ManualSkipsPlatform(t *testing.T) {
	config := newTestBGPCloudConfiguration() // Platform: Manual
	s := configTestScheme()

	network := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.openshift.io/v1",
			"kind":       "Network",
			"metadata":   map[string]interface{}{"name": "cluster"},
			"spec":       map[string]interface{}{},
		},
	}
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, network, frrNS, frrPod).
		WithStatusSubresource(config).
		Build()

	builderCalled := false
	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: s,
		PlatformBuilder: func(_ context.Context, _ client.Client, _ *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			builderCalled = true
			return &mockPlatform{}, nil
		},
	}

	_, _ = r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}})
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}); err != nil {
		t.Fatalf("reconcile error: %v", err)
	}

	if builderCalled {
		t.Error("Manual must not construct a cloud platform")
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	_ = c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated)
	for _, cond := range updated.Status.Conditions {
		if cond.Type == networkingapi.ConditionCloudEndpointsDiscovered ||
			cond.Type == networkingapi.ConditionCloudResourcesReconciled {
			t.Errorf("Manual must not report %s", cond.Type)
		}
	}
	if len(updated.Status.PeerGroups) != 0 {
		t.Errorf("Manual discovers nothing, so status.peerGroups should be empty, got %d", len(updated.Status.PeerGroups))
	}
}

func TestConfigReconcile_ManualClearsStaleCloudStatus(t *testing.T) {
	config := newTestBGPCloudConfiguration()
	config.Status.PeerGroups = []networkingapi.PeerGroupStatus{
		{Key: "us-east-1a", Neighbors: []networkingapi.BGPNeighbor{{Address: "10.0.1.47", RemoteASN: 64512}}},
	}
	config.Status.Conditions = []metav1.Condition{
		{Type: networkingapi.ConditionCloudEndpointsDiscovered, Status: metav1.ConditionTrue, Reason: "Discovered"},
		{Type: networkingapi.ConditionCloudResourcesReconciled, Status: metav1.ConditionTrue, Reason: "Reconciled"},
		{Type: networkingapi.ConditionCompleteNodeInventory, Status: metav1.ConditionTrue, Reason: "Complete"},
	}
	s := configTestScheme()

	network := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.openshift.io/v1",
			"kind":       "Network",
			"metadata":   map[string]interface{}{"name": "cluster"},
			"spec":       map[string]interface{}{},
		},
	}
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, network, frrNS, frrPod).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}); err != nil {
		t.Fatalf("reconcile error: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}); err != nil {
		t.Fatalf("reconcile error: %v", err)
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	_ = c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated)
	if len(updated.Status.PeerGroups) != 0 {
		t.Errorf("expected stale peerGroups cleared, got %d", len(updated.Status.PeerGroups))
	}
	for _, cond := range updated.Status.Conditions {
		if cond.Type == networkingapi.ConditionCloudEndpointsDiscovered ||
			cond.Type == networkingapi.ConditionCloudResourcesReconciled {
			t.Errorf("expected stale %s removed", cond.Type)
		}
	}
}

// TestConfigReconcile_CloudSteadyStateDoesNotRewriteStatus guards the hot loop
// that clearing cloud conditions before every platform re-eval would cause: the
// conditions get re-added with a fresh LastTransitionTime, the status write
// differs from etcd, and (with no generation predicate) the write re-enqueues
// the singleton forever. A steady-state reconcile must not write status.
func TestConfigReconcile_CloudSteadyStateDoesNotRewriteStatus(t *testing.T) {
	mock := &mockPlatform{}
	config := newTestBGPCloudConfigurationWithAWS()
	s := configTestScheme()

	network := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.openshift.io/v1",
			"kind":       "Network",
			"metadata":   map[string]interface{}{"name": "cluster"},
			"spec":       map[string]interface{}{},
		},
	}
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	node := newRouterNode("node-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001")

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, network, frrNS, frrPod, node).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: s,
		PlatformBuilder: func(_ context.Context, _ client.Client, _ *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return mock, nil
		},
	}
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}

	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile 1: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile 2: %v", err)
	}

	settled := &networkingapi.BGPCloudConfiguration{}
	if err := c.Get(context.Background(), req.NamespacedName, settled); err != nil {
		t.Fatalf("get after settle: %v", err)
	}
	if settled.Status.Phase != networkingapi.PhaseReady {
		t.Fatalf("expected Ready before steady-state check, got %s", settled.Status.Phase)
	}
	rvBefore := settled.ResourceVersion

	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("steady-state reconcile: %v", err)
	}
	after := &networkingapi.BGPCloudConfiguration{}
	if err := c.Get(context.Background(), req.NamespacedName, after); err != nil {
		t.Fatalf("get after steady-state reconcile: %v", err)
	}
	if after.ResourceVersion != rvBefore {
		t.Errorf("steady-state reconcile rewrote status: resourceVersion %s -> %s", rvBefore, after.ResourceVersion)
	}
}

// TestConfigReconcile_CredentialFailureClearsStalePeerGroups verifies that a
// credential failure clears the cloud peering plan reported from a prior
// success, rather than leaving stale endpoints alongside the degraded status.
func TestConfigReconcile_CredentialFailureClearsStalePeerGroups(t *testing.T) {
	config := newTestBGPCloudConfigurationWithAWS()
	config.Finalizers = []string{ConfigFinalizerName}
	config.Status.PeerGroups = []networkingapi.PeerGroupStatus{
		{Key: "us-east-1a", Neighbors: []networkingapi.BGPNeighbor{{Address: "10.0.1.47", RemoteASN: 64512}}},
	}
	config.Status.Conditions = []metav1.Condition{
		{Type: networkingapi.ConditionCloudEndpointsDiscovered, Status: metav1.ConditionTrue, Reason: "Discovered"},
	}
	s := configTestScheme()

	network := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.openshift.io/v1",
			"kind":       "Network",
			"metadata":   map[string]interface{}{"name": "cluster"},
			"spec":       map[string]interface{}{},
		},
	}
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, network, frrNS, frrPod).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: s,
		PlatformBuilder: func(_ context.Context, _ client.Client, _ *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return nil, &platform.CredentialError{Msg: "invalid credentials"}
		},
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	_ = c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated)
	if len(updated.Status.PeerGroups) != 0 {
		t.Errorf("expected stale peerGroups cleared on credential failure, got %d", len(updated.Status.PeerGroups))
	}
	if updated.Status.Phase != networkingapi.PhaseDegraded {
		t.Errorf("expected Degraded, got %s", updated.Status.Phase)
	}
	got := meta.FindStatusCondition(updated.Status.Conditions, networkingapi.ConditionCloudEndpointsDiscovered)
	if got == nil || got.Status != metav1.ConditionFalse || got.Reason != ReasonCloudCredentialsInvalid {
		t.Errorf("CloudEndpointsDiscovered = %+v, want False/%s", got, ReasonCloudCredentialsInvalid)
	}
}

// TestDefaultPlatformBuilder_UnknownPlatform pins what the default arm is for.
func TestDefaultPlatformBuilder_UnknownPlatform(t *testing.T) {
	config := newTestBGPCloudConfigurationWithAWS()
	config.Spec.Platform = networkingapi.PlatformType("Nowhere")
	c := fake.NewClientBuilder().WithScheme(configTestScheme()).Build()

	_, err := defaultPlatformBuilder(context.Background(), c, config)
	if err == nil || !strings.Contains(err.Error(), "no platform implementation") {
		t.Errorf("expected an unknown platform to be refused, got %v", err)
	}
}

// --- Network patch ownership tracking (Phase 1) ---

func TestConfigReconcile_SetsNetworkOwnershipWhenNotPreExisting(t *testing.T) {
	config := newTestBGPCloudConfiguration()
	s := configTestScheme()
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, newEmptyNetwork(), frrNS, frrPod).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}); err != nil {
		t.Fatalf("first reconcile error: %v", err)
	}
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}})
	if err != nil {
		t.Fatalf("reconcile error: %v", err)
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated); err != nil {
		t.Fatalf("failed to get config: %v", err)
	}
	if updated.Status.FRRProviderOwnership != networkingapi.NetworkPatchOwnershipOwned {
		t.Error("expected FRRProviderOwnership=Owned when FRR was not active before first patch")
	}
	if updated.Status.RouteAdvertisementsOwnership != networkingapi.NetworkPatchOwnershipOwned {
		t.Error("expected RouteAdvertisementsOwnership=Owned when routeAdvertisements was not Enabled before first patch")
	}
}

func TestConfigReconcile_DoesNotPersistOwnedWhenNetworkPatchFails(t *testing.T) {
	config := newTestBGPCloudConfiguration()
	s := configTestScheme()
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, newEmptyNetwork(), frrNS, frrPod).
		WithStatusSubresource(config).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if obj.GetObjectKind().GroupVersionKind() == NetworkGVK {
					return fmt.Errorf("injected patch failure")
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}); err != nil {
		t.Fatalf("first reconcile error: %v", err)
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated); err != nil {
		t.Fatalf("failed to get config: %v", err)
	}
	if updated.Status.FRRProviderOwnership != "" {
		t.Errorf("FRRProviderOwnership=%q, want empty when Network patch failed", updated.Status.FRRProviderOwnership)
	}
	if updated.Status.RouteAdvertisementsOwnership != "" {
		t.Errorf("RouteAdvertisementsOwnership=%q, want empty when Network patch failed", updated.Status.RouteAdvertisementsOwnership)
	}
}

func TestConfigReconcile_RevertsNetworkPatchWhenOwnershipPersistFails(t *testing.T) {
	config := newTestBGPCloudConfiguration()
	s := configTestScheme()
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, newEmptyNetwork(), frrNS, frrPod).
		WithStatusSubresource(config).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if subResourceName == "status" {
					return fmt.Errorf("injected status patch failure")
				}
				return cl.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}); err == nil {
		t.Fatal("expected reconcile to fail when persisting ownership fails")
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated); err != nil {
		t.Fatalf("failed to get config: %v", err)
	}
	if updated.Status.FRRProviderOwnership != "" {
		t.Errorf("FRRProviderOwnership=%q, want empty after rollback", updated.Status.FRRProviderOwnership)
	}
	if updated.Status.RouteAdvertisementsOwnership != "" {
		t.Errorf("RouteAdvertisementsOwnership=%q, want empty after rollback", updated.Status.RouteAdvertisementsOwnership)
	}

	network := &unstructured.Unstructured{}
	network.SetGroupVersionKind(NetworkGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, network); err != nil {
		t.Fatalf("failed to read Network: %v", err)
	}
	if networkHasFRRProvider(t, network) {
		t.Error("FRR should be removed from Network/cluster after rollback")
	}
	if got := mustNetworkRouteAds(t, network); got != RouteAdvertisementsDisabled {
		t.Errorf("routeAdvertisements = %q, want %q after rollback", got, RouteAdvertisementsDisabled)
	}
}

func TestConfigReconcile_SetsExternalOwnershipWhenFRRPreExisting(t *testing.T) {
	// Network/cluster already has FRR before the operator starts (External ownership).
	config := newTestBGPCloudConfiguration()
	s := configTestScheme()
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, newFRREnabledNetwork(), frrNS, frrPod).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}); err != nil {
		t.Fatalf("first reconcile error: %v", err)
	}
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}})
	if err != nil {
		t.Fatalf("reconcile error: %v", err)
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated); err != nil {
		t.Fatalf("failed to get config: %v", err)
	}
	if updated.Status.FRRProviderOwnership != networkingapi.NetworkPatchOwnershipExternal {
		t.Errorf("expected FRRProviderOwnership=External when FRR was already active, got %q", updated.Status.FRRProviderOwnership)
	}
	if updated.Status.RouteAdvertisementsOwnership != networkingapi.NetworkPatchOwnershipExternal {
		t.Errorf("expected RouteAdvertisementsOwnership=External when routeAdvertisements was already Enabled, got %q", updated.Status.RouteAdvertisementsOwnership)
	}
}

func TestConfigReconcile_FullReconcile_AdoptsLegacyManagedFRRConfiguration(t *testing.T) {
	config := newTestBGPCloudConfiguration()
	config.UID = testConfigUID
	s := configTestScheme()

	network := newEmptyNetwork()
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	legacyManagedFRR := newFRRConfigObject("bgp-cc-1", map[string]interface{}{LabelManagedBy: LabelManagedByVal}, "true")

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, network, frrNS, frrPod, legacyManagedFRR).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}); err != nil {
		t.Fatalf("first reconcile error: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}); err != nil {
		t.Fatalf("reconcile error: %v", err)
	}

	frrConfig := &unstructured.Unstructured{}
	frrConfig.SetGroupVersionKind(FRRConfigurationGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: "bgp-cc-1", Namespace: FRRNamespace}, frrConfig); err != nil {
		t.Fatalf("failed to get adopted FRRConfiguration: %v", err)
	}
	if len(frrConfig.GetOwnerReferences()) == 0 {
		t.Fatal("expected legacy managed FRRConfiguration to be adopted")
	}
}

func TestConfigReconcile_PartialNetworkOwnership(t *testing.T) {
	cases := []struct {
		name                             string
		network                          *unstructured.Unstructured
		wantFRRProviderOwnership         networkingapi.NetworkPatchOwnership
		wantRouteAdvertisementsOwnership networkingapi.NetworkPatchOwnership
	}{
		{
			name: "FRR already in providers, claim only route ads",
			network: newNetworkObject(map[string]interface{}{
				"additionalRoutingCapabilities": map[string]interface{}{
					"providers": []interface{}{FRRProviderName},
				},
			}),
			wantFRRProviderOwnership:         networkingapi.NetworkPatchOwnershipExternal,
			wantRouteAdvertisementsOwnership: networkingapi.NetworkPatchOwnershipOwned,
		},
		{
			name: "route ads already Enabled, claim only FRR",
			network: newNetworkObject(map[string]interface{}{
				"defaultNetwork": map[string]interface{}{
					"ovnKubernetesConfig": map[string]interface{}{
						"routeAdvertisements": RouteAdvertisementsOn,
					},
				},
			}),
			wantFRRProviderOwnership:         networkingapi.NetworkPatchOwnershipOwned,
			wantRouteAdvertisementsOwnership: networkingapi.NetworkPatchOwnershipExternal,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := newTestBGPCloudConfiguration()
			s := configTestScheme()
			frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
			frrPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning},
			}
			c := fake.NewClientBuilder().WithScheme(s).
				WithObjects(config, tc.network, frrNS, frrPod).
				WithStatusSubresource(config).
				Build()
			r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}
			req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}
			if _, err := r.Reconcile(context.Background(), req); err != nil {
				t.Fatalf("first reconcile: %v", err)
			}
			if _, err := r.Reconcile(context.Background(), req); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			updated := &networkingapi.BGPCloudConfiguration{}
			if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated); err != nil {
				t.Fatalf("get config: %v", err)
			}
			if updated.Status.FRRProviderOwnership != tc.wantFRRProviderOwnership {
				t.Errorf("FRRProviderOwnership=%q, want %q", updated.Status.FRRProviderOwnership, tc.wantFRRProviderOwnership)
			}
			if updated.Status.RouteAdvertisementsOwnership != tc.wantRouteAdvertisementsOwnership {
				t.Errorf("RouteAdvertisementsOwnership=%q, want %q", updated.Status.RouteAdvertisementsOwnership, tc.wantRouteAdvertisementsOwnership)
			}
			gotNetwork := &unstructured.Unstructured{}
			gotNetwork.SetGroupVersionKind(NetworkGVK)
			if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, gotNetwork); err != nil {
				t.Fatalf("get Network: %v", err)
			}
			if tc.wantRouteAdvertisementsOwnership == networkingapi.NetworkPatchOwnershipOwned && mustNetworkRouteAds(t, gotNetwork) != RouteAdvertisementsOn {
				t.Error("expected routeAdvertisements Enabled after claiming RouteAdvertisementsOwnership=Owned")
			}
			if tc.wantFRRProviderOwnership == networkingapi.NetworkPatchOwnershipOwned {
				hasFRR := false
				for _, p := range mustNetworkProviders(t, gotNetwork) {
					if p == FRRProviderName {
						hasFRR = true
					}
				}
				if !hasFRR {
					t.Error("expected FRR in providers after claiming FRRProviderOwnership=Owned")
				}
			}
		})
	}
}

func TestConfigReconcile_ConcurrentFRREnableSettlesExternalOwnership(t *testing.T) {
	config := newTestBGPCloudConfiguration()
	s := configTestScheme()
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}

	patchCalls := 0
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, newEmptyNetwork(), frrNS, frrPod).
		WithStatusSubresource(config).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if obj.GetObjectKind().GroupVersionKind() != NetworkGVK {
					return cl.Patch(ctx, obj, patch, opts...)
				}
				if patchCalls == 0 {
					patchCalls++
					latest := &unstructured.Unstructured{}
					latest.SetGroupVersionKind(NetworkGVK)
					if err := cl.Get(ctx, types.NamespacedName{Name: SingletonName}, latest); err != nil {
						return err
					}
					if err := unstructured.SetNestedStringSlice(latest.Object, []string{FRRProviderName}, "spec", "additionalRoutingCapabilities", "providers"); err != nil {
						return err
					}
					if err := cl.Update(ctx, latest); err != nil {
						return err
					}
					return apierrors.NewConflict(schema.GroupResource{Group: NetworkGVK.Group, Resource: "networks"}, SingletonName, fmt.Errorf("injected conflict"))
				}
				patchCalls++
				return cl.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated); err != nil {
		t.Fatalf("get config: %v", err)
	}
	if updated.Status.FRRProviderOwnership != networkingapi.NetworkPatchOwnershipExternal {
		t.Fatalf("FRRProviderOwnership=%q, want %q", updated.Status.FRRProviderOwnership, networkingapi.NetworkPatchOwnershipExternal)
	}
	if updated.Status.RouteAdvertisementsOwnership != networkingapi.NetworkPatchOwnershipOwned {
		t.Fatalf("RouteAdvertisementsOwnership=%q, want %q", updated.Status.RouteAdvertisementsOwnership, networkingapi.NetworkPatchOwnershipOwned)
	}

	network := &unstructured.Unstructured{}
	network.SetGroupVersionKind(NetworkGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: SingletonName}, network); err != nil {
		t.Fatalf("get network: %v", err)
	}
	if !networkHasFRRProvider(t, network) {
		t.Fatal("expected FRR in providers")
	}
	if got := mustNetworkRouteAds(t, network); got != RouteAdvertisementsOn {
		t.Fatalf("routeAdvertisements=%q, want %q", got, RouteAdvertisementsOn)
	}
	if patchCalls < 2 {
		t.Fatalf("expected retry after conflict, got %d patch call(s)", patchCalls)
	}
}

// --- reconcileDelete: Network unpatch ---

func TestConfigReconcile_DeleteUnpatchesNetworkWhenOwned(t *testing.T) {
	now := metav1.Now()
	config := newTestBGPCloudConfiguration()
	config.UID = testConfigUID
	config.Finalizers = []string{ConfigFinalizerName}
	config.DeletionTimestamp = &now
	config.Status.FRRProviderOwnership = networkingapi.NetworkPatchOwnershipOwned
	config.Status.RouteAdvertisementsOwnership = networkingapi.NetworkPatchOwnershipOwned

	managedFRR := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "frrk8s.metallb.io/v1beta1", "kind": "FRRConfiguration",
		"metadata": map[string]interface{}{
			"name":       "bgp-cc-1",
			"namespace":  FRRNamespace,
			"labels":     map[string]interface{}{LabelManagedBy: LabelManagedByVal},
			"finalizers": []interface{}{"frrk8s.metallb.io/finalizer"},
		},
	}}
	withBGPCloudConfigurationOwner(managedFRR, config)

	s := configTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, newFRREnabledNetwork(), managedFRR).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	frrObj := &unstructured.Unstructured{}
	frrObj.SetGroupVersionKind(FRRConfigurationGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: "bgp-cc-1", Namespace: FRRNamespace}, frrObj); err != nil {
		if !apierrors.IsNotFound(err) {
			t.Fatalf("failed to get managed FRRConfiguration: %v", err)
		}
	} else if frrObj.GetDeletionTimestamp().IsZero() {
		t.Error("managed FRRConfiguration should be deleted or terminating")
	}

	updated := &networkingapi.BGPCloudConfiguration{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated); err != nil {
		if !apierrors.IsNotFound(err) {
			t.Fatalf("failed to get config after delete: %v", err)
		}
	} else {
		for _, f := range updated.Finalizers {
			if f == ConfigFinalizerName {
				t.Error("finalizer should be removed after delete")
			}
		}
	}

	network := &unstructured.Unstructured{}
	network.SetGroupVersionKind(NetworkGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, network); err != nil {
		t.Fatalf("failed to read Network: %v", err)
	}
	if networkHasFRRProvider(t, network) {
		t.Error("FRR should be removed from Network/cluster after delete")
	}
	if got := mustNetworkRouteAds(t, network); got != RouteAdvertisementsDisabled {
		t.Errorf("routeAdvertisements = %q, want %q after delete", got, RouteAdvertisementsDisabled)
	}
}

// assertDeletionCompleted checks that the finalizer is gone, which for the fake
// client means the object is either finalizer-free or already collected.
func assertDeletionCompleted(t *testing.T, c client.Client) {
	t.Helper()
	updated := &networkingapi.BGPCloudConfiguration{}
	err := c.Get(context.Background(), types.NamespacedName{Name: SingletonName}, updated)
	if apierrors.IsNotFound(err) {
		return // finalizer removed and the object collected
	}
	if err != nil {
		t.Fatalf("failed to get config after delete: %v", err)
	}
	if slices.Contains(updated.Finalizers, ConfigFinalizerName) {
		t.Error("deletion must complete: the finalizer must not be retained on a cleanup failure")
	}
}

// Reverting Network/cluster is best effort. A failing unpatch must not hold the
// BGPCloudConfiguration in Terminating: deletion completes and the leftover
// Network/cluster state is an administrator's problem, not a wedged finalizer.
func TestConfigReconcile_DeleteCompletesWhenUnpatchFails(t *testing.T) {
	now := metav1.Now()
	config := newTestBGPCloudConfiguration()
	config.Finalizers = []string{ConfigFinalizerName}
	config.DeletionTimestamp = &now
	config.Status.FRRProviderOwnership = networkingapi.NetworkPatchOwnershipOwned
	config.Status.RouteAdvertisementsOwnership = networkingapi.NetworkPatchOwnershipOwned
	s := configTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, newFRREnabledNetwork()).
		WithStatusSubresource(config).
		WithInterceptorFuncs(interceptor.Funcs{
			// Fail the Network/cluster revert patch to simulate a webhook rejection
			// or transient API error during unpatch.
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if obj.GetObjectKind().GroupVersionKind() == NetworkGVK {
					return fmt.Errorf("injected patch failure")
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}
	res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: SingletonName}})
	if err != nil {
		t.Fatalf("deletion must not fail when the Network unpatch fails, got: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("deletion must not requeue after giving up on the unpatch, got RequeueAfter=%v", res.RequeueAfter)
	}
	assertDeletionCompleted(t, c)
}

// The same policy when we cannot even tell whether other consumers exist: leave
// Network/cluster untouched (we might still be needed) and finish the deletion.
func TestConfigReconcile_DeleteCompletesWhenFRRListFails(t *testing.T) {
	now := metav1.Now()
	config := newTestBGPCloudConfiguration()
	config.UID = testConfigUID
	config.Finalizers = []string{ConfigFinalizerName}
	config.DeletionTimestamp = &now
	config.Status.FRRProviderOwnership = networkingapi.NetworkPatchOwnershipOwned
	config.Status.RouteAdvertisementsOwnership = networkingapi.NetworkPatchOwnershipOwned
	managedFRR := newForeignFRRConfig(FRRNamespace, "bgp-cc-1", map[string]interface{}{LabelManagedBy: LabelManagedByVal})
	withBGPCloudConfigurationOwner(managedFRR, config)
	listCalls := 0
	s := configTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, newFRREnabledNetwork(), managedFRR).
		WithStatusSubresource(config).
		WithInterceptorFuncs(interceptor.Funcs{
			// The first unstructured list belongs to DeleteFRRConfigurations; fail the
			// second one, which is the foreign-consumer check before the unpatch.
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*unstructured.UnstructuredList); ok {
					listCalls++
					if listCalls == 2 {
						return fmt.Errorf("injected FRR list failure")
					}
				}
				return cl.List(ctx, list, opts...)
			},
		}).
		Build()
	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}
	res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: SingletonName}})
	if err != nil {
		t.Fatalf("deletion must not fail when listing FRRConfigurations fails, got: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("deletion must not requeue after giving up on the unpatch, got RequeueAfter=%v", res.RequeueAfter)
	}
	assertDeletionCompleted(t, c)
	// We could not prove nobody else needs the patch, so it must be left alone.
	network := mustGetNetwork(t, c)
	if !networkHasFRRProvider(t, network) {
		t.Error("Network/cluster must be left patched when the foreign-consumer check could not run")
	}
}
func TestConfigReconcile_DeleteSkipsUnpatchWhenNotOwned(t *testing.T) {
	// FRR was pre-existing; delete must not unpatch Network/cluster.
	now := metav1.Now()
	config := newTestBGPCloudConfiguration()
	config.Finalizers = []string{ConfigFinalizerName}
	config.DeletionTimestamp = &now

	s := configTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, newFRREnabledNetwork()).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	network := &unstructured.Unstructured{}
	network.SetGroupVersionKind(NetworkGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, network); err != nil {
		t.Fatalf("failed to read Network: %v", err)
	}
	providers := mustNetworkProviders(t, network)
	hasFRR := false
	for _, p := range providers {
		if p == FRRProviderName {
			hasFRR = true
		}
	}
	if !hasFRR {
		t.Error("Network should not be unpatched when FRRProviderOwnership is not Owned")
	}
	if mustNetworkRouteAds(t, network) != RouteAdvertisementsOn {
		t.Error("routeAdvertisements should remain Enabled when RouteAdvertisementsOwnership is not Owned")
	}
}

func TestConfigReconcile_DeleteSkipsUnpatchWhenExternalFRRConfigExists(t *testing.T) {
	now := metav1.Now()
	config := newTestBGPCloudConfiguration()
	config.UID = testConfigUID
	config.Finalizers = []string{ConfigFinalizerName}
	config.DeletionTimestamp = &now
	config.Status.FRRProviderOwnership = networkingapi.NetworkPatchOwnershipOwned
	config.Status.RouteAdvertisementsOwnership = networkingapi.NetworkPatchOwnershipOwned

	externalFRR := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "frrk8s.metallb.io/v1beta1", "kind": "FRRConfiguration",
		"metadata": map[string]interface{}{
			"name": "external-frr", "namespace": FRRNamespace,
			"labels": map[string]interface{}{"owner": "metallb"},
		},
	}}
	managedFRR := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "frrk8s.metallb.io/v1beta1", "kind": "FRRConfiguration",
		"metadata": map[string]interface{}{
			"name": "bgp-cc-1", "namespace": FRRNamespace,
			"labels": map[string]interface{}{LabelManagedBy: LabelManagedByVal},
		},
	}}
	withBGPCloudConfigurationOwner(managedFRR, config)

	s := configTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, newFRREnabledNetwork(), externalFRR, managedFRR).
		WithStatusSubresource(config).
		Build()

	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}
	res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Error("deletion should requeue while an external FRRConfiguration still exists")
	}

	network := &unstructured.Unstructured{}
	network.SetGroupVersionKind(NetworkGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, network); err != nil {
		t.Fatalf("failed to read Network: %v", err)
	}
	providers := mustNetworkProviders(t, network)
	hasFRR := false
	for _, p := range providers {
		if p == FRRProviderName {
			hasFRR = true
		}
	}
	if !hasFRR {
		t.Error("Network should not be unpatched when external FRRConfiguration still exists")
	}
	if mustNetworkRouteAds(t, network) != RouteAdvertisementsOn {
		t.Error("routeAdvertisements should remain Enabled when external FRRConfiguration still exists")
	}

	// The finalizer must be retained so ownership survives until the external
	// consumer is gone; otherwise nothing could ever revert the Network patch.
	updated := &networkingapi.BGPCloudConfiguration{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster"}, updated); err != nil {
		t.Fatalf("BGPCloudConfiguration should still exist (finalizer retained): %v", err)
	}
	if !slices.Contains(updated.Finalizers, ConfigFinalizerName) {
		t.Error("finalizer should be retained while an external FRRConfiguration still exists")
	}

	cond := meta.FindStatusCondition(updated.Status.Conditions, ConditionDeletionBlocked)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != ReasonExternalFRRConfigsExist {
		t.Errorf("expected DeletionBlocked=True/%s condition, got %+v", ReasonExternalFRRConfigsExist, cond)
	}
}

// --- Drift on Network/cluster after ownership is settled ---
// newRunningFRRCluster returns the namespace and pod that make IsFRRReady true.
func newRunningFRRCluster() []client.Object {
	return []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		},
	}
}

// Someone removes the FRR provider and disables route advertisements after we
// patched them. A later reconcile must put them back: otherwise FRR stops
// working while NetworkOperatorPatched still reports success.
func TestConfigReconcile_RepatchesNetworkAfterDrift(t *testing.T) {
	cases := []struct {
		name           string
		startOwnership networkingapi.NetworkPatchOwnership
		network        *unstructured.Unstructured
	}{
		{"owned", networkingapi.NetworkPatchOwnershipOwned, newEmptyNetwork()},
		{"external", networkingapi.NetworkPatchOwnershipExternal, newFRREnabledNetwork()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := newTestBGPCloudConfiguration()
			config.UID = testConfigUID
			s := configTestScheme()
			objs := append([]client.Object{config, tc.network}, newRunningFRRCluster()...)
			c := fake.NewClientBuilder().WithScheme(s).
				WithObjects(objs...).WithStatusSubresource(config).Build()
			r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}
			ctx := context.Background()
			req := reconcile.Request{NamespacedName: types.NamespacedName{Name: SingletonName}}
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatalf("first reconcile: %v", err)
			}
			settled := &networkingapi.BGPCloudConfiguration{}
			if err := c.Get(ctx, types.NamespacedName{Name: SingletonName}, settled); err != nil {
				t.Fatalf("get config: %v", err)
			}
			if settled.Status.FRRProviderOwnership != tc.startOwnership {
				t.Fatalf("FRRProviderOwnership=%q, want %q", settled.Status.FRRProviderOwnership, tc.startOwnership)
			}
			// Drift: another actor turns both fields off.
			drifted := newEmptyNetwork()
			drifted.SetResourceVersion(mustGetNetwork(t, c).GetResourceVersion())
			if err := c.Update(ctx, drifted); err != nil {
				t.Fatalf("simulating drift: %v", err)
			}
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatalf("reconcile after drift: %v", err)
			}
			repaired := mustGetNetwork(t, c)
			if !networkHasFRRProvider(t, repaired) {
				t.Error("FRR provider must be restored after drift")
			}
			if got := mustNetworkRouteAds(t, repaired); got != RouteAdvertisementsOn {
				t.Errorf("routeAdvertisements=%q, want %q after drift", got, RouteAdvertisementsOn)
			}
			after := &networkingapi.BGPCloudConfiguration{}
			if err := c.Get(ctx, types.NamespacedName{Name: SingletonName}, after); err != nil {
				t.Fatalf("get config: %v", err)
			}
			// Repairing drift must never change who may revert the field on delete.
			if after.Status.FRRProviderOwnership != tc.startOwnership {
				t.Errorf("FRRProviderOwnership=%q, want %q unchanged by drift repair",
					after.Status.FRRProviderOwnership, tc.startOwnership)
			}
		})
	}
}

// --- Upgrade: objects an older build left behind carry no owner reference ---
// A peer group that no longer exists leaves a legacy bgp-cc-N object behind.
// It must be pruned like any object of ours, or it keeps programming BGP
// neighbours we no longer want and later blocks our own deletion.
func TestConfigReconcile_PrunesLegacyFRRConfigurationWithoutOwnerReference(t *testing.T) {
	config := newTestBGPCloudConfiguration()
	config.UID = testConfigUID
	s := configTestScheme()
	staleLegacy := newFRRConfigObject("bgp-cc-9", map[string]interface{}{LabelManagedBy: LabelManagedByVal}, "true")
	objs := append([]client.Object{config, newEmptyNetwork(), staleLegacy}, newRunningFRRCluster()...)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(config).Build()
	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: SingletonName}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	stale := &unstructured.Unstructured{}
	stale.SetGroupVersionKind(FRRConfigurationGVK)
	err := c.Get(context.Background(), types.NamespacedName{Name: "bgp-cc-9", Namespace: FRRNamespace}, stale)
	if !apierrors.IsNotFound(err) {
		t.Errorf("stale legacy FRRConfiguration should have been pruned, get returned %v", err)
	}
}

// Deleting right after an upgrade, before anything adopted the legacy objects:
// they must be deleted as ours and must not count as another consumer, or the
// BGPCloudConfiguration stays Terminating for ever.
func TestConfigReconcile_DeleteRemovesLegacyFRRConfigurationsAndUnpatches(t *testing.T) {
	now := metav1.Now()
	config := newTestBGPCloudConfiguration()
	config.UID = testConfigUID
	config.Finalizers = []string{ConfigFinalizerName}
	config.DeletionTimestamp = &now
	config.Status.FRRProviderOwnership = networkingapi.NetworkPatchOwnershipOwned
	config.Status.RouteAdvertisementsOwnership = networkingapi.NetworkPatchOwnershipOwned
	legacy := newFRRConfigObject("bgp-cc-1", map[string]interface{}{LabelManagedBy: LabelManagedByVal}, "true")
	s := configTestScheme()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(config, newFRREnabledNetwork(), legacy).
		WithStatusSubresource(config).
		Build()
	r := &BGPCloudConfigurationReconciler{Client: c, Scheme: s}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: SingletonName}}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	remaining := &unstructured.Unstructured{}
	remaining.SetGroupVersionKind(FRRConfigurationGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: "bgp-cc-1", Namespace: FRRNamespace}, remaining); !apierrors.IsNotFound(err) {
		t.Errorf("legacy FRRConfiguration should have been deleted, get returned %v", err)
	}
	network := mustGetNetwork(t, c)
	if networkHasFRRProvider(t, network) {
		t.Error("Network should be unpatched: only our own legacy objects existed")
	}
	updated := &networkingapi.BGPCloudConfiguration{}
	err := c.Get(context.Background(), types.NamespacedName{Name: SingletonName}, updated)
	if err == nil && slices.Contains(updated.Finalizers, ConfigFinalizerName) {
		t.Error("finalizer must be removed once only our own objects remained")
	}
}

// newForwardingNode returns a node that only forwardingLabel selects. An
// empty providerID leaves the node without one.
func newForwardingNode(name, ip, az, providerID string) *corev1.Node {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{"topology.kubernetes.io/zone": az},
		},
		Spec: corev1.NodeSpec{ProviderID: providerID},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}},
		},
	}
	maps.Copy(node.Labels, forwardingLabel)
	return node
}

// newMockCloudReconciler returns a reconciler over a fake client holding
// config, the cluster Network, a running frr-k8s pod, and nodes. Its cloud
// platform is the returned mock.
func newMockCloudReconciler(config *networkingapi.BGPCloudConfiguration, nodes ...*corev1.Node) (*BGPCloudConfigurationReconciler, client.Client, *mockPlatform) {
	mock := &mockPlatform{}
	s := configTestScheme()
	frrNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: FRRNamespace}}
	frrPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "frr-k8s-pod", Namespace: FRRNamespace, Labels: map[string]string{"app": "frr-k8s"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	objs := []client.Object{config, newEmptyNetwork(), frrNS, frrPod}
	for _, node := range nodes {
		objs = append(objs, node)
	}
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(objs...).
		WithStatusSubresource(config).
		Build()
	r := &BGPCloudConfigurationReconciler{
		Client: c, Scheme: s,
		PlatformBuilder: func(_ context.Context, _ client.Client, _ *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
			return mock, nil
		},
	}
	return r, c, mock
}

// reconcileInventory runs one reconcile and returns the resulting
// CompleteNodeInventory condition.
func reconcileInventory(t *testing.T, r *BGPCloudConfigurationReconciler, c client.Client) *metav1.Condition {
	t.Helper()
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "cluster"}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile error: %v", err)
	}
	got := &networkingapi.BGPCloudConfiguration{}
	if err := c.Get(context.Background(), req.NamespacedName, got); err != nil {
		t.Fatalf("get config: %v", err)
	}
	return meta.FindStatusCondition(got.Status.Conditions, networkingapi.ConditionCompleteNodeInventory)
}

// TestConfigReconcile_PeersPendingAfterAnotherFailureRetriesPromptly checks
// that a wait is timed from its own start. CloudResourcesReconciled was
// already False for another reason four minutes ago; the first pass of the
// wait must still retry within ten seconds.
func TestConfigReconcile_PeersPendingAfterAnotherFailureRetriesPromptly(t *testing.T) {
	config := newTestBGPCloudConfigurationWithAWS()
	config.Status.Conditions = []metav1.Condition{{
		Type:               networkingapi.ConditionCloudResourcesReconciled,
		Status:             metav1.ConditionFalse,
		Reason:             ReasonCloudReconcileFailed,
		Message:            "failed four minutes ago",
		LastTransitionTime: metav1.NewTime(time.Now().Add(-4 * time.Minute)),
	}}
	node := newRouterNode("node-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001")
	_, _, reconcileOnce := newPeersPendingHarness(t, config, node)

	result, _ := reconcileOnce()

	if result.RequeueAfter != 10*time.Second {
		t.Errorf("requeue after %v, want 10s on the first pass of a wait", result.RequeueAfter)
	}
}

// TestConfigReconcile_SteadyPeersPendingWritesNoStatus checks that a wait
// which has not changed leaves status alone. The controller watches its own
// config, so a status write on every pass would start the next pass at once
// and the wait would be polled as fast as the API server answers.
func TestConfigReconcile_SteadyPeersPendingWritesNoStatus(t *testing.T) {
	config := newTestBGPCloudConfigurationWithAWS()
	node := newRouterNode("node-1", "10.0.1.10", "us-east-1a", "aws:///us-east-1a/i-001")
	_, _, reconcileOnce := newPeersPendingHarness(t, config, node)

	reconcileOnce()
	_, before := reconcileOnce()
	_, after := reconcileOnce()

	if after.ResourceVersion != before.ResourceVersion {
		t.Errorf("resourceVersion %s -> %s: an unchanged wait rewrote status", before.ResourceVersion, after.ResourceVersion)
	}
}
