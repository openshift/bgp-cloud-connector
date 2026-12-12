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
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	networkingapi "github.com/openshift/bgp-cloud-connector/api/v1beta1"
)

// observeBGPSessionHealth updates config.Status in memory. Callers that are
// already persisting a larger reconciliation should leave persistence to that
// path rather than patching status here.
func (r *BGPCloudConfigurationReconciler) observeBGPSessionHealth(ctx context.Context, config *networkingapi.BGPCloudConfiguration) (observed bool, err error) {
	expected, expectedErr := expectedBGPSessionCount(ctx, r.Client, config)
	if expectedErr != nil {
		meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
			Type:               networkingapi.ConditionBGPSessionsEstablished,
			Status:             metav1.ConditionUnknown,
			Reason:             "ExpectedSessionCountUnavailable",
			Message:            fmt.Sprintf("Unable to determine expected BGP session count: %v", expectedErr),
			ObservedGeneration: config.Generation,
		})
		return false, expectedErr
	}

	sessions, observed, sessionErr := observeBGPSessions(ctx, r.Client, config)
	if sessionErr != nil {
		meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
			Type:               networkingapi.ConditionBGPSessionsEstablished,
			Status:             metav1.ConditionUnknown,
			Reason:             "ObservationFailed",
			Message:            fmt.Sprintf("Unable to read frr-k8s BGPSessionState: %v", sessionErr),
			ObservedGeneration: config.Generation,
		})
		return observed, sessionErr
	}
	setBGPSessionCondition(config, sessions, observed, expected)
	return observed, nil
}

// observeBGPSessions reads the frr-k8s-owned session objects without making
// the connector depend on frr-k8s Go types. This keeps the connector's API
// compatible with the frr-k8s CRD while still computing the aggregate health
// condition from the useful fields.
type observedBGPSession struct {
	Node      string
	Peer      string
	VRF       string
	BGPStatus string
	BFDStatus string

	// NodeReady is false unless the session's node reports Ready=True.
	// A stopped node (Unknown) or one still booting (False) is not
	// running frr-k8s, the only writer of the session, so BGPStatus is
	// whatever it wrote before the node stopped.
	NodeReady bool
}

func observeBGPSessions(ctx context.Context, c client.Client, config *networkingapi.BGPCloudConfiguration) ([]observedBGPSession, bool, error) {
	sessions := &unstructured.UnstructuredList{}
	sessions.SetGroupVersionKind(BGPSessionStateGVK)
	if err := c.List(ctx, sessions, client.InNamespace(FRRNamespace)); err != nil {
		// Unit tests and installations that have not enabled frr-k8s yet do not
		// have this CRD. That is an Unknown health signal, not a connector fault.
		if apierrors.IsNotFound(err) || runtime.IsNotRegisteredError(err) || meta.IsNoMatchError(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	nodes := &corev1.NodeList{}
	if err := c.List(ctx, nodes, client.MatchingLabelsSelector{
		Selector: labels.SelectorFromSet(config.Spec.RouterNodeSelector),
	}); err != nil {
		return nil, false, err
	}
	nodeLabels := make(map[string]labels.Set, len(nodes.Items))
	nodeReady := make(map[string]bool, len(nodes.Items))
	for i := range nodes.Items {
		nodeLabels[nodes.Items[i].Name] = labels.Set(nodes.Items[i].Labels)
		nodeReady[nodes.Items[i].Name] = isNodeReady(&nodes.Items[i])
	}
	groups := sessionPeerGroups(config)
	out := make([]observedBGPSession, 0, len(sessions.Items))
	for i := range sessions.Items {
		obj := &sessions.Items[i]
		peer, _, err := unstructured.NestedString(obj.Object, "status", "peer")
		if err != nil {
			return nil, false, fmt.Errorf("BGPSessionState %q has invalid status.peer: %w", obj.GetName(), err)
		}
		node, _, err := unstructured.NestedString(obj.Object, "status", "node")
		if err != nil {
			return nil, false, fmt.Errorf("BGPSessionState %q has invalid status.node: %w", obj.GetName(), err)
		}
		bgpStatus, _, err := unstructured.NestedString(obj.Object, "status", "bgpStatus")
		if err != nil {
			return nil, false, fmt.Errorf("BGPSessionState %q has invalid status.bgpStatus: %w", obj.GetName(), err)
		}
		bfdStatus, _, err := unstructured.NestedString(obj.Object, "status", "bfdStatus")
		if err != nil {
			return nil, false, fmt.Errorf("BGPSessionState %q has invalid status.bfdStatus: %w", obj.GetName(), err)
		}
		vrf, _, err := unstructured.NestedString(obj.Object, "status", "vrf")
		if err != nil {
			return nil, false, fmt.Errorf("BGPSessionState %q has invalid status.vrf: %w", obj.GetName(), err)
		}
		if vrf != "" {
			continue
		}
		labelsForNode, found := nodeLabels[node]
		if !found || !sessionMatchesPeerGroup(peer, labelsForNode, config.Spec.RouterNodeSelector, groups) {
			continue
		}
		out = append(out, observedBGPSession{
			Node: node, Peer: peer, VRF: vrf, BGPStatus: bgpStatus, BFDStatus: bfdStatus,
			NodeReady: nodeReady[node],
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Node != out[j].Node {
			return out[i].Node < out[j].Node
		}
		return out[i].Peer < out[j].Peer
	})
	return out, true, nil
}

// isNodeReady reports whether node's Ready condition is True. A node that
// has not reported the condition counts as not Ready.
func isNodeReady(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}

	return false
}

func expectedBGPSessionCount(ctx context.Context, c client.Client, config *networkingapi.BGPCloudConfiguration) (int, error) {
	nodes := &corev1.NodeList{}
	if err := c.List(ctx, nodes, client.MatchingLabelsSelector{
		Selector: labels.SelectorFromSet(config.Spec.RouterNodeSelector),
	}); err != nil {
		return 0, err
	}

	counted := make(map[string]struct{})
	groups := sessionPeerGroups(config)
	for i := range nodes.Items {
		nodeLabels := nodes.Items[i].Labels
		for _, group := range groups {
			if !sessionNodeMatchesGroup(labels.Set(nodeLabels), config.Spec.RouterNodeSelector, group.NodeSelector) {
				continue
			}
			for _, neighbor := range group.Neighbors {
				counted[nodes.Items[i].Name+"\x00"+neighbor.Address] = struct{}{}
			}
		}
	}
	return len(counted), nil
}

func sessionPeerGroups(config *networkingapi.BGPCloudConfiguration) []networkingapi.PeerGroupStatus {
	if len(config.Status.PeerGroups) > 0 {
		return config.Status.PeerGroups
	}
	groups := make([]networkingapi.PeerGroupStatus, 0, len(config.Spec.BGP.PeerGroups))
	for i, group := range config.Spec.BGP.PeerGroups {
		groups = append(groups, networkingapi.PeerGroupStatus{
			Key: fmt.Sprintf("%d", i+1), NodeSelector: group.NodeSelector,
			Neighbors: group.Neighbors,
		})
	}
	return groups
}

func sessionNodeMatchesGroup(nodeLabels labels.Set, routerNodeSelector, groupNodeSelector map[string]string) bool {
	return labels.SelectorFromSet(routerNodeSelector).Matches(nodeLabels) &&
		labels.SelectorFromSet(groupNodeSelector).Matches(nodeLabels)
}

func sessionMatchesPeerGroup(peer string, nodeLabels labels.Set, routerNodeSelector map[string]string, groups []networkingapi.PeerGroupStatus) bool {
	for _, group := range groups {
		if !sessionNodeMatchesGroup(nodeLabels, routerNodeSelector, group.NodeSelector) {
			continue
		}
		for _, neighbor := range group.Neighbors {
			if neighbor.Address == peer {
				return true
			}
		}
	}
	return false
}

func desiredPeers(config *networkingapi.BGPCloudConfiguration) map[string]struct{} {
	peers := make(map[string]struct{})
	if len(config.Status.PeerGroups) > 0 {
		for _, group := range config.Status.PeerGroups {
			for _, peer := range group.Neighbors {
				peers[peer.Address] = struct{}{}
			}
		}
		return peers
	}
	for _, group := range config.Spec.BGP.PeerGroups {
		for _, peer := range group.Neighbors {
			peers[peer.Address] = struct{}{}
		}
	}
	return peers
}

func setBGPSessionCondition(config *networkingapi.BGPCloudConfiguration, sessions []observedBGPSession, observed bool, expected int) {
	if !observed {
		meta.RemoveStatusCondition(&config.Status.Conditions, networkingapi.ConditionBGPSessionsEstablished)
		return
	}

	condition := metav1.Condition{
		Type:               networkingapi.ConditionBGPSessionsEstablished,
		Status:             metav1.ConditionUnknown,
		Reason:             "WaitingForSessionState",
		Message:            "Waiting for frr-k8s to report BGP session state",
		ObservedGeneration: config.Generation,
	}
	if len(sessions) == 0 {
		condition.Reason = "NoSessionsReported"
		condition.Message = fmt.Sprintf("No BGP sessions reported for %d configured peer(s)", len(desiredPeers(config)))
	} else {
		notEstablished := 0
		notReady := make(map[string]int)
		for _, session := range sessions {
			if !session.NodeReady {
				notReady[session.Node]++
				continue
			}

			if session.BGPStatus != "Established" {
				notEstablished++
			}
		}

		stale := 0
		for _, n := range notReady {
			stale += n
		}

		if notEstablished == 0 && stale == 0 && len(sessions) >= expected {
			condition.Status = metav1.ConditionTrue
			condition.Reason = "Established"
			condition.Message = fmt.Sprintf("%d/%d expected BGP session(s) are Established", len(sessions), expected)
		} else {
			condition.Status = metav1.ConditionFalse
			condition.Reason = "SessionNotEstablished"
			condition.Message = fmt.Sprintf("%d/%d expected BGP session(s) are Established (%d reported in a non-Established state", len(sessions)-notEstablished-stale, expected, notEstablished)
			if stale > 0 {
				names := make([]string, 0, len(notReady))
				for name := range notReady {
					names = append(names, name)
				}

				sort.Strings(names)
				condition.Message += fmt.Sprintf(", %d on router node(s) not Ready: %s", stale, strings.Join(names, ", "))
			}

			condition.Message += ")"
		}
	}

	condition.Message = truncateConditionMessage(condition.Message)
	meta.SetStatusCondition(&config.Status.Conditions, condition)
}
