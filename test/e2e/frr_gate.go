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
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	frrK8sDaemonSet = "frr-k8s"
	stuckFRRPodName = "e2e-stuck-frr-k8s"
)

// stuckFRRPodLabels are the labels the stuck pod carries: one the frr-k8s
// DaemonSet puts on every pod it runs, without the rest of its selector,
// so the DaemonSet does not adopt the pod.
var stuckFRRPodLabels = map[string]string{"app": "frr-k8s"}

// CreateStuckFRRPod creates a pod in the frr-k8s namespace that looks like
// one of the frr-k8s DaemonSet's pods and selects a node label no node
// has, so it stays Pending for as long as it exists: an frr-k8s pod on a
// node that cannot start it. It first checks, against the DaemonSet in the
// cluster, that the pod's labels are ones the DaemonSet gives its pods and
// that the DaemonSet's selector does not match the pod. The image is never
// pulled. Remove it with DeleteStuckFRRPod.
func CreateStuckFRRPod(ctx context.Context, c client.Client) error {
	ds := &appsv1.DaemonSet{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: frrK8sNamespace, Name: frrK8sDaemonSet}, ds); err != nil {
		return fmt.Errorf("reading the frr-k8s DaemonSet: %w", err)
	}

	for k, v := range stuckFRRPodLabels {
		if got, ok := ds.Spec.Template.Labels[k]; !ok || got != v {
			return fmt.Errorf("the frr-k8s DaemonSet's pods do not carry %s=%s (template labels %v), "+
				"so the stuck pod would not look like one of them", k, v, ds.Spec.Template.Labels)
		}
	}

	selector, err := metav1.LabelSelectorAsSelector(ds.Spec.Selector)
	if err != nil {
		return fmt.Errorf("parsing the frr-k8s DaemonSet's selector: %w", err)
	}

	if selector.Matches(labels.Set(stuckFRRPodLabels)) {
		return fmt.Errorf("the frr-k8s DaemonSet's selector %s matches %v, so it would adopt the stuck pod",
			selector, stuckFRRPodLabels)
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      stuckFRRPodName,
			Namespace: frrK8sNamespace,
			Labels:    stuckFRRPodLabels,
		},
		Spec: corev1.PodSpec{
			NodeSelector: map[string]string{
				"bgp-cloud-connector.openshift.io/e2e-no-such-node": "",
			},
			Containers: []corev1.Container{{
				Name:  "stuck",
				Image: netexecImage,
			}},
		},
	}
	return c.Create(ctx, pod)
}

// CheckStuckFRRPodUnschedulable returns nil once the scheduler has
// reported the stuck pod Unschedulable while it is still Pending.
func CheckStuckFRRPodUnschedulable(ctx context.Context, c client.Client) error {
	pod := &corev1.Pod{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: frrK8sNamespace, Name: stuckFRRPodName}, pod); err != nil {
		return err
	}

	if pod.Status.Phase != corev1.PodPending {
		return fmt.Errorf("pod %s is %s, not Pending", stuckFRRPodName, pod.Status.Phase)
	}

	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse &&
			cond.Reason == corev1.PodReasonUnschedulable {
			return nil
		}
	}
	return fmt.Errorf("the scheduler has not reported pod %s Unschedulable", stuckFRRPodName)
}

// DeleteStuckFRRPod removes the pod CreateStuckFRRPod made, if it is there.
func DeleteStuckFRRPod(ctx context.Context, c client.Client) error {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: stuckFRRPodName, Namespace: frrK8sNamespace}}
	if err := c.Delete(ctx, pod); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}
