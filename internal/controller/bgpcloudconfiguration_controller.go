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
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"reflect"
	"sort"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	networkingapi "github.com/openshift/bgp-cloud-connector/api/v1beta1"
	"github.com/openshift/bgp-cloud-connector/internal/platform"
	awsplatform "github.com/openshift/bgp-cloud-connector/internal/platform/aws"
	azureplatform "github.com/openshift/bgp-cloud-connector/internal/platform/azure"
	gcpplatform "github.com/openshift/bgp-cloud-connector/internal/platform/gcp"
)

// +kubebuilder:rbac:groups=networking.openshift.io,resources=bgpcloudconfigurations,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.openshift.io,resources=bgpcloudconfigurations/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=networking.openshift.io,resources=bgpcloudconfigurations/finalizers,verbs=update
// +kubebuilder:rbac:groups=networking.openshift.io,resources=bgproutings,verbs=get;list;watch
// +kubebuilder:rbac:groups=operator.openshift.io,resources=networks,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=frrk8s.metallb.io,resources=frrconfigurations,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=frrk8s.metallb.io,resources=bgpsessionstates,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=config.openshift.io,resources=infrastructures,verbs=get
// +kubebuilder:rbac:groups=cloudcredential.openshift.io,resources=credentialsrequests,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups="",resources=secrets,resourceNames=bgp-cloud-connector-aws-credentials,verbs=get,namespace=openshift-bgp-cloud-connector
// +kubebuilder:rbac:groups="",resources=secrets,resourceNames=bgp-cloud-connector-azure-credentials,verbs=get,namespace=openshift-bgp-cloud-connector
// +kubebuilder:rbac:groups="",resources=secrets,resourceNames=bgp-cloud-connector-gcp-credentials,verbs=get,namespace=openshift-bgp-cloud-connector
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=create;delete;update;patch

type PlatformBuilderFunc func(ctx context.Context, c client.Client, config *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error)

type BGPCloudConfigurationReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	PlatformBuilder PlatformBuilderFunc
	// Recorder emits Events on notable transitions. It is nil in unit tests
	// that construct the reconciler directly; emitEvent tolerates that.
	Recorder record.EventRecorder
}

// emitEvent records an Event, tolerating a nil Recorder so unit tests that omit
// it do not panic. Callers emit only on transitions, not every reconcile, so
// the 5-minute resync does not turn steady state into an event stream.
func (r *BGPCloudConfigurationReconciler) emitEvent(config *networkingapi.BGPCloudConfiguration, eventType, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Event(config, eventType, reason, sanitizeEventMessage(message))
	}
}

// settleNetworkOwnership records, once, whether this controller may revert one
// Network/cluster field on deletion.
func settleNetworkOwnership(ownership *networkingapi.NetworkPatchOwnership, enabledByUs bool) {
	if *ownership != "" {
		return
	}
	if enabledByUs {
		*ownership = networkingapi.NetworkPatchOwnershipOwned
	} else {
		*ownership = networkingapi.NetworkPatchOwnershipExternal
	}
}

// reconcileNetworkOperatorPatch runs Phase 1: it patches Network/cluster with
// FRR and routeAdvertisements, records which of those this controller now owns,
// and sets the NetworkOperatorPatched condition.
//
// The first return reports that Phase 1 did not complete and the caller must
// return the accompanying result and error unchanged. It is explicit rather
// than inferred from those two, because setDegraded yields (ctrl.Result{}, nil)
// for a terminal reason, which is indistinguishable from success.
func (r *BGPCloudConfigurationReconciler) reconcileNetworkOperatorPatch(
	ctx context.Context,
	config *networkingapi.BGPCloudConfiguration,
	baselineStatus networkingapi.BGPCloudConfigurationStatus,
) (bool, ctrl.Result, error) {
	log := logf.FromContext(ctx)
	log.Info("Phase 1: patching Network operator")

	network, frrEnabled, routeAdsEnabled, err := ReadNetworkOperatorState(ctx, r.Client)
	if err != nil {
		res, err := r.setDegraded(ctx, config, baselineStatus, networkingapi.ConditionNetworkOperatorPatched,
			ReasonNetworkReadFailed, fmt.Sprintf("failed to read Network/cluster: %v", err))
		return true, res, err
	}

	// Patch whatever is off on every reconcile so we repair drift instead of
	// reporting success over a stale Network/cluster.
	patchResult, err := PatchNetworkOperator(ctx, r.Client, network, !frrEnabled, !routeAdsEnabled)
	if err != nil {
		// A missing Network/cluster is not a patch fault. Report it as the read
		// failure it is, so the condition names the object that is absent.
		reason, message := ReasonPatchFailed, fmt.Sprintf("failed to patch Network operator: %v", err)
		if errors.Is(err, errNoNetworkCluster) {
			reason, message = ReasonNetworkReadFailed, fmt.Sprintf("failed to read Network/cluster: %v", err)
		}
		res, err := r.setDegraded(ctx, config, baselineStatus, networkingapi.ConditionNetworkOperatorPatched, reason, message)
		return true, res, err
	}

	settleNetworkOwnership(&config.Status.FRRProviderOwnership, patchResult.enabledFRRProvider)
	settleNetworkOwnership(&config.Status.RouteAdvertisementsOwnership, patchResult.enabledRouteAds)

	if config.Status.FRRProviderOwnership != baselineStatus.FRRProviderOwnership ||
		config.Status.RouteAdvertisementsOwnership != baselineStatus.RouteAdvertisementsOwnership {
		// Persist ownership before later status writes so a restart cannot lose the
		// attribution needed for delete-time cleanup.
		if err := r.persistNetworkOwnership(ctx, config); err != nil {
			if revertErr := UnpatchNetworkOperator(ctx, r.Client, patchResult.enabledFRRProvider, patchResult.enabledRouteAds); revertErr != nil {
				// Neither the record nor the rollback survived: Network/cluster stays
				// patched with nothing claiming it. The next reconcile reads FRR as
				// already enabled and settles External, so this patch is never reverted
				// on deletion. Both errors go out; recovering needs a human.
				return true, ctrl.Result{}, fmt.Errorf("persisting Network/cluster ownership: %w (also failed to revert Network operator patch: %v)", err, revertErr)
			}
			return true, ctrl.Result{}, fmt.Errorf("persisting Network/cluster ownership: %w", err)
		}
	}
	meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
		Type:               networkingapi.ConditionNetworkOperatorPatched,
		Status:             metav1.ConditionTrue,
		Reason:             ReasonPatched,
		Message:            "Network operator patched with FRR and routeAdvertisements",
		ObservedGeneration: config.Generation,
	})
	return false, ctrl.Result{}, nil
}

func readyCloudResourcesDue(config *networkingapi.BGPCloudConfiguration) bool {
	if config.Spec.Platform == networkingapi.PlatformManual {
		return false
	}
	return config.Status.LastCloudReconcileTime == nil ||
		time.Since(config.Status.LastCloudReconcileTime.Time) >= 5*time.Minute
}

//nolint:gocyclo // Reconcile intentionally coordinates the ordered controller phases and their status transitions.
func (r *BGPCloudConfigurationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	config := &networkingapi.BGPCloudConfiguration{}
	if err := r.Get(ctx, req.NamespacedName, config); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	baselineStatus := config.Status.DeepCopy()

	if config.Name != SingletonName {
		return r.setDegraded(ctx, config, *baselineStatus, networkingapi.ConditionNetworkOperatorPatched,
			ReasonInvalidName, fmt.Sprintf("BGPCloudConfiguration must be named %q, got %q", SingletonName, config.Name))
	}

	if !config.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, config)
	}

	if !controllerutil.ContainsFinalizer(config, ConfigFinalizerName) {
		controllerutil.AddFinalizer(config, ConfigFinalizerName)
		if err := r.Update(ctx, config); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Use the status read at the start of reconciliation to distinguish a spec
	// change from a Configuring phase caused by incomplete router inventory.
	specChanged := baselineStatus.ObservedGeneration != config.Generation

	config.Status.Phase = networkingapi.PhaseConfiguring
	config.Status.ObservedGeneration = config.Generation

	// Phase 1: Patch Network Operator
	if handled, res, err := r.reconcileNetworkOperatorPatch(ctx, config, *baselineStatus); handled {
		return res, err
	}

	// Phase 2: Wait for FRR
	log.Info("Phase 2: checking FRR readiness")
	ready, err := IsFRRReady(ctx, r.Client)
	if err != nil {
		return r.setDegraded(ctx, config, *baselineStatus, networkingapi.ConditionFRRNamespaceReady,
			ReasonCheckFailed, fmt.Sprintf("failed to check FRR readiness: %v", err))
	}
	if !ready {
		if err := r.patchConfigStatus(ctx, config, *baselineStatus, func(c *networkingapi.BGPCloudConfiguration) {
			c.Status.ObservedGeneration = c.Generation
			setSummaryConditions(&c.Status.Phase, &c.Status.Conditions, c.Generation,
				networkingapi.PhaseConfiguring, ReasonWaitingForFRR,
				"Waiting for the openshift-frr-k8s namespace and a running frr-k8s pod")
			meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
				Type:               networkingapi.ConditionFRRNamespaceReady,
				Status:             metav1.ConditionFalse,
				Reason:             ReasonWaitingForFRR,
				Message:            "Waiting for the openshift-frr-k8s namespace and a running frr-k8s pod",
				ObservedGeneration: c.Generation,
			})
		}); err != nil {
			return ctrl.Result{}, err
		}
		log.Info("FRR not ready, requeueing")
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
		Type:               networkingapi.ConditionFRRNamespaceReady,
		Status:             metav1.ConditionTrue,
		Reason:             ReasonFRRReady,
		Message:            "FRR namespace exists and an frr-k8s pod is running",
		ObservedGeneration: config.Generation,
	})

	// Validate the selected router nodes for every platform. Cloud providers
	// additionally need zone/providerID for their instance reconciliation;
	// Manual peering only needs the node's routable InternalIP.
	cloudNodeMetadata := config.Spec.Platform != networkingapi.PlatformManual
	// Defer the transition Event until the status write succeeds. If the write
	// conflicts, the next pass must be allowed to retry the transition once.
	incompleteEvent := ""
	routerNodes, incompleteNodes, err := r.listNodes(ctx, config, cloudNodeMetadata)
	if err != nil {
		return r.setDegraded(ctx, config, *baselineStatus, networkingapi.ConditionCompleteNodeInventory,
			ReasonCheckFailed, fmt.Sprintf("failed to list router nodes: %v", err))
	}
	readyPhase := len(incompleteNodes) == 0
	inventoryHash := ""
	if cloudNodeMetadata {
		inventoryHash = routerInventoryHash(routerNodes, incompleteNodes)
	}
	if readyPhase {
		meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
			Type:               networkingapi.ConditionCompleteNodeInventory,
			Status:             metav1.ConditionTrue,
			Reason:             ReasonNodesComplete,
			Message:            fmt.Sprintf("%d selected router node(s) have the required metadata", len(routerNodes)),
			ObservedGeneration: config.Generation,
		})
	} else {
		incompleteMsg := formatIncompleteNodesMessage(incompleteNodes, cloudNodeMetadata)
		prev := meta.FindStatusCondition(baselineStatus.Conditions, networkingapi.ConditionCompleteNodeInventory)
		if prev == nil || prev.Status != metav1.ConditionFalse {
			incompleteEvent = incompleteMsg
		}
		meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
			Type:               networkingapi.ConditionCompleteNodeInventory,
			Status:             metav1.ConditionFalse,
			Reason:             ReasonNodesIncomplete,
			Message:            incompleteMsg,
			ObservedGeneration: config.Generation,
		})
	}

	previousPeerGroups := config.Status.PeerGroups
	endpointsKnown := meta.IsStatusConditionTrue(
		baselineStatus.Conditions,
		networkingapi.ConditionCloudEndpointsDiscovered,
	)
	haveCachedPlan := len(previousPeerGroups) > 0
	// The last cloud pass failed, or is waiting on a peer: either way it did
	// not finish, and nothing else may make the next one due.
	cloudPassUnfinished := false
	if condition := meta.FindStatusCondition(baselineStatus.Conditions, networkingapi.ConditionCloudResourcesReconciled); condition != nil {
		cloudPassUnfinished = condition.Status == metav1.ConditionFalse &&
			(condition.Reason == ReasonCloudReconcileFailed || condition.Reason == ReasonPeersPending)
	}
	cloudReconcileDue := specChanged || !endpointsKnown || !haveCachedPlan ||
		readyCloudResourcesDue(config) ||
		(cloudNodeMetadata && baselineStatus.LastCloudReconciledInventoryHash != inventoryHash) ||
		cloudPassUnfinished
	// Refresh health from the last known peering plan before cloud discovery.
	// This keeps the health snapshot independent from provider errors and from
	// the cloud reconciliation deadline.
	if _, err := r.observeBGPSessionHealth(ctx, config); err != nil {
		log.Info("BGP session health observation failed; continuing reconciliation", "error", err)
	}
	config.Status.PeerGroups = nil
	if config.Spec.Platform == networkingapi.PlatformManual {
		meta.RemoveStatusCondition(&config.Status.Conditions, networkingapi.ConditionCloudEndpointsDiscovered)
		meta.RemoveStatusCondition(&config.Status.Conditions, networkingapi.ConditionCloudResourcesReconciled)
	}

	// Build the cloud platform once if configured (used in Phases 3 and 5)
	var cloudPlatform platform.CloudPlatform
	var discoveryResult *platform.DiscoveryResult
	if config.Spec.Platform != networkingapi.PlatformManual {
		if !cloudReconcileDue {
			config.Status.PeerGroups = previousPeerGroups
			discoveryResult = peerGroupsFromStatus(previousPeerGroups)
		} else {
			buildPlatform := r.PlatformBuilder
			if buildPlatform == nil {
				buildPlatform = defaultPlatformBuilder
			}
			p, err := buildPlatform(ctx, r.Client, config)
			if err != nil {
				// We will not reach Phase 5, so drop stale cloud-resource conditions from
				// a previous reconcile; leaving True here would contradict the degraded
				// cloud condition. This path returns before completeReconcile, so the
				// NodesIncomplete timer is unaffected.
				meta.RemoveStatusCondition(&config.Status.Conditions, networkingapi.ConditionCompleteNodeInventory)
				meta.RemoveStatusCondition(&config.Status.Conditions, networkingapi.ConditionCloudResourcesReconciled)
				// Asking the cluster to mint credentials and waiting for it
				// is not a fault, and is reported like Phase 2's wait rather
				// than through setDegraded.
				if errors.Is(err, platform.ErrCredentialsPending) {
					if err := r.patchConfigStatus(ctx, config, *baselineStatus, func(c *networkingapi.BGPCloudConfiguration) {
						c.Status.ObservedGeneration = c.Generation
						setSummaryConditions(&c.Status.Phase, &c.Status.Conditions, c.Generation,
							networkingapi.PhaseConfiguring, ReasonWaitingForCloudCredentials, capitalise(err.Error()))
						meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
							Type:   networkingapi.ConditionCloudEndpointsDiscovered,
							Status: metav1.ConditionFalse,
							Reason: ReasonWaitingForCloudCredentials,
							// What the resolver said, not a fixed sentence:
							// on a cluster that federates this wait does not
							// end by itself, and this is the only place that
							// is reported.
							Message:            capitalise(err.Error()),
							ObservedGeneration: c.Generation,
						})
					}); err != nil {
						return ctrl.Result{}, err
					}
					log.Info("cloud credentials not available yet, requeueing")
					return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
				}
				var credErr *platform.CredentialError
				if errors.As(err, &credErr) {
					return r.setDegraded(ctx, config, *baselineStatus, networkingapi.ConditionCloudEndpointsDiscovered,
						ReasonCloudCredentialsInvalid, credErr.Error())
				}
				return r.setDegraded(ctx, config, *baselineStatus, networkingapi.ConditionCloudEndpointsDiscovered,
					ReasonCloudDiscoveryFailed, fmt.Sprintf("failed to build the cloud platform: %v", err))
			}
			cloudPlatform = p

			// Phase 3: Discover the cloud's BGP endpoints
			log.Info("Phase 3: discovering cloud BGP endpoints")
			discoveryResult, err = cloudPlatform.DiscoverEndpoints(ctx)
			if err != nil {
				meta.RemoveStatusCondition(&config.Status.Conditions, networkingapi.ConditionCompleteNodeInventory)
				meta.RemoveStatusCondition(&config.Status.Conditions, networkingapi.ConditionCloudResourcesReconciled)
				var notFoundErr *awsplatform.RouteServerNotFoundError
				if errors.As(err, &notFoundErr) {
					return r.setDegraded(ctx, config, *baselineStatus, networkingapi.ConditionCloudEndpointsDiscovered,
						ReasonRouteServerNotFound, notFoundErr.Error())
				}
				return r.setDegraded(ctx, config, *baselineStatus, networkingapi.ConditionCloudEndpointsDiscovered,
					ReasonCloudDiscoveryFailed, fmt.Sprintf("failed to discover cloud BGP endpoints: %v", err))
			}
			config.Status.PeerGroups = peerGroupsToStatus(discoveryResult.PeerGroups)
			meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
				Type:               networkingapi.ConditionCloudEndpointsDiscovered,
				Status:             metav1.ConditionTrue,
				Reason:             ReasonDiscovered,
				Message:            fmt.Sprintf("Discovered %d peer group(s)", len(discoveryResult.PeerGroups)),
				ObservedGeneration: config.Generation,
			})
		}
	}

	// Phase 4: Apply FRR Configuration per peer group
	log.Info("Phase 4: applying FRR configurations")
	var frrCount int
	if discoveryResult != nil {
		frrCount, err = EnsureFRRConfigurationsFromGroups(ctx, r.Client, config, discoveryResult.PeerGroups)
	} else {
		frrCount = len(config.Spec.BGP.PeerGroups)
		err = EnsureFRRConfigurations(ctx, r.Client, config)
	}
	if err != nil {
		return r.setDegraded(ctx, config, *baselineStatus, networkingapi.ConditionFRRConfigurationApplied,
			ReasonApplyFailed, fmt.Sprintf("failed to apply FRR configurations: %v", err))
	}
	meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
		Type:               networkingapi.ConditionFRRConfigurationApplied,
		Status:             metav1.ConditionTrue,
		Reason:             ReasonApplied,
		Message:            fmt.Sprintf("Applied %d FRRConfiguration(s)", frrCount),
		ObservedGeneration: config.Generation,
	})

	var peersPending bool

	// Phase 5: Reconcile cloud resources (if configured)
	if cloudPlatform != nil && cloudReconcileDue {
		log.Info("Phase 5: reconciling cloud resources")
		incomplete := incompleteNodes
		if readyPhase {
			meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
				Type:               networkingapi.ConditionCompleteNodeInventory,
				Status:             metav1.ConditionTrue,
				Reason:             ReasonNodesComplete,
				Message:            fmt.Sprintf("all %d selected router nodes have the required metadata", len(routerNodes)),
				ObservedGeneration: config.Generation,
			})
		} else {
			incompleteMsg := formatIncompleteNodesMessage(incomplete, cloudNodeMetadata)
			meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
				Type:               networkingapi.ConditionCompleteNodeInventory,
				Status:             metav1.ConditionFalse,
				Reason:             ReasonNodesIncomplete,
				Message:            incompleteMsg,
				ObservedGeneration: config.Generation,
			})
		}
		// A pending peer is a wait, not a fault, and the pass is not recorded
		// as done: with the inventory unchanged, a recorded pass keeps the
		// next ones off the cloud until the resync is due. The phase is left
		// alone, since every BGPRouting waits for it to be Ready.
		err := cloudPlatform.ReconcileNodes(ctx, routerNodes)
		peersPending = errors.Is(err, platform.ErrPeersPending)
		if err != nil && !peersPending {
			res, err := r.setDegraded(ctx, config, *baselineStatus, networkingapi.ConditionCloudResourcesReconciled,
				ReasonCloudReconcileFailed, fmt.Sprintf("failed to reconcile cloud resources: %v", err))
			return r.emitIncompleteIfWritten(config, incompleteEvent, res, err)
		}

		if peersPending {
			log.Info("a route server peer is waiting for an earlier one to finish deleting, requeueing")

			// The wait is timed from its own start. A condition already
			// False for another reason would lend it that reason's
			// transition time, and the backoff would start late.
			if cond := meta.FindStatusCondition(config.Status.Conditions, networkingapi.ConditionCloudResourcesReconciled); cond != nil && cond.Reason != ReasonPeersPending {
				meta.RemoveStatusCondition(&config.Status.Conditions, networkingapi.ConditionCloudResourcesReconciled)
			}

			meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
				Type:               networkingapi.ConditionCloudResourcesReconciled,
				Status:             metav1.ConditionFalse,
				Reason:             ReasonPeersPending,
				Message:            truncateConditionMessage(capitalise(err.Error())),
				ObservedGeneration: config.Generation,
			})
		} else {
			now := metav1.Now()
			config.Status.LastCloudReconcileTime = &now
			config.Status.LastCloudReconciledInventoryHash = inventoryHash
			if readyPhase {
				meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
					Type:               networkingapi.ConditionCloudResourcesReconciled,
					Status:             metav1.ConditionTrue,
					Reason:             ReasonReconciled,
					Message:            "Cloud BGP peerings and forwarding settings reconciled",
					ObservedGeneration: config.Generation,
				})
			} else {
				meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
					Type:               networkingapi.ConditionCloudResourcesReconciled,
					Status:             metav1.ConditionFalse,
					Reason:             ReasonNodesIncomplete,
					Message:            "Cloud resources reconciled only for complete selected nodes",
					ObservedGeneration: config.Generation,
				})
			}
		}
	}

	res, err := r.completeReconcile(ctx, config, *baselineStatus, readyPhase)
	if err == nil && peersPending && config.Status.Phase != networkingapi.PhaseDegraded {
		res.RequeueAfter = min(res.RequeueAfter, peersPendingRetry(config.Status.Conditions))
	}
	return r.emitIncompleteIfWritten(config, incompleteEvent, res, err)
}

// peersPendingRetry is how soon to retry a pass that is waiting for a peer
// to finish deleting: every ten seconds for the first two minutes of the
// wait, since EC2 usually finishes within seconds, then every thirty.
func peersPendingRetry(conds []metav1.Condition) time.Duration {
	cond := meta.FindStatusCondition(conds, networkingapi.ConditionCloudResourcesReconciled)
	if time.Since(cond.LastTransitionTime.Time) >= 2*time.Minute {
		return 30 * time.Second
	}

	return 10 * time.Second
}

// emitIncompleteIfWritten emits the deferred inventory warning only after the
// status write that records the transition has succeeded.
func (r *BGPCloudConfigurationReconciler) emitIncompleteIfWritten(
	config *networkingapi.BGPCloudConfiguration,
	message string,
	res ctrl.Result,
	err error,
) (ctrl.Result, error) {
	if err == nil && message != "" {
		r.emitEvent(config, corev1.EventTypeWarning, ReasonNodesIncomplete, message)
	}
	return res, err
}

func (r *BGPCloudConfigurationReconciler) completeReconcile(
	ctx context.Context,
	config *networkingapi.BGPCloudConfiguration,
	baselineStatus networkingapi.BGPCloudConfigurationStatus,
	readyPhase bool,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	if !readyPhase {
		cond := meta.FindStatusCondition(config.Status.Conditions, networkingapi.ConditionCompleteNodeInventory)
		if cond != nil && cond.Status == metav1.ConditionFalse &&
			!cond.LastTransitionTime.IsZero() && time.Since(cond.LastTransitionTime.Time) >= 5*time.Minute {
			return r.setDegraded(ctx, config, baselineStatus, networkingapi.ConditionCompleteNodeInventory,
				ReasonNodesIncomplete, cond.Message)
		}
	}

	if err := r.patchConfigStatus(ctx, config, baselineStatus, func(c *networkingapi.BGPCloudConfiguration) {
		cloud := meta.FindStatusCondition(c.Status.Conditions, networkingapi.ConditionCloudResourcesReconciled)
		switch {
		case readyPhase && cloud != nil && cloud.Reason == ReasonPeersPending:
			// A peer waiting on a deleting one leaves the phase Ready, so
			// the wait is shown in Progressing. Each condition is set once,
			// in its final form: setting Progressing False and then True
			// would move its transition time on every pass, and the status
			// write would start the next pass.
			c.Status.Phase = networkingapi.PhaseReady
			for _, cond := range []metav1.Condition{
				{
					Type: ConditionAvailable, Status: metav1.ConditionTrue, Reason: ReasonAsExpected,
					Message: "BGP infrastructure is configured; waiting for the cloud to finish deleting a peer",
				},
				{Type: ConditionProgressing, Status: metav1.ConditionTrue, Reason: ReasonPeersPending, Message: cloud.Message},
				{Type: ConditionDegraded, Status: metav1.ConditionFalse, Reason: ReasonAsExpected},
			} {
				cond.ObservedGeneration = c.Generation
				meta.SetStatusCondition(&c.Status.Conditions, cond)
			}
		case readyPhase:
			setSummaryConditions(&c.Status.Phase, &c.Status.Conditions, c.Generation,
				networkingapi.PhaseReady, ReasonAsExpected,
				"BGP infrastructure is configured and all router nodes are complete")
		default:
			setSummaryConditions(&c.Status.Phase, &c.Status.Conditions, c.Generation,
				networkingapi.PhaseConfiguring, ReasonNodesIncomplete,
				"Waiting for all selected router nodes to report IP, zone and providerID")
		}
	}); err != nil {
		return ctrl.Result{}, err
	}

	if readyPhase && baselineStatus.Phase != networkingapi.PhaseReady {
		r.emitEvent(config, corev1.EventTypeNormal, ReasonAsExpected,
			"BGP infrastructure is configured and all router nodes are complete")
	}

	log.Info("reconciliation complete", "phase", config.Status.Phase)
	if !readyPhase {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	if sessionCondition := meta.FindStatusCondition(config.Status.Conditions, networkingapi.ConditionBGPSessionsEstablished); sessionCondition != nil {
		// BGPSessionState is owned by frr-k8s and is not watched directly: its
		// CRD is created by the FRR operator after this controller starts. Keep
		// the health snapshot fresh while sessions converge without making the
		// manager depend on that optional-at-startup API.
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
}

func peerGroupsFromStatus(groups []networkingapi.PeerGroupStatus) *platform.DiscoveryResult {
	result := &platform.DiscoveryResult{PeerGroups: make([]platform.PeerGroup, 0, len(groups))}
	for _, group := range groups {
		converted := platform.PeerGroup{Key: group.Key, NodeSelector: group.NodeSelector, RawFRRConfig: group.RawFRRConfig}
		for _, neighbor := range group.Neighbors {
			converted.Neighbors = append(converted.Neighbors, platform.DiscoveredNeighbor{
				Address: neighbor.Address, ASN: neighbor.RemoteASN, EBGPMultiHop: neighbor.EBGPMultiHop,
			})
		}
		result.PeerGroups = append(result.PeerGroups, converted)
	}
	return result
}

// routerInventoryHash identifies the node inventory the cloud was last
// reconciled against: speakers and forwarding-only nodes. A node's role is
// part of it, because moving a node between the two changes what the cloud
// must do (peer or only forward) without changing any other field.
func routerInventoryHash(complete, incomplete []platform.RouterNode) string {
	nodes := append(append([]platform.RouterNode(nil), complete...), incomplete...)
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	hash := sha256.New()
	for _, node := range nodes {
		_, _ = fmt.Fprintf(hash, "%s\x00%s\x00%s\x00%s\x00", node.Name, node.PrivateIP, node.Zone, node.ProviderID)
		// Only forwarding-only nodes add to the hash, so an inventory without
		// them hashes as before and an upgrade does not force a cloud pass.
		if node.ForwardingOnly {
			_, _ = fmt.Fprint(hash, "forwarding-only\x00")
		}
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

// peerGroupsToStatus reports the peering plan, which is what FRR was told to
// peer with and therefore the thing worth reading.
func peerGroupsToStatus(groups []platform.PeerGroup) []networkingapi.PeerGroupStatus {
	if len(groups) == 0 {
		return nil
	}
	out := make([]networkingapi.PeerGroupStatus, 0, len(groups))
	for _, g := range groups {
		pg := networkingapi.PeerGroupStatus{
			Key:          g.Key,
			NodeSelector: g.NodeSelector,
			RawFRRConfig: g.RawFRRConfig,
		}
		for _, n := range g.Neighbors {
			pg.Neighbors = append(pg.Neighbors, networkingapi.BGPNeighbor{
				Address:      n.Address,
				RemoteASN:    n.ASN,
				EBGPMultiHop: n.EBGPMultiHop,
			})
		}
		out = append(out, pg)
	}
	return out
}

// defaultPlatformBuilder constructs the cloud platform named by spec.platform.
// PlatformManual never reaches here: the controller skips platform
// construction entirely for it.
func defaultPlatformBuilder(ctx context.Context, c client.Client, config *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
	switch config.Spec.Platform {
	case networkingapi.PlatformAWS:
		return buildAWSPlatform(ctx, c, config)
	case networkingapi.PlatformAzure:
		return buildAzurePlatform(ctx, c, config)
	case networkingapi.PlatformGCP:
		return buildGCPPlatform(ctx, c, config)
	default:
		return nil, fmt.Errorf("no platform implementation for %q", config.Spec.Platform)
	}
}

func buildAWSPlatform(ctx context.Context, c client.Client, config *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
	awsSpec := config.Spec.AWS

	clusterID, err := getInfrastructureName(ctx, c)
	if err != nil {
		return nil, fmt.Errorf("reading cluster infrastructure name: %w", err)
	}

	// May report platform.ErrCredentialsPending, which Reconcile waits
	// out rather than treating as a fault.
	creds, err := awsplatform.ResolveCredentials(ctx, c, OperatorNamespace(), awsSpec.Region, configOwnerReference(config))
	if err != nil {
		return nil, err
	}

	cfg := awsplatform.Config{
		Region:            awsSpec.Region,
		RouteServerIDs:    awsSpec.RouteServerIDs,
		LocalASN:          config.Spec.BGP.LocalASN,
		LivenessDetection: string(config.Spec.BGP.LivenessDetection),
		ClusterID:         clusterID,
		Credentials:       creds,
	}

	return awsplatform.New(ctx, cfg)
}

func buildAzurePlatform(ctx context.Context, c client.Client, config *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
	azureSpec := config.Spec.Azure

	clusterID, err := getInfrastructureName(ctx, c)
	if err != nil {
		return nil, fmt.Errorf("reading cluster infrastructure name: %w", err)
	}

	// May report platform.ErrCredentialsPending, which Reconcile waits
	// out rather than treating as a fault. Where the pod already has a
	// credential -- a manager run from a desk against an az login --
	// this returns at once and the cluster is left alone.
	//
	// It also asks for a token, which is the only way to know whether
	// the credential works: azidentity builds one successfully when
	// nothing in its chain can produce a token, so without this the
	// failure arrives from DiscoverEndpoints and reads as a discovery
	// problem rather than a credentials one.
	cred, err := azureplatform.ResolveCredentials(ctx, c, OperatorNamespace(), configOwnerReference(config))
	if err != nil {
		return nil, err
	}

	return azureplatform.New(azureplatform.Config{
		Credential:      cred,
		SubscriptionID:  azureSpec.SubscriptionID,
		ResourceGroup:   azureSpec.ResourceGroup,
		RouteServerName: azureSpec.RouteServerName,
		LocalASN:        config.Spec.BGP.LocalASN,
		ClusterID:       clusterID,
	})
}

func buildGCPPlatform(ctx context.Context, c client.Client, config *networkingapi.BGPCloudConfiguration) (platform.CloudPlatform, error) {
	gcpSpec := config.Spec.GCP

	clusterID, err := getInfrastructureName(ctx, c)
	if err != nil {
		return nil, fmt.Errorf("reading cluster infrastructure name: %w", err)
	}

	// May report platform.ErrCredentialsPending, which Reconcile waits
	// out rather than treating as a fault. Where the pod already has a
	// credential -- a manager run from a desk against a gcloud login --
	// this returns at once and the cluster is left alone.
	creds, err := gcpplatform.ResolveCredentials(ctx, c, OperatorNamespace(), configOwnerReference(config))
	if err != nil {
		return nil, err
	}

	cfg := gcpplatform.Config{
		Credentials:     creds,
		Project:         gcpSpec.Project,
		Region:          gcpSpec.Region,
		CloudRouterName: gcpSpec.CloudRouterName,
		NCCHubName:      gcpSpec.NCC.HubName,
		NCCSpokePrefix:  gcpSpec.NCC.SpokePrefix,
		SiteToSite:      gcpSpec.NCC.SiteToSiteDataTransfer,
		NestedVirt:      gcpSpec.EnableNestedVirtualization == nil || *gcpSpec.EnableNestedVirtualization,
		LocalASN:        config.Spec.BGP.LocalASN,
		ClusterID:       clusterID,
	}

	return gcpplatform.New(ctx, cfg)
}

// capitalise upper-cases the first letter, because Go error strings
// start lower case and condition messages read as sentences.
func capitalise(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// configOwnerReference names the singleton as the owner of an object
// this controller creates on its behalf, so that deleting the
// configuration takes the object with it. The configuration is cluster
// scoped, which is what lets it own a namespaced object in a namespace
// that is not its own -- the ban on crossing namespaces applies to
// namespaced owners.
//
// blockOwnerDeletion is left unset deliberately: OpenShift enforces
// ownerReferencesPermissionEnforcement, which would then require this
// operator to hold delete on bgpcloudconfigurations/finalizers.
func configOwnerReference(config *networkingapi.BGPCloudConfiguration) metav1.OwnerReference {
	controller := true
	return metav1.OwnerReference{
		APIVersion: networkingapi.GroupVersion.String(),
		Kind:       "BGPCloudConfiguration",
		Name:       config.Name,
		UID:        config.UID,
		Controller: &controller,
	}
}

// OperatorNamespace is where the operator is running, which is where the
// cloud credential operator will put the secret it writes. OLM can
// install into a namespace of the administrator's choosing, so the
// Deployment passes it down; the constant covers running the manager
// from a desk.
func OperatorNamespace() string {
	if ns := os.Getenv("POD_NAMESPACE"); ns != "" {
		return ns
	}
	return DefaultOperatorNamespace
}

func getInfrastructureName(ctx context.Context, c client.Client) (string, error) {
	infra := &unstructured.Unstructured{}
	infra.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "config.openshift.io",
		Version: "v1",
		Kind:    "Infrastructure",
	})
	if err := c.Get(ctx, types.NamespacedName{Name: "cluster"}, infra); err != nil {
		return "", err
	}
	name, found, err := unstructured.NestedString(infra.Object, "status", "infrastructureName")
	if err != nil || !found || name == "" {
		return "", fmt.Errorf("status.infrastructureName not set on Infrastructure/cluster")
	}
	return name, nil
}

func (r *BGPCloudConfigurationReconciler) listNodes(ctx context.Context, config *networkingapi.BGPCloudConfiguration, requireCloudMetadata bool) (complete []platform.RouterNode, incomplete []platform.RouterNode, err error) {
	speakers, incomplete, err := r.listNodesForSelector(ctx, config.Spec.RouterNodeSelector, false, requireCloudMetadata)
	if err != nil {
		return nil, nil, err
	}
	// Only the router selector must match something: without speakers there
	// is no BGP. A forwarding selector that matches nothing is the same as
	// leaving it unset.
	if len(speakers) == 0 && len(incomplete) == 0 {
		incomplete = []platform.RouterNode{{Name: "<no matching nodes>"}}
	}
	if len(config.Spec.ForwardingNodeSelector) == 0 {
		return speakers, incomplete, nil
	}
	forwarding, forwardingIncomplete, err := r.listNodesForSelector(ctx, config.Spec.ForwardingNodeSelector, true, requireCloudMetadata)
	if err != nil {
		return nil, nil, err
	}
	return appendAbsentNodes(speakers, forwarding), appendAbsentNodes(incomplete, forwardingIncomplete), nil
}

func (r *BGPCloudConfigurationReconciler) listNodesForSelector(ctx context.Context, selector map[string]string, forwardingOnly, requireCloudMetadata bool) (complete []platform.RouterNode, incomplete []platform.RouterNode, err error) {
	nodeList := &corev1.NodeList{}
	sel := labels.SelectorFromSet(selector)
	if err := r.List(ctx, nodeList, client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return nil, nil, err
	}

	complete = make([]platform.RouterNode, 0, len(nodeList.Items))
	for i := range nodeList.Items {
		node := &nodeList.Items[i]
		rn := platform.RouterNode{
			Name:           node.Name,
			ProviderID:     node.Spec.ProviderID,
			Zone:           node.Labels["topology.kubernetes.io/zone"],
			ForwardingOnly: forwardingOnly,
		}
		for _, addr := range node.Status.Addresses {
			if addr.Type == corev1.NodeInternalIP {
				rn.PrivateIP = addr.Address
				break
			}
		}
		if rn.PrivateIP == "" || (requireCloudMetadata && (rn.Zone == "" || rn.ProviderID == "")) {
			logf.FromContext(ctx).Info("skipping router node with incomplete metadata",
				"hasInternalIP", rn.PrivateIP != "", "hasZone", rn.Zone != "", "hasProviderID", rn.ProviderID != "")
			incomplete = append(incomplete, rn)
			continue
		}
		complete = append(complete, rn)
	}
	return complete, incomplete, nil
}

func formatIncompleteNodesMessage(incomplete []platform.RouterNode, requireCloudMetadata bool) string {
	for _, n := range incomplete {
		if n.Name == "<no matching nodes>" {
			return "no nodes match spec.routerNodeSelector"
		}
	}
	parts := make([]string, 0, len(incomplete))
	for _, n := range incomplete {
		var missing []string
		if n.PrivateIP == "" {
			missing = append(missing, "IP")
		}
		if requireCloudMetadata {
			if n.Zone == "" {
				missing = append(missing, "zone")
			}
			if n.ProviderID == "" {
				missing = append(missing, "providerID")
			}
		}
		parts = append(parts, n.Name+" (missing "+strings.Join(missing, "/")+")")
	}
	return fmt.Sprintf("%d selected node(s) incomplete: %s", len(incomplete), strings.Join(parts, "; "))
}

// maxConditionMessage is the API's limit on a condition message, in bytes.
const maxConditionMessage = 32768

// truncateConditionMessage keeps a message inside the 32768-byte limit the API
// server enforces on condition messages. An over-long message fails status
// validation, which on the deletion path would wedge the finalizer.
func truncateConditionMessage(msg string) string {
	if len(msg) <= maxConditionMessage {
		return msg
	}
	// Invalid UTF-8 is rejected just as an over-long message is. Invalid
	// bytes become '?' first, so one early in the message cannot stop the
	// cut short of the limit.
	msg = strings.ToValidUTF8(msg, "?")
	if len(msg) <= maxConditionMessage {
		return msg
	}

	// Cut back to the start of the rune the limit falls in: a byte-exact cut
	// can split a multi-byte sequence.
	cut := maxConditionMessage
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}

	return msg[:cut]
}

// manualNetworkCleanupHint names what is left on Network/cluster when deletion
// completes without reverting it, so the log line is actionable rather than just
// a record that something went wrong.
func manualNetworkCleanupHint(frr, routeAds bool) string {
	left := make([]string, 0, 2)
	if frr {
		left = append(left, "remove "+FRRProviderName+" from spec.additionalRoutingCapabilities.providers")
	}
	if routeAds {
		left = append(left, "set spec.defaultNetwork.ovnKubernetesConfig.routeAdvertisements to "+RouteAdvertisementsDisabled)
	}
	return fmt.Sprintf("on network.operator.openshift.io/%s: %s", SingletonName, strings.Join(left, "; "))
}

func (r *BGPCloudConfigurationReconciler) reconcileDelete(ctx context.Context, config *networkingapi.BGPCloudConfiguration) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	baselineStatus := config.Status.DeepCopy()

	routingList := &networkingapi.BGPRoutingList{}
	if err := r.List(ctx, routingList); err != nil {
		return ctrl.Result{}, err
	}
	if len(routingList.Items) > 0 {
		log.Info("deletion blocked: BGPRouting CRs still exist", "count", len(routingList.Items))
		if err := r.reportDeletionBlocked(ctx, config, *baselineStatus, routingList.Items); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	if config.Spec.Platform != networkingapi.PlatformManual {
		log.Info("cleaning up cloud resources")
		buildPlatform := r.PlatformBuilder
		if buildPlatform == nil {
			buildPlatform = defaultPlatformBuilder
		}
		p, err := buildPlatform(ctx, r.Client, config)
		if err != nil {
			log.Error(err, "unable to build the cloud platform for cleanup, skipping cloud resource cleanup")
		} else if _, err := p.DiscoverEndpoints(ctx); err != nil {
			log.Error(err, "unable to discover endpoints for cleanup, skipping cloud resource cleanup")
		} else if err := p.Cleanup(ctx); err != nil {
			return ctrl.Result{}, fmt.Errorf("cleaning up cloud resources: %w", err)
		}
	}

	log.Info("cleaning up FRR configurations")
	if err := DeleteFRRConfigurations(ctx, r.Client, config); err != nil {
		return ctrl.Result{}, fmt.Errorf("deleting FRR configurations: %w", err)
	}

	// Revert the Network/cluster fields marked Owned. Fields marked External were
	// already on before the first Phase 1 reconcile and are never touched.
	//
	// Reverting is best effort: on failure we log the manual cleanup and let
	// deletion finish, because a leaked Network/cluster field can be undone by
	// hand while an object stuck in Terminating blocks reinstall. Remaining
	// consumers (below) are the one exception: that is not a failure, and waiting
	// is what lets the revert happen later rather than never.
	//
	// Only FRRConfiguration consumers are checked. RouteAdvertisements CRs also
	// depend on the routeAdvertisements toggle and are not looked at, so an
	// unrelated RouteAdvertisements CR can be broken by this revert.
	revertFRR := config.Status.FRRProviderOwnership == networkingapi.NetworkPatchOwnershipOwned
	revertRouteAds := config.Status.RouteAdvertisementsOwnership == networkingapi.NetworkPatchOwnershipOwned
	if revertFRR || revertRouteAds {
		// DeleteFRRConfigurations only removes objects owned by this BGPCloudConfiguration.
		// Other FRRConfiguration consumers may still require the Network patch.
		foreign, err := foreignFRRConfigurations(ctx, r.Client, config)
		switch {
		case err != nil:
			// We cannot tell whether anything else still needs the patch, so leave
			// Network/cluster as it is and complete the deletion.
			log.Error(err, "completing deletion without reverting the Network operator patch: listing FRRConfigurations failed",
				"manualCleanup", manualNetworkCleanupHint(revertFRR, revertRouteAds))
		case len(foreign) > 0:
			// Retain the finalizer and requeue rather than complete deletion: the
			// ownership flags live in this object's status, so releasing it now would
			// lose the ability to revert once those consumers are gone. This is the one
			// path that can hold the object in Terminating indefinitely, so the
			// condition names what to remove and how to force deletion instead.
			log.Info("deletion blocked: FRRConfiguration objects owned by others still exist; retaining finalizer until they are removed",
				"count", len(foreign), "frrConfigurations", foreign)
			if err := r.patchConfigStatus(ctx, config, *baselineStatus, func(c *networkingapi.BGPCloudConfiguration) {
				meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
					Type:   ConditionDeletionBlocked,
					Status: metav1.ConditionTrue,
					Reason: ReasonExternalFRRConfigsExist,
					Message: fmt.Sprintf(
						"%d FRRConfiguration(s) not owned by this BGPCloudConfiguration still consume the Network/cluster FRR patch; "+
							"deletion is blocked until they are removed: %s. "+
							"To finish deletion without reverting the patch, remove the %s finalizer.",
						len(foreign), strings.Join(foreign, ", "), ConfigFinalizerName),
					ObservedGeneration: c.Generation,
				})
			}); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		default:
			log.Info("reverting Network operator patch")
			if err := UnpatchNetworkOperator(ctx, r.Client, revertFRR, revertRouteAds); err != nil {
				log.Error(err, "completing deletion without reverting the Network operator patch: unpatch failed",
					"manualCleanup", manualNetworkCleanupHint(revertFRR, revertRouteAds))
			} else {
				log.Info("Network operator patch reverted")
			}
		}
	}

	controllerutil.RemoveFinalizer(config, ConfigFinalizerName)
	if err := r.Update(ctx, config); err != nil {
		return ctrl.Result{}, err
	}

	log.Info("finalizer removed, deletion complete")
	return ctrl.Result{}, nil
}

func (r *BGPCloudConfigurationReconciler) setDegraded(
	ctx context.Context,
	config *networkingapi.BGPCloudConfiguration,
	baselineStatus networkingapi.BGPCloudConfigurationStatus,
	condType, reason, message string,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	terminal := IsTerminalDegradedReason(reason)
	if terminal {
		log.Info("terminal degraded condition, not requeueing", "reason", reason, "message", message)
	} else {
		log.Error(fmt.Errorf("%s: %s", reason, message), "setting degraded status")
	}

	if err := r.patchConfigStatus(ctx, config, baselineStatus, func(c *networkingapi.BGPCloudConfiguration) {
		setSummaryConditions(&c.Status.Phase, &c.Status.Conditions, c.Generation,
			networkingapi.PhaseDegraded, reason, message)
		meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
			Type:               condType,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: c.Generation,
		})
	}); err != nil {
		return ctrl.Result{}, err
	}
	// Emit only when the fault is new: crossing into Degraded or changing the
	// reason while Degraded. A persistent fault is aggregated by Event count.
	if degradedCauseChanged(baselineStatus.Conditions, reason) {
		r.emitEvent(config, corev1.EventTypeWarning, reason, message)
	}
	if terminal {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
}

func nodeRelevantChangePredicate() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNode, ok1 := e.ObjectOld.(*corev1.Node)
			newNode, ok2 := e.ObjectNew.(*corev1.Node)
			if !ok1 || !ok2 {
				return true
			}
			if !reflect.DeepEqual(oldNode.Labels, newNode.Labels) {
				return true
			}
			if oldNode.Spec.ProviderID != newNode.Spec.ProviderID {
				return true
			}
			return !reflect.DeepEqual(oldNode.Status.Addresses, newNode.Status.Addresses)
		},
	}
}

// SetupWithManager watches only APIs that exist on every cluster the
// operator can be installed on. FRRConfiguration is not one of them: CNO
// creates that CRD in response to the patch this controller applies in
// Phase 1, so demanding it here would mean the manager could only start
// on a cluster where its own work had already been done. Drift on the
// FRRConfigurations we write is picked up by ResyncInterval instead.
func (r *BGPCloudConfigurationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&networkingapi.BGPCloudConfiguration{}).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, _ client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: SingletonName}}}
			},
		), builder.WithPredicates(nodeRelevantChangePredicate())).
		Watches(&networkingapi.BGPRouting{}, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, _ client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: SingletonName}}}
			},
		), builder.WithPredicates(predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return true },
			DeleteFunc:  func(event.DeleteEvent) bool { return true },
			UpdateFunc:  func(event.UpdateEvent) bool { return false },
			GenericFunc: func(event.GenericEvent) bool { return false },
		})).
		Named("bgpcloudconfiguration").
		Complete(r)
}

// appendAbsentNodes appends nodes from extra whose names are not already in first.
func appendAbsentNodes(first, extra []platform.RouterNode) []platform.RouterNode {
	seen := make(map[string]struct{}, len(first))
	for _, n := range first {
		seen[n.Name] = struct{}{}
	}
	for _, n := range extra {
		if _, found := seen[n.Name]; found {
			continue
		}
		seen[n.Name] = struct{}{}
		first = append(first, n)
	}
	return first
}
