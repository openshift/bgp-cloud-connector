/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	networkingapi "github.com/openshift/bgp-cloud-connector/api/v1beta1"
)

func TestObserveBGPSessionsFiltersByPeerGroupAndNode(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := networkingapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	scheme.AddKnownTypeWithName(BGPSessionStateGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(BGPSessionStateGVK.GroupVersion().WithKind("BGPSessionStateList"), &unstructured.UnstructuredList{})

	config := &networkingapi.BGPCloudConfiguration{
		Spec: networkingapi.BGPCloudConfigurationSpec{
			RouterNodeSelector: map[string]string{"bgp_router": "true"},
			BGP: networkingapi.BGPConfig{PeerGroups: []networkingapi.PeerGroup{{
				NodeSelector: map[string]string{"topology.kubernetes.io/zone": "a"},
				Neighbors:    []networkingapi.BGPNeighbor{{Address: "10.0.0.1"}},
			}}},
		},
	}
	nodes := []*corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"bgp_router": "true", "topology.kubernetes.io/zone": "a"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-b", Labels: map[string]string{"bgp_router": "true", "topology.kubernetes.io/zone": "b"}}},
	}
	sessions := []*unstructured.Unstructured{
		newTestBGPSession("session-a", "node-a", "10.0.0.1"),
		newTestBGPSession("session-b", "node-b", "10.0.0.1"),
		newTestBGPSession("session-peer", "node-a", "10.0.0.2"),
	}
	objects := make([]client.Object, 0, len(nodes)+len(sessions))
	for _, node := range nodes {
		objects = append(objects, node)
	}
	for _, session := range sessions {
		objects = append(objects, session)
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()

	got, observed, err := observeBGPSessions(context.Background(), fakeClient, config)
	if err != nil {
		t.Fatal(err)
	}
	if !observed || len(got) != 1 || got[0].Node != "node-a" || got[0].Peer != "10.0.0.1" {
		t.Fatalf("unexpected filtered sessions: observed=%t sessions=%+v", observed, got)
	}
}

func TestObserveBGPSessionsIgnoresNonDefaultVRF(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := networkingapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	scheme.AddKnownTypeWithName(BGPSessionStateGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(BGPSessionStateGVK.GroupVersion().WithKind("BGPSessionStateList"), &unstructured.UnstructuredList{})

	config := &networkingapi.BGPCloudConfiguration{
		Spec: networkingapi.BGPCloudConfigurationSpec{
			RouterNodeSelector: map[string]string{"bgp_router": "true"},
			BGP: networkingapi.BGPConfig{PeerGroups: []networkingapi.PeerGroup{{
				Neighbors: []networkingapi.BGPNeighbor{{Address: "10.0.0.1"}},
			}}},
		},
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"bgp_router": "true"}}}
	defaultVRF := newTestBGPSession("default", "node-a", "10.0.0.1")
	blueVRF := newTestBGPSessionWithVRF("blue", "node-a", "10.0.0.1", "blue")
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node, defaultVRF, blueVRF).Build()

	got, observed, err := observeBGPSessions(context.Background(), fakeClient, config)
	if err != nil {
		t.Fatal(err)
	}
	if !observed || len(got) != 1 || got[0].VRF != "" {
		t.Fatalf("unexpected VRF filtering: observed=%t sessions=%+v", observed, got)
	}
}

func TestExpectedBGPSessionCountDeduplicatesOverlappingGroups(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := networkingapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	config := &networkingapi.BGPCloudConfiguration{Spec: networkingapi.BGPCloudConfigurationSpec{
		RouterNodeSelector: map[string]string{"bgp_router": "true"},
		BGP: networkingapi.BGPConfig{PeerGroups: []networkingapi.PeerGroup{
			{NodeSelector: map[string]string{"zone": "a"}, Neighbors: []networkingapi.BGPNeighbor{{Address: "10.0.0.1"}}},
			{NodeSelector: map[string]string{"rack": "one"}, Neighbors: []networkingapi.BGPNeighbor{{Address: "10.0.0.1"}}},
		}},
	}}
	nodes := []client.Object{
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"bgp_router": "true", "zone": "a", "rack": "one"}}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-b", Labels: map[string]string{"bgp_router": "true", "zone": "a"}}},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nodes...).Build()

	got, err := expectedBGPSessionCount(context.Background(), fakeClient, config)
	if err != nil {
		t.Fatal(err)
	}
	if got != 2 {
		t.Fatalf("expected one session per node and peer, got %d", got)
	}
}

// frr-k8s on a router writes that router's BGPSessionState, and nothing
// else updates it. Once the router stops (Ready=Unknown), and while it
// boots again (Ready=False, frr-k8s not yet running), the objects there
// are the ones written before it stopped and still say Established.
func TestBGPSessionHealthDiscountsRoutersNotReady(t *testing.T) {
	tests := []struct {
		name        string
		readyA      corev1.ConditionStatus
		readyB      corev1.ConditionStatus
		statusA     string
		wantStatus  metav1.ConditionStatus
		wantReason  string
		wantMessage string
	}{
		{
			name:        "all routers Ready",
			readyA:      corev1.ConditionTrue,
			readyB:      corev1.ConditionTrue,
			statusA:     "Established",
			wantStatus:  metav1.ConditionTrue,
			wantReason:  "Established",
			wantMessage: "2/2 expected BGP session(s) are Established",
		},
		{
			name:        "router Ready=Unknown",
			readyA:      corev1.ConditionTrue,
			readyB:      corev1.ConditionUnknown,
			statusA:     "Established",
			wantStatus:  metav1.ConditionFalse,
			wantReason:  "SessionNotEstablished",
			wantMessage: "1/2 expected BGP session(s) are Established (0 reported in a non-Established state, 1 on router node(s) not Ready: node-b)",
		},
		{
			name:        "router without a Ready condition",
			readyA:      corev1.ConditionTrue,
			readyB:      "",
			statusA:     "Established",
			wantStatus:  metav1.ConditionFalse,
			wantReason:  "SessionNotEstablished",
			wantMessage: "1/2 expected BGP session(s) are Established (0 reported in a non-Established state, 1 on router node(s) not Ready: node-b)",
		},
		{
			name:        "router Ready=False while it boots",
			readyA:      corev1.ConditionTrue,
			readyB:      corev1.ConditionFalse,
			statusA:     "Established",
			wantStatus:  metav1.ConditionFalse,
			wantReason:  "SessionNotEstablished",
			wantMessage: "1/2 expected BGP session(s) are Established (0 reported in a non-Established state, 1 on router node(s) not Ready: node-b)",
		},
		{
			name:        "session down on a Ready router and a router Ready=Unknown",
			readyA:      corev1.ConditionTrue,
			readyB:      corev1.ConditionUnknown,
			statusA:     "Active",
			wantStatus:  metav1.ConditionFalse,
			wantReason:  "SessionNotEstablished",
			wantMessage: "0/2 expected BGP session(s) are Established (1 reported in a non-Established state, 1 on router node(s) not Ready: node-b)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := clientgoscheme.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}

			if err := networkingapi.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}

			scheme.AddKnownTypeWithName(BGPSessionStateGVK, &unstructured.Unstructured{})
			scheme.AddKnownTypeWithName(BGPSessionStateGVK.GroupVersion().WithKind("BGPSessionStateList"), &unstructured.UnstructuredList{})

			config := &networkingapi.BGPCloudConfiguration{
				Spec: networkingapi.BGPCloudConfigurationSpec{
					RouterNodeSelector: map[string]string{"bgp_router": "true"},
					BGP: networkingapi.BGPConfig{PeerGroups: []networkingapi.PeerGroup{{
						Neighbors: []networkingapi.BGPNeighbor{{Address: "10.0.0.1"}},
					}}},
				},
			}

			sessionA := newTestBGPSession("session-a", "node-a", "10.0.0.1")
			if err := unstructured.SetNestedField(sessionA.Object, tt.statusA, "status", "bgpStatus"); err != nil {
				t.Fatal(err)
			}

			objects := []client.Object{
				newTestRouterNode("node-a", tt.readyA),
				newTestRouterNode("node-b", tt.readyB),
				sessionA,
				newTestBGPSession("session-b", "node-b", "10.0.0.1"),
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			r := &BGPCloudConfigurationReconciler{Client: fakeClient}

			observed, err := r.observeBGPSessionHealth(context.Background(), config)
			if err != nil {
				t.Fatal(err)
			}

			if !observed {
				t.Fatal("expected the sessions to be observed")
			}

			condition := meta.FindStatusCondition(config.Status.Conditions, networkingapi.ConditionBGPSessionsEstablished)
			if condition == nil {
				t.Fatal("BGPSessionsEstablished condition not set")
			}

			if condition.Status != tt.wantStatus || condition.Reason != tt.wantReason || condition.Message != tt.wantMessage {
				t.Fatalf("got %s/%s %q, want %s/%s %q", condition.Status, condition.Reason, condition.Message, tt.wantStatus, tt.wantReason, tt.wantMessage)
			}
		})
	}
}

// A message naming every router that is not Ready grows with the
// cluster, and the API rejects a status whose condition message exceeds
// 32768 bytes, which would leave the previous condition in place.
func TestBGPSessionHealthMessageFitsTheAPILimit(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	if err := networkingapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	scheme.AddKnownTypeWithName(BGPSessionStateGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(BGPSessionStateGVK.GroupVersion().WithKind("BGPSessionStateList"), &unstructured.UnstructuredList{})

	config := &networkingapi.BGPCloudConfiguration{
		Spec: networkingapi.BGPCloudConfigurationSpec{
			RouterNodeSelector: map[string]string{"bgp_router": "true"},
			BGP: networkingapi.BGPConfig{PeerGroups: []networkingapi.PeerGroup{{
				Neighbors: []networkingapi.BGPNeighbor{{Address: "10.0.0.1"}},
			}}},
		},
	}

	const routers = 1000
	objects := make([]client.Object, 0, 2*routers)
	for i := 0; i < routers; i++ {
		name := fmt.Sprintf("ip-10-0-%03d-%03d.us-east-2.compute.internal", i/256, i%256)
		objects = append(objects,
			newTestRouterNode(name, corev1.ConditionUnknown),
			newTestBGPSession(fmt.Sprintf("session-%d", i), name, "10.0.0.1"))
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	r := &BGPCloudConfigurationReconciler{Client: fakeClient}

	if _, err := r.observeBGPSessionHealth(context.Background(), config); err != nil {
		t.Fatal(err)
	}

	condition := meta.FindStatusCondition(config.Status.Conditions, networkingapi.ConditionBGPSessionsEstablished)
	if condition == nil {
		t.Fatal("BGPSessionsEstablished condition not set")
	}

	if condition.Status != metav1.ConditionFalse {
		t.Fatalf("expected False, got %s", condition.Status)
	}

	if len(condition.Message) > 32768 {
		t.Fatalf("condition message is %d bytes, over the API's 32768", len(condition.Message))
	}

	if !strings.HasPrefix(condition.Message, fmt.Sprintf("0/%d expected BGP session(s) are Established", routers)) {
		t.Fatalf("message lost its summary: %.80q", condition.Message)
	}
}

// newTestRouterNode returns a router node whose Ready condition has the
// given status, or no Ready condition when ready is empty.
func newTestRouterNode(name string, ready corev1.ConditionStatus) *corev1.Node {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"bgp_router": "true"}},
	}
	if ready != "" {
		node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}
	}

	return node
}

func newTestBGPSession(name, node, peer string) *unstructured.Unstructured {
	return newTestBGPSessionWithVRF(name, node, peer, "")
}

func newTestBGPSessionWithVRF(name, node, peer, vrf string) *unstructured.Unstructured {
	status := map[string]interface{}{"node": node, "peer": peer, "bgpStatus": "Established"}
	if vrf != "" {
		status["vrf"] = vrf
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": BGPSessionStateGVK.GroupVersion().String(),
		"kind":       BGPSessionStateGVK.Kind,
		"metadata":   map[string]interface{}{"name": name, "namespace": FRRNamespace},
		"status":     status,
	}}
}
