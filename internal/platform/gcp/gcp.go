package gcp

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"google.golang.org/api/option"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/openshift/bgp-cloud-connector/internal/platform"
)

// Config is everything the GCP platform needs that the controller cannot work
// out for itself. It is spec.gcp plus the two values every platform is given.
type Config struct {
	// Credentials is what the caller resolved with ResolveCredentials.
	// Empty means fall back to the Google libraries' own chain, which is
	// only useful from a desk: in a pod that chain reaches the metadata
	// server, and no pod here can.
	Credentials []option.ClientOption

	Project         string
	Region          string
	CloudRouterName string
	NCCHubName      string
	NCCSpokePrefix  string
	SiteToSite      bool
	NestedVirt      bool
	// LocalASN is the ASN FRR runs with on the router nodes, which is what
	// Cloud Router peers are configured to expect.
	LocalASN int64
	// ClusterID names Cloud Router peers so that two clusters sharing a
	// router do not collide.
	ClusterID string
}

// Platform reconciles GCP Cloud Router peering and NCC spokes for the
// BGP router nodes.
type Platform struct {
	cfg     Config
	compute ComputeClient
	ncc     NCCClient
}

// New builds a Platform against the live Google APIs.
func New(ctx context.Context, cfg Config) (*Platform, error) {
	computeClient, err := NewComputeClient(ctx, cfg.Project, cfg.Region, cfg.Credentials...)
	if err != nil {
		return nil, &platform.CredentialError{Msg: fmt.Sprintf("GCP compute client: %v", err)}
	}
	nccClient, err := NewNCCClient(ctx, cfg.Project, cfg.Region, cfg.Credentials...)
	if err != nil {
		return nil, &platform.CredentialError{Msg: fmt.Sprintf("GCP network connectivity client: %v", err)}
	}
	return &Platform{cfg: cfg, compute: computeClient, ncc: nccClient}, nil
}

// DiscoverEndpoints reads the Cloud Router and returns a single peer group.
//
// Every router node peers with the same Cloud Router interface addresses, so
// unlike AWS there is no per-zone split and one FRRConfiguration covers every
// router node. The group carries no node selector for the same reason.
func (p *Platform) DiscoverEndpoints(ctx context.Context) (*platform.DiscoveryResult, error) {
	topology, err := p.compute.GetRouterTopology(ctx, p.cfg.CloudRouterName)
	if err != nil {
		platform.RecordCloudAPIError(platform.PlatformGCP, platform.OpDiscover)
		return nil, fmt.Errorf("reading Cloud Router %q topology: %w", p.cfg.CloudRouterName, err)
	}
	if len(topology.InterfaceIPs) == 0 {
		// Not counted: the read succeeded, the router simply has no interface
		// to peer with. Someone has to add one; GCP did nothing wrong.
		return nil, fmt.Errorf("no interfaces on Cloud Router %q", p.cfg.CloudRouterName)
	}

	group := platform.PeerGroup{
		Key:          p.cfg.CloudRouterName,
		RawFRRConfig: rawFRRConfig(p.cfg.LocalASN, topology.InterfaceIPs),
	}
	for _, ip := range topology.InterfaceIPs {
		group.Neighbors = append(group.Neighbors, platform.DiscoveredNeighbor{
			Address: ip,
			ASN:     topology.CloudRouterASN,
		})
	}

	return &platform.DiscoveryResult{PeerGroups: []platform.PeerGroup{group}}, nil
}

// rawFRRConfig renders the FRR directives the structured neighbor API cannot
// express. A Cloud Router interface is not on the node's link in the way FRR
// expects, so without disable-connected-check it rejects the neighbor as
// unreachable and no session comes up.
func rawFRRConfig(localASN int64, interfaceIPs []string) string {
	lines := []string{"      router bgp " + strconv.FormatInt(localASN, 10)}
	for _, ip := range interfaceIPs {
		lines = append(lines, "       neighbor "+ip+" disable-connected-check")
	}
	return strings.Join(lines, "\n") + "\n"
}

// ReconcileNodes brings GCE instance attributes, NCC spokes and Cloud Router
// peers into line with the given router nodes.
func (p *Platform) ReconcileNodes(ctx context.Context, nodes []platform.RouterNode) error {
	logger := log.FromContext(ctx)

	// No router nodes is a gap in the selector, not an instruction to release
	// the estate. Reconciling it deletes every spoke and writes a peer list
	// with none of ours in it, so a label being moved during a rollout would
	// drop BGP for the whole cluster. Cleanup releases these resources, and it
	// runs on deletion, where the intent is unambiguous.
	if len(nodes) == 0 {
		logger.Info("no router nodes matched; leaving Cloud Router peers and NCC spokes as they are")
		return nil
	}

	routerNodes, err := toRouterNodes(nodes)
	if err != nil {
		return err
	}

	forwardingNodes := make([]platform.RouterNode, 0, len(nodes))
	var unknownNodes []platform.RouterNode
	var forwardingErrs []error
	for i, node := range routerNodes {
		changed, known, err := p.compute.EnsureCanIPForward(ctx, node)
		if err != nil {
			platform.RecordCloudAPIError(platform.PlatformGCP, platform.OpNodeForwarding)
			forwardingErrs = append(forwardingErrs, fmt.Errorf("node %q: %w", node.Name, err))
			if !known {
				unknownNodes = append(unknownNodes, nodes[i])
			}
			continue
		}
		forwardingNodes = append(forwardingNodes, nodes[i])
		if changed {
			logger.Info("enabled canIpForward", "instance", node.Name)
		}
	}
	forwardingErr := errors.Join(forwardingErrs...)
	if forwardingErr != nil {
		forwardingErr = fmt.Errorf("enabling IP forwarding: %w", forwardingErr)
	}
	logger.Info("IP forwarding reconciled",
		"nodeCount", len(forwardingNodes), "unknownNodeCount", len(unknownNodes),
		"skippedNodeCount", len(nodes)-len(forwardingNodes)-len(unknownNodes))

	// selectedSpeakers is every speaker the selection names, however
	// forwarding went for it. It answers one question only -- is there
	// anything to peer at all -- because that is a property of the
	// selection, not of the survivors: with every speaker failed, the
	// peer list still has to be reconciled, to none.
	selectedSpeakers := platform.Speakers(nodes)
	if len(selectedSpeakers) == 0 {
		return forwardingErr
	}
	// speakerNodes are the speakers whose forwarding is enabled: they get
	// spokes and desired peers.
	speakerNodes, err := toRouterNodes(platform.Speakers(forwardingNodes))
	if err != nil {
		return err
	}
	// preservedNodes are the speakers whose forwarding state could not be
	// read: they keep the spokes and peers they already have. A speaker
	// known unable to forward is in neither list, which is how its peers
	// come to be removed.
	preservedNodes, err := toRouterNodes(platform.Speakers(unknownNodes))
	if err != nil {
		return err
	}

	if p.cfg.NestedVirt {
		for _, node := range speakerNodes {
			changed, err := p.compute.EnsureNestedVirtualization(ctx, node)
			if err != nil {
				platform.RecordCloudAPIError(platform.PlatformGCP, platform.OpNodeForwarding)
				// The forwarding failures are joined rather than dropped:
				// they name the nodes that cannot forward, which is what
				// the degraded condition is read for.
				return errors.Join(forwardingErr,
					fmt.Errorf("enabling nested virtualization on %q: %w", node.Name, err))
			}
			if changed {
				logger.Info("enabled nested virtualization", "instance", node.Name)
			}
		}
	}

	// A VM cannot peer with a Cloud Router until it belongs to a router
	// appliance spoke, so the spokes come before the peers. A site-to-site
	// mismatch leaves the spokes' instances reconciled, so the peers are
	// still brought into line before it is returned.
	spokeNodes := append(append([]RouterNode(nil), speakerNodes...), preservedNodes...)
	spokeChanges, err := ReconcileNCCSpokes(ctx, p.ncc, p.cfg.NCCHubName, p.cfg.NCCSpokePrefix, p.cfg.SiteToSite, spokeNodes)
	var mismatch error
	switch {
	case errors.Is(err, errSiteToSiteFixed):
		mismatch = fmt.Errorf("reconciling NCC spokes: %w", err)
	case err != nil:
		platform.RecordCloudAPIError(platform.PlatformGCP, platform.OpNCC)
		return errors.Join(forwardingErr, fmt.Errorf("reconciling NCC spokes: %w", err))
	}
	if spokeChanges > 0 {
		logger.Info("NCC spokes updated", "changes", spokeChanges)
	}

	topology, err := p.compute.GetRouterTopology(ctx, p.cfg.CloudRouterName)
	if err != nil {
		platform.RecordCloudAPIError(platform.PlatformGCP, platform.OpPeer)
		return errors.Join(forwardingErr, fmt.Errorf("reading Cloud Router %q topology: %w", p.cfg.CloudRouterName, err))
	}
	changed, managedPeers, err := p.compute.ReconcilePeers(ctx, p.cfg.CloudRouterName, p.cfg.ClusterID, speakerNodes, preservedNodes, topology, int(p.cfg.LocalASN))
	if err != nil {
		platform.RecordCloudAPIError(platform.PlatformGCP, platform.OpPeer)
		return errors.Join(forwardingErr, fmt.Errorf("reconciling Cloud Router peers: %w", err))
	}
	// Unlike AWS and Azure, nothing is read back here. ReconcilePeers writes
	// the Cloud Router's whole peer list in one patch, so it either applied or
	// returned the error above; there is no half-written state for a re-read
	// to catch, and asking again would only cost another API call. The
	// managed count is what the reconcile itself left behind, preserved
	// peers included, which is what the gauge reports on the other
	// platforms.
	platform.SetCloudPeersManaged(platform.PlatformGCP, float64(managedPeers))
	if changed {
		logger.Info("Cloud Router peers updated", "router", p.cfg.CloudRouterName, "nodes", len(speakerNodes))
	}
	return errors.Join(forwardingErr, mismatch)
}

// Cleanup releases the Cloud Router peers and NCC spokes this platform made.
func (p *Platform) Cleanup(ctx context.Context) error {
	if _, err := p.compute.ClearPeers(ctx, p.cfg.CloudRouterName, p.cfg.ClusterID); err != nil {
		platform.RecordCloudAPIError(platform.PlatformGCP, platform.OpPeer)
		return fmt.Errorf("clearing Cloud Router peers: %w", err)
	}
	platform.SetCloudPeersManaged(platform.PlatformGCP, 0)
	ids, err := p.ncc.ListSpokesByPrefix(ctx, p.cfg.NCCHubName, p.cfg.NCCSpokePrefix)
	if err != nil {
		platform.RecordCloudAPIError(platform.PlatformGCP, platform.OpNCC)
		return fmt.Errorf("listing NCC spokes: %w", err)
	}
	for _, id := range ids {
		if _, err := p.ncc.DeleteSpoke(ctx, id); err != nil {
			platform.RecordCloudAPIError(platform.PlatformGCP, platform.OpNCC)
			return fmt.Errorf("deleting NCC spoke %q: %w", id, err)
		}
	}
	return nil
}

// toRouterNodes resolves the cloud-neutral node list into GCE identities.
func toRouterNodes(nodes []platform.RouterNode) ([]RouterNode, error) {
	out := make([]RouterNode, 0, len(nodes))
	for _, n := range nodes {
		inst, err := ParseProviderID(n.ProviderID)
		if err != nil {
			return nil, fmt.Errorf("node %q: %w", n.Name, err)
		}
		out = append(out, RouterNode{
			Name:      inst.Name,
			SelfLink:  inst.SelfLink,
			Zone:      inst.Zone,
			IPAddress: n.PrivateIP,
		})
	}
	return out, nil
}
