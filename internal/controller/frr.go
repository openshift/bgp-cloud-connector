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
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	networkingapi "github.com/openshift/bgp-cloud-connector/api/v1beta1"
	"github.com/openshift/bgp-cloud-connector/internal/platform"
)

// IsFRRReady reports whether frr-k8s is deployed: its namespace exists and at
// least one frr-k8s pod is Running. It does not wait for every pod. frr-k8s is
// a DaemonSet on every node, so a single node that cannot start its pod would
// otherwise stop all reconciliation for the cluster, including the peers of
// router nodes that are healthy. A pod being deleted keeps phase Running
// until it is gone, so it does not count.
func IsFRRReady(ctx context.Context, c client.Client) (bool, error) {
	ns := &corev1.Namespace{}
	if err := c.Get(ctx, types.NamespacedName{Name: FRRNamespace}, ns); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	pods := &corev1.PodList{}
	if err := c.List(ctx, pods,
		client.InNamespace(FRRNamespace),
		client.MatchingLabelsSelector{Selector: labels.SelectorFromSet(labels.Set{"app": "frr-k8s"})},
	); err != nil {
		return false, err
	}

	for i := range pods.Items {
		if pods.Items[i].Status.Phase == corev1.PodRunning && pods.Items[i].DeletionTimestamp == nil {
			return true, nil
		}
	}
	return false, nil
}

func EnsureFRRConfigurations(ctx context.Context, c client.Client, config *networkingapi.BGPCloudConfiguration) error {
	_, err := EnsureFRRConfigurationsFromGroups(ctx, c, config, peerGroupsFromSpec(config))
	return err
}

// peerGroupsFromSpec turns declared peer groups into the same shape a cloud
// discovers, so both paths render through one code path and cannot drift.
//
// The key is the group's position, which is what names the object it becomes.
func peerGroupsFromSpec(config *networkingapi.BGPCloudConfiguration) []platform.PeerGroup {
	groups := make([]platform.PeerGroup, 0, len(config.Spec.BGP.PeerGroups))
	for i, g := range config.Spec.BGP.PeerGroups {
		group := platform.PeerGroup{
			Key:          fmt.Sprintf("%d", i+1),
			NodeSelector: g.NodeSelector,
		}
		for _, n := range g.Neighbors {
			group.Neighbors = append(group.Neighbors, platform.DiscoveredNeighbor{
				Address:      n.Address,
				ASN:          n.RemoteASN,
				EBGPMultiHop: n.EBGPMultiHop,
			})
		}
		groups = append(groups, group)
	}
	return groups
}

// EnsureFRRConfigurationsFromGroups writes one FRRConfiguration per peer group
// and prunes any managed configuration the groups no longer account for.
//
// The generated object name comes from the group's position, so callers must
// pass groups in a stable order.
func EnsureFRRConfigurationsFromGroups(
	ctx context.Context,
	c client.Client,
	config *networkingapi.BGPCloudConfiguration,
	groups []platform.PeerGroup,
) (int, error) {
	expected := make(map[string]bool, len(groups))
	for i, group := range groups {
		name := fmt.Sprintf("%s%d", FRRConfigNamePrefix, i+1)
		expected[name] = true
		if err := ensureSingleFRRConfiguration(ctx, c, config, group, name); err != nil {
			return 0, fmt.Errorf("peer group %s: %w", group.Key, err)
		}
	}

	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(FRRConfigurationGVK)
	if err := c.List(ctx, list,
		client.InNamespace(FRRNamespace),
		client.MatchingLabels{LabelManagedBy: LabelManagedByVal},
	); err != nil {
		return 0, fmt.Errorf("listing managed FRRConfigurations in %s: %w", FRRNamespace, err)
	}
	for i := range list.Items {
		if !ownedFRRConfiguration(&list.Items[i], config) {
			continue
		}
		if !expected[list.Items[i].GetName()] {
			if err := c.Delete(ctx, &list.Items[i]); err != nil && !apierrors.IsNotFound(err) {
				return 0, fmt.Errorf("pruning stale %s: %w", list.Items[i].GetName(), err)
			}
		}
	}
	return len(groups), nil
}

func ensureSingleFRRConfiguration(
	ctx context.Context,
	c client.Client,
	config *networkingapi.BGPCloudConfiguration,
	group platform.PeerGroup,
	name string,
) error {
	nodeSelector := mergeLabels(config.Spec.RouterNodeSelector, group.NodeSelector)

	neighbors := make([]interface{}, 0, len(group.Neighbors))
	for _, n := range group.Neighbors {
		neighbor := map[string]interface{}{
			"address":   n.Address,
			"asn":       n.ASN,
			"disableMP": true,
			"toReceive": map[string]interface{}{
				"allowed": map[string]interface{}{
					"mode": "all",
				},
			},
		}
		// Omitted rather than written false: a neighbour on the node's link
		// carries no such field.
		if n.EBGPMultiHop {
			neighbor["ebgpMultiHop"] = true
		}
		if config.Spec.BGP.LivenessDetection == networkingapi.LivenessDetectionBFD {
			neighbor["bfdProfile"] = "default"
		}
		neighbors = append(neighbors, neighbor)
	}

	router := map[string]interface{}{
		"asn":       config.Spec.BGP.LocalASN,
		"neighbors": neighbors,
	}

	bgpSpec := map[string]interface{}{
		"routers": []interface{}{router},
	}

	if config.Spec.BGP.LivenessDetection == networkingapi.LivenessDetectionBFD {
		bgpSpec["bfdProfiles"] = []interface{}{
			map[string]interface{}{
				"name":             "default",
				"receiveInterval":  int64(300),
				"transmitInterval": int64(300),
				"detectMultiplier": int64(3),
			},
		}
	}

	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "frrk8s.metallb.io/v1beta1",
			"kind":       "FRRConfiguration",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": FRRNamespace,
				"labels": map[string]interface{}{
					LabelManagedBy: LabelManagedByVal,
				},
			},
			"spec": map[string]interface{}{
				"nodeSelector": map[string]interface{}{
					"matchLabels": toInterfaceMap(nodeSelector),
				},
				"bgp": bgpSpec,
			},
		},
	}

	// Directives frr-k8s has no field for, merged at a lower precedence than
	// the generated configuration above.
	if group.RawFRRConfig != "" {
		if err := unstructured.SetNestedMap(obj.Object, map[string]interface{}{
			"priority":  int64(RawFRRConfigPriority),
			"rawConfig": group.RawFRRConfig,
		}, "spec", "raw"); err != nil {
			return fmt.Errorf("setting spec.raw: %w", err)
		}
	}

	setFRRConfigurationOwnerReference(obj, config)
	return createOrUpdate(ctx, c, obj, legacyManagedFRRConfiguration)
}

func DeleteFRRConfigurations(ctx context.Context, c client.Client, config *networkingapi.BGPCloudConfiguration) error {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(FRRConfigurationGVK)
	if err := c.List(ctx, list, client.InNamespace(FRRNamespace)); err != nil {
		return fmt.Errorf("listing FRRConfigurations in %s: %w", FRRNamespace, err)
	}
	for i := range list.Items {
		if !ownedFRRConfiguration(&list.Items[i], config) {
			continue
		}
		if err := c.Delete(ctx, &list.Items[i]); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting FRRConfiguration %s/%s: %w",
				list.Items[i].GetNamespace(), list.Items[i].GetName(), err)
		}
	}
	return nil
}

// foreignFRRConfigurations returns "namespace/name", sorted, for every
// FRRConfiguration in the cluster this BGPCloudConfiguration does not own. Ours
// are excluded, including ones still terminating after DeleteFRRConfigurations
// and legacy ones an older build labelled but never owner-referenced, so our own
// leftovers are not counted as another consumer of the Network/cluster patch.
//
// The list is served from the manager cache and can lag a very recent write.
func foreignFRRConfigurations(ctx context.Context, c client.Client, config *networkingapi.BGPCloudConfiguration) ([]string, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(FRRConfigurationGVK)
	if err := c.List(ctx, list); err != nil {
		return nil, fmt.Errorf("listing FRRConfigurations: %w", err)
	}
	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		if ownedFRRConfiguration(&list.Items[i], config) {
			continue
		}
		names = append(names, list.Items[i].GetNamespace()+"/"+list.Items[i].GetName())
	}
	sort.Strings(names)
	return names, nil
}

func setFRRConfigurationOwnerReference(obj *unstructured.Unstructured, config *networkingapi.BGPCloudConfiguration) {
	if config.UID == "" {
		return
	}
	ref := configOwnerReference(config)
	refs := obj.GetOwnerReferences()
	for i := range refs {
		if refs[i].Kind == "BGPCloudConfiguration" && refs[i].Name == config.Name {
			refs[i] = ref
			obj.SetOwnerReferences(refs)
			return
		}
	}
	obj.SetOwnerReferences(append(refs, ref))
}

// ownedFRRConfiguration reports whether obj belongs to this BGPCloudConfiguration.
// Adoption, pruning, deletion and the foreign-consumer check all go through this
// one predicate so they cannot disagree about what is ours.
func ownedFRRConfiguration(obj *unstructured.Unstructured, config *networkingapi.BGPCloudConfiguration) bool {
	return isFRRConfigurationOwnedBy(obj, config) || legacyManagedFRRConfiguration(obj)
}

func isFRRConfigurationOwnedBy(obj *unstructured.Unstructured, config *networkingapi.BGPCloudConfiguration) bool {
	if config.UID == "" {
		return false
	}
	for _, ref := range obj.GetOwnerReferences() {
		if ref.APIVersion == networkingapi.GroupVersion.String() &&
			ref.Kind == "BGPCloudConfiguration" &&
			ref.Name == config.Name &&
			ref.UID == config.UID {
			return true
		}
	}
	return false
}

// legacyManagedFRRConfiguration reports whether obj looks like one this operator
// wrote before it set owner references: our namespace, our generated name prefix,
// our managed-by label, and no owner reference at all.
//
// This is a heuristic, not proof of ownership. Anything satisfying all four is
// treated as ours and may be adopted or deleted, so an object someone else placed
// in our namespace under our name prefix with our managed-by label and no owner
// would be claimed. Objects owned by anyone else are excluded by the last term.
func legacyManagedFRRConfiguration(obj *unstructured.Unstructured) bool {
	return obj.GetNamespace() == FRRNamespace &&
		strings.HasPrefix(obj.GetName(), FRRConfigNamePrefix) &&
		obj.GetLabels()[LabelManagedBy] == LabelManagedByVal &&
		len(obj.GetOwnerReferences()) == 0
}

func mergeLabels(base, overlay map[string]string) map[string]string {
	merged := make(map[string]string, len(base)+len(overlay))
	for k, v := range base {
		merged[k] = v
	}
	for k, v := range overlay {
		merged[k] = v
	}
	return merged
}

func toInterfaceMap(m map[string]string) map[string]interface{} {
	result := make(map[string]interface{}, len(m))
	for k, v := range m {
		result[k] = v
	}
	return result
}

// createOrUpdate creates obj, or updates the object of the same name when what we
// manage differs. adoptable is an optional escape hatch: it is consulted for an
// existing object that does not yet carry obj's owner reference, and lets a
// caller take over objects an older build wrote without one. Pass nil to refuse
// every such object.
func createOrUpdate(ctx context.Context, c client.Client, obj *unstructured.Unstructured, adoptable func(*unstructured.Unstructured) bool) error {
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(obj.GroupVersionKind())
	key := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}

	if err := c.Get(ctx, key, existing); err != nil {
		if apierrors.IsNotFound(err) {
			if err := c.Create(ctx, obj); err != nil {
				return fmt.Errorf("creating %s %s/%s: %w",
					obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
			}
			return nil
		}
		return fmt.Errorf("getting existing %s %s/%s: %w",
			obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
	}

	if !canAdopt(existing, obj, adoptable) {
		return adoptionRefusedError(obj)
	}

	// The objects written here are watched by the controller that writes them, so
	// skip the write when nothing we manage differs and avoid re-triggering reconcile.
	if specEqual(existing, obj) && labelsSatisfied(existing.GetLabels(), obj.GetLabels()) && ownerRefsSatisfied(existing, obj) {
		return nil
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := c.Get(ctx, key, existing); err != nil {
			return fmt.Errorf("refreshing existing %s %s/%s: %w",
				obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
		}
		if !canAdopt(existing, obj, adoptable) {
			return adoptionRefusedError(obj)
		}
		obj.SetResourceVersion(existing.GetResourceVersion())
		obj.SetLabels(mergeLabels(existing.GetLabels(), obj.GetLabels()))
		obj.SetAnnotations(mergeLabels(existing.GetAnnotations(), obj.GetAnnotations()))
		if err := c.Update(ctx, obj); err != nil {
			return fmt.Errorf("updating %s %s/%s: %w",
				obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
		}
		return nil
	})
}

// specEqual reports whether every field we set in desired already has that
// value in existing. Fields we never set are ignored: the API server adds
// its own (e.g. FRRConfiguration defaults neighbors[].dualStackAddressFamily),
// and comparing those exactly would never match, rewriting the object forever.
func specEqual(existing, desired *unstructured.Unstructured) bool {
	if existing.GroupVersionKind() == RouteAdvertisementsGVK && desired.GroupVersionKind() == RouteAdvertisementsGVK {
		existingNodeSelector, existingFound, existingErr := unstructured.NestedFieldNoCopy(existing.Object, "spec", "nodeSelector")
		desiredNodeSelector, desiredFound, desiredErr := unstructured.NestedFieldNoCopy(desired.Object, "spec", "nodeSelector")
		if existingErr != nil || desiredErr != nil || existingFound != desiredFound ||
			!apiequality.Semantic.DeepEqual(existingNodeSelector, desiredNodeSelector) {
			return false
		}
	}
	return specSatisfied(existing.Object["spec"], desired.Object["spec"])
}

func specSatisfied(existing, desired interface{}) bool {
	switch want := desired.(type) {
	case map[string]interface{}:
		have, ok := existing.(map[string]interface{})
		if !ok {
			return false
		}
		for k, v := range want {
			if !specSatisfied(have[k], v) {
				return false
			}
		}
		return true
	case []interface{}:
		have, ok := existing.([]interface{})
		if !ok || len(have) != len(want) {
			return false
		}
		for i := range want {
			if !specSatisfied(have[i], want[i]) {
				return false
			}
		}
		return true
	default:
		return apiequality.Semantic.DeepEqual(existing, desired)
	}
}

// labelsSatisfied checks only that desired labels are present; extra labels already on existing (e.g. from another controller) are left alone.
func labelsSatisfied(existing, desired map[string]string) bool {
	for k, v := range desired {
		if existing[k] != v {
			return false
		}
	}
	return true
}

// canAdopt reports whether existing may be written as desired. An object that
// already carries the desired owner reference is ours; one that does not is only
// taken over when the caller's adoptable predicate says so.
func canAdopt(existing, desired *unstructured.Unstructured, adoptable func(*unstructured.Unstructured) bool) bool {
	if len(desired.GetOwnerReferences()) == 0 || ownerRefsSatisfied(existing, desired) {
		return true
	}
	return adoptable != nil && adoptable(existing)
}

// adoptionRefusedError names the owner we expected, and the two ways an object can
// lack it: a genuine name collision, or a leftover from a previous instance of the
// owner that garbage collection has not removed yet.
func adoptionRefusedError(desired *unstructured.Unstructured) error {
	owner := "this controller"
	if refs := desired.GetOwnerReferences(); len(refs) > 0 {
		owner = refs[0].Kind + "/" + refs[0].Name
	}
	return fmt.Errorf("refusing to adopt existing %s %s/%s: it carries no owner reference to %s "+
		"(name collision, or a leftover of a previous %s awaiting garbage collection)",
		desired.GetKind(), desired.GetNamespace(), desired.GetName(), owner, owner)
}

func ownerRefsSatisfied(existing, desired *unstructured.Unstructured) bool {
	want := desired.GetOwnerReferences()
	if len(want) == 0 {
		return true
	}
	have := existing.GetOwnerReferences()
	for _, ref := range want {
		found := false
		for _, h := range have {
			if h.APIVersion == ref.APIVersion && h.Kind == ref.Kind && h.Name == ref.Name && h.UID == ref.UID {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
