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

package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// LivenessDetectionType specifies how BGP peer health is monitored.
// +kubebuilder:validation:Enum=bfd;"bgp-keepalive"
type LivenessDetectionType string

const (
	LivenessDetectionBFD          LivenessDetectionType = "bfd"
	LivenessDetectionBGPKeepalive LivenessDetectionType = "bgp-keepalive"
)

// PhaseType represents the lifecycle phase of a resource.
// +kubebuilder:validation:Enum=Pending;Configuring;Ready;Degraded
type PhaseType string

const (
	PhasePending     PhaseType = "Pending"
	PhaseConfiguring PhaseType = "Configuring"
	PhaseReady       PhaseType = "Ready"
	PhaseDegraded    PhaseType = "Degraded"
)

// NetworkPatchOwnership states whether this controller may revert a
// Network/cluster field when BGPCloudConfiguration is deleted.
// +kubebuilder:validation:Enum=External;Owned
type NetworkPatchOwnership string

const (
	// NetworkPatchOwnershipExternal means the field was already set before this
	// controller patched Network/cluster.
	NetworkPatchOwnershipExternal NetworkPatchOwnership = "External"
	// NetworkPatchOwnershipOwned means this controller enabled the field and may
	// revert it on BGPCloudConfiguration deletion.
	NetworkPatchOwnershipOwned NetworkPatchOwnership = "Owned"
)

// PlatformType selects which cloud the operator reconciles BGP peering
// against. It is the discriminator for the cloud-specific block in the spec.
// +kubebuilder:validation:Enum=AWS;Azure;GCP;Manual
type PlatformType string

// AllPlatforms is every value the enum above accepts. The dispatch test walks
// it, so a value added to the marker and forgotten here, or added to both and
// never given a builder, fails rather than surfacing as "no platform
// implementation" at runtime on a live cluster.
var AllPlatforms = []PlatformType{PlatformAWS, PlatformAzure, PlatformGCP, PlatformManual}

const (
	// PlatformAWS discovers BGP neighbours from VPC Route Server endpoints and
	// reconciles Route Server peers and source/dest check. Requires spec.aws.
	PlatformAWS PlatformType = "AWS"
	// PlatformAzure discovers BGP neighbours from an Azure Route Server and
	// reconciles its BGP connections and the router nodes' network interfaces.
	// Requires spec.azure.
	PlatformAzure PlatformType = "Azure"
	// PlatformGCP discovers BGP neighbors from a Cloud Router and reconciles
	// NCC spokes, Cloud Router peers and GCE instance attributes. Requires
	// spec.gcp.
	PlatformGCP PlatformType = "GCP"
	// PlatformManual performs no cloud reconciliation. BGP neighbours are
	// taken from spec.bgp.peerGroups.
	PlatformManual PlatformType = "Manual"
)

const (
	ConditionNetworkOperatorPatched = "NetworkOperatorPatched"
	ConditionFRRNamespaceReady      = "FRRNamespaceReady"
	// The discovery and reconcile conditions are the operator's own rather
	// than any one provider's: every cloud reports both, and only the API
	// calls beneath them differ.
	ConditionCloudEndpointsDiscovered = "CloudEndpointsDiscovered"
	ConditionFRRConfigurationApplied  = "FRRConfigurationApplied"
	ConditionCloudResourcesReconciled = "CloudResourcesReconciled"
	ConditionCompleteNodeInventory    = "CompleteNodeInventory"
	ConditionBGPSessionsEstablished   = "BGPSessionsEstablished"
)

// BGPNeighbor identifies a single BGP peer by its IP address and AS number.
type BGPNeighbor struct {
	// address is the IP address of the BGP neighbor.
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self)",message="must be a valid IP address"
	Address string `json:"address"`
	// remoteASN is the autonomous system number of the BGP neighbor.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4294967295
	RemoteASN int64 `json:"remoteASN"`
	// ebgpMultiHop allows the session to be established with a peer that is
	// not on this node's link.
	//
	// An Azure Route Server needs it, because it sits in its own subnet rather
	// than on the node's; an AWS Route Server endpoint does not. Declared here
	// rather than inferred, because whether a neighbour is on the link is a
	// property of the cloud's topology and not something this operator can
	// work out.
	// +optional
	EBGPMultiHop bool `json:"ebgpMultiHop,omitempty"`
}

// PeerGroup is a set of router nodes sharing a neighbour set, and becomes one
// FRRConfiguration.
//
// How many groups a cluster has is a property of its cloud. Endpoints that are
// per subnet give one group per availability zone, because a node peers with
// the ones in its own; endpoints presented once for a region give a single
// group covering every router node.
type PeerGroup struct {
	// nodeSelector is a set of labels used to select the router nodes
	// that belong to this peer group.
	NodeSelector map[string]string `json:"nodeSelector"`
	// neighbors is the list of BGP peers that nodes in this group establish sessions with.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +listType=atomic
	Neighbors []BGPNeighbor `json:"neighbors"`
}

// AWSConfig names the VPC Route Servers to discover. A VPC can hold several
// and their endpoints are per subnet, which is why AWS is the cloud that
// produces more than one peer group.
type AWSConfig struct {
	// region is the AWS region where the ROSA cluster and Route Servers are deployed.
	// +kubebuilder:validation:MinLength=1
	Region string `json:"region"`
	// routeServerIDs is the list of VPC Route Server IDs used for auto-discovery
	// of BGP endpoints, neighbor IPs, availability zones, and remote ASN.
	// +kubebuilder:validation:MinItems=1
	// +listType=atomic
	RouteServerIDs []string `json:"routeServerIDs"`
}

// AzureConfig names the Route Server. Its addresses and ASN are read from it
// rather than declared: there is exactly one per virtual network, so there is
// nothing to enumerate, and Azure fixes the far-side ASN with no flag to
// change it.
type AzureConfig struct {
	// +kubebuilder:validation:MinLength=1
	SubscriptionID string `json:"subscriptionID"`
	// +kubebuilder:validation:MinLength=1
	ResourceGroup string `json:"resourceGroup"`
	// routeServerName is the Azure Route Server whose BGP connections this
	// operator manages. Azure models it as a Virtual Hub, and its
	// virtualRouterIps become the BGP neighbours.
	// +kubebuilder:validation:MinLength=1
	RouteServerName string `json:"routeServerName"`
}

// NCCConfig identifies the Network Connectivity Center hub the router nodes
// attach to as spokes. On GCP, membership is a precondition of peering rather
// than part of it: a VM cannot peer with a Cloud Router until it belongs to a
// router appliance spoke.
type NCCConfig struct {
	// +kubebuilder:validation:MinLength=1
	HubName string `json:"hubName"`
	// spokePrefix names the spokes this operator manages. Spokes are numbered
	// from it, because a spoke holds a limited number of instances.
	// +kubebuilder:validation:MinLength=1
	SpokePrefix string `json:"spokePrefix"`
	// siteToSiteDataTransfer enables NCC site-to-site data transfer on the
	// managed spokes.
	// +optional
	SiteToSiteDataTransfer bool `json:"siteToSiteDataTransfer,omitempty"`
}

// GCPConfig names the Cloud Router carrying the BGP, and the hub and spoke
// that make a node eligible to peer with it.
type GCPConfig struct {
	// +kubebuilder:validation:MinLength=1
	Project string `json:"project"`
	// +kubebuilder:validation:MinLength=1
	Region string `json:"region"`
	// cloudRouterName is the Cloud Router the router nodes peer with; its
	// interface addresses become the BGP neighbors. It must not be the
	// installer's Cloud NAT router, which has no interfaces and carries the
	// cluster's egress.
	// +kubebuilder:validation:MinLength=1
	CloudRouterName string    `json:"cloudRouterName"`
	NCC             NCCConfig `json:"ncc"`
	// enableNestedVirtualization is deprecated and ignored. The operator no
	// longer changes an instance's nested-virtualization setting. OpenShift
	// Virtualization is not supported on nested virtualization on GCP; the
	// supported worker is a metal instance. An instance that already has
	// nested virtualization keeps it.
	//
	// Deprecated: this field has no effect. It is retained for API
	// compatibility on v1beta1 and will be removed in a future API version.
	// +optional
	// +kubebuilder:default=true
	EnableNestedVirtualization *bool `json:"enableNestedVirtualization,omitempty"`
}

// PeerGroupStatus reports one group of the peering plan the operator
// discovered, and therefore what FRR was configured to peer with.
//
// Every cloud populates it, which is the bar a shared status block has to
// clear: one shaped around a single provider's resources leaves every other
// cloud reconciling peerings and reporting nothing about them, and a sibling
// block per cloud is worse.
type PeerGroupStatus struct {
	// key names the group in cloud-meaningful terms: an availability zone on
	// AWS, and whatever names the single regional endpoint elsewhere.
	Key string `json:"key"`
	// nodeSelector narrows spec.routerNodeSelector to this group. Empty means
	// every router node.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// neighbors are the addresses the router nodes in this group peer with.
	// +optional
	// +kubebuilder:validation:MaxItems=8
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=8
	Neighbors []BGPNeighbor `json:"neighbors,omitempty"`
	// rawFRRConfig preserves provider-specific FRR directives while the cached
	// peering plan is reused between cloud reconciliations.
	// +optional
	RawFRRConfig string `json:"rawFRRConfig,omitempty"`
}

// BGPConfig holds the BGP speaker configuration and optional peer groups.
type BGPConfig struct {
	// localASN is the autonomous system number for the cluster's FRR routers.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4294967295
	LocalASN int64 `json:"localASN"`
	// livenessDetection selects the mechanism used to detect BGP peer failure.
	// BFD detects failure in ~1s; bgp-keepalive relies on the BGP hold timer (~90s).
	// +optional
	// +kubebuilder:default="bgp-keepalive"
	LivenessDetection LivenessDetectionType `json:"livenessDetection,omitempty"`
	// peerGroups defines explicit BGP peer groups with neighbor addresses.
	// Required when platform is Manual; must not be set on other platforms
	// where peer groups are auto-discovered.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	PeerGroups []PeerGroup `json:"peerGroups,omitempty"`
}

// BGPCloudConfigurationSpec defines the desired BGP infrastructure configuration for the
// cluster: which cloud platform to integrate with, which nodes act as BGP
// routers, and how BGP sessions are established.
//
// +kubebuilder:validation:XValidation:rule="(self.platform == 'AWS') == has(self.aws)",message="spec.aws must be set when spec.platform is AWS, and must be absent otherwise"
// +kubebuilder:validation:XValidation:rule="(self.platform == 'Azure') == has(self.azure)",message="spec.azure must be set when spec.platform is Azure, and must be absent otherwise"
// +kubebuilder:validation:XValidation:rule="(self.platform == 'GCP') == has(self.gcp)",message="spec.gcp must be set when spec.platform is GCP, and must be absent otherwise"
// +kubebuilder:validation:XValidation:rule="self.platform != 'Manual' || (has(self.bgp.peerGroups) && size(self.bgp.peerGroups) > 0)",message="spec.bgp.peerGroups is required when spec.platform is Manual"
// +kubebuilder:validation:XValidation:rule="self.platform == 'Manual' || !has(self.bgp.peerGroups) || size(self.bgp.peerGroups) == 0",message="spec.bgp.peerGroups may only be set when spec.platform is Manual"
// +kubebuilder:validation:XValidation:rule="self.platform != 'Manual' || !has(self.forwardingNodeSelector)",message="spec.forwardingNodeSelector may only be set when spec.platform is not Manual"
type BGPCloudConfigurationSpec struct {
	// platform selects the cloud provider integration mode.
	// AWS auto-discovers BGP endpoints from VPC Route Servers.
	// Manual requires explicit peer groups in spec.bgp.peerGroups.
	Platform PlatformType `json:"platform"`
	// bgp holds the BGP speaker configuration, including local ASN,
	// liveness detection, and (under Manual platform) peer groups.
	BGP BGPConfig `json:"bgp"`
	// routerNodeSelector is a set of labels that identify which cluster nodes
	// act as BGP routers. Must match labels applied to BGP router machine pools.
	RouterNodeSelector map[string]string `json:"routerNodeSelector"`
	// forwardingNodeSelector selects nodes that send packets sourced from a
	// CUDN address. That address is not assigned to the node's cloud
	// interface, so the cloud drops the packet unless the interface is allowed
	// to pass it. Speakers selected by routerNodeSelector are always included,
	// whether or not they match this field. Nodes that match only this field
	// get that interface change and do not become BGP peers.
	//
	// The field is optional so an upgrade leaves existing clusters unchanged.
	// Unset means only speakers are updated. A selector that matches no nodes
	// has the same result. An empty map is rejected, because an empty label
	// set matches every node.
	//
	// On AWS this clears SourceDestCheck, on Azure it sets enableIPForwarding,
	// and on GCP it sets canIpForward. The field must be absent when platform
	// is Manual, because cloud reconciliation does not run.
	//
	// +optional
	// +kubebuilder:validation:MinProperties=1
	ForwardingNodeSelector map[string]string `json:"forwardingNodeSelector,omitempty"`
	// routeAdvertisementNodeSelector selects the nodes from which PodNetwork
	// routes are advertised. When omitted, RouteAdvertisements keeps its
	// default empty selector and selects all nodes. The selector is limited to
	// matchLabels for consistency with routerNodeSelector.
	// +optional
	RouteAdvertisementNodeSelector map[string]string `json:"routeAdvertisementNodeSelector,omitempty"`
	// aws holds the AWS-specific configuration for auto-discovery of BGP
	// infrastructure. Required when platform is AWS; must not be set otherwise.
	// +optional
	AWS *AWSConfig `json:"aws,omitempty"`
	// +optional
	Azure *AzureConfig `json:"azure,omitempty"`
	GCP   *GCPConfig   `json:"gcp,omitempty"`
}

// BGPCloudConfigurationStatus defines the observed state of BGPCloudConfiguration.
type BGPCloudConfigurationStatus struct {
	// phase is the current lifecycle phase of the BGP configuration.
	// +optional
	Phase PhaseType `json:"phase,omitempty"`
	// conditions represent the latest available observations of the resource's state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
	// observedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// peerGroups is the discovered peering plan: what the operator found in
	// the cloud and rendered into FRRConfigurations. Empty under
	// platform: Manual, where the plan is declared in spec.bgp.peerGroups
	// rather than discovered.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	PeerGroups []PeerGroupStatus `json:"peerGroups,omitempty"`
	// LastCloudReconcileTime records the last successful reconciliation of
	// provider-side cloud resources by the Ready path.
	// +optional
	LastCloudReconcileTime *metav1.Time `json:"lastCloudReconcileTime,omitempty"`
	// LastCloudReconciledInventoryHash identifies the router inventory included
	// in the last successful provider-side reconciliation.
	// +optional
	LastCloudReconciledInventoryHash string `json:"lastCloudReconciledInventoryHash,omitempty"`
	// FRRProviderOwnership records whether this controller may revert the FRR
	// provider patch on Network/cluster additionalRoutingCapabilities.providers.
	// Empty until the first Phase 1 reconcile completes.
	// Owned: this controller enabled FRR and may revert it on BGPCloudConfiguration deletion.
	// External: FRR was already enabled before the first Phase 1 reconcile.
	// +optional
	FRRProviderOwnership NetworkPatchOwnership `json:"frrProviderOwnership,omitempty"`
	// routeAdvertisementsOwnership records whether this controller may revert the
	// routeAdvertisements patch on Network/cluster defaultNetwork.ovnKubernetesConfig.
	// This documents the Network/cluster routeAdvertisements toggle, not the
	// RouteAdvertisements CR.
	// Empty until the first Phase 1 reconcile completes.
	// Owned: this controller enabled route advertisements and may revert them on
	// BGPCloudConfiguration deletion.
	// External: routeAdvertisements was already Enabled before the first Phase 1 reconcile.
	// +optional
	RouteAdvertisementsOwnership NetworkPatchOwnership `json:"routeAdvertisementsOwnership,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=bgpcc,categories=networking
// +kubebuilder:printcolumn:name="Platform",type="string",JSONPath=".spec.platform"
// +kubebuilder:printcolumn:name="LocalASN",type="integer",JSONPath=".spec.bgp.localASN"
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Available",type="string",JSONPath=".status.conditions[?(@.type=='Available')].status"
// +kubebuilder:printcolumn:name="Reason",type="string",JSONPath=".status.conditions[?(@.type=='Available')].reason"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:printcolumn:name="Message",type="string",priority=1,JSONPath=".status.conditions[?(@.type=='Available')].message"
// +operator-sdk:csv:customresourcedefinitions:displayName="BGP Cloud Configuration"

// BGPCloudConfiguration is the singleton cluster-scoped BGP infrastructure configuration.
type BGPCloudConfiguration struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   BGPCloudConfigurationSpec   `json:"spec,omitempty"`
	Status BGPCloudConfigurationStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// BGPCloudConfigurationList contains a list of BGPCloudConfiguration.
type BGPCloudConfigurationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BGPCloudConfiguration `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &BGPCloudConfiguration{}, &BGPCloudConfigurationList{})
		metav1.AddToGroupVersion(s, GroupVersion)
		return nil
	})
}
