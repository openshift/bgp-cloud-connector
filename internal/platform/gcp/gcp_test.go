package gcp

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/openshift/bgp-cloud-connector/internal/platform"
)

// recordingCompute records what ReconcileNodes asks of the Cloud Router.
type recordingCompute struct {
	topology       *CloudRouterTopology
	reconcilePeers int
	canIPForward   int
	nestedVirt     int
	peerNodes      []RouterNode
	preservedNodes []RouterNode
}

type forwardingResult struct {
	known bool
	err   error
}

type forwardingCompute struct {
	recordingCompute
	results map[string]forwardingResult
}

func (c *forwardingCompute) EnsureCanIPForward(_ context.Context, node RouterNode) (bool, bool, error) {
	c.canIPForward++
	result := c.results[node.Name]
	return false, result.known, result.err
}

func (c *recordingCompute) EnsureCanIPForward(context.Context, RouterNode) (bool, bool, error) {
	c.canIPForward++
	return false, true, nil
}

func (c *recordingCompute) EnsureNestedVirtualization(context.Context, RouterNode) (bool, error) {
	c.nestedVirt++
	return false, nil
}

func (c *recordingCompute) GetRouterTopology(context.Context, string) (*CloudRouterTopology, error) {
	return c.topology, nil
}

func (c *recordingCompute) ReconcilePeers(_ context.Context, _, _ string, nodes, preserved []RouterNode, topology *CloudRouterTopology, _ int) (bool, int, error) {
	c.reconcilePeers++
	c.peerNodes = append([]RouterNode(nil), nodes...)
	c.preservedNodes = append([]RouterNode(nil), preserved...)
	// A peer per interface, preserved nodes' existing pairs included, the
	// way the real count does. The error fakes run with no topology at
	// all, so a missing one counts one interface rather than crashing.
	interfaces := 1
	if topology != nil && len(topology.InterfaceNames) > 0 {
		interfaces = len(topology.InterfaceNames)
	}
	return false, (len(nodes) + len(preserved)) * interfaces, nil
}

func (c *recordingCompute) ClearPeers(context.Context, string, string) (bool, error) {
	return false, nil
}

// recordingNCC reports the spokes that already exist and records every call
// that would change them.
type recordingNCC struct {
	existing []string
	deleted  []string
	updated  []string
}

func (n *recordingNCC) ReconcileSpoke(_ context.Context, spokeName, _ string, _ []RouterNode, _ bool) (bool, error) {
	n.updated = append(n.updated, spokeName)
	return false, nil
}

func (n *recordingNCC) DeleteSpoke(_ context.Context, spokeName string) (bool, error) {
	n.deleted = append(n.deleted, spokeName)
	return true, nil
}

func (n *recordingNCC) ListSpokesByPrefix(context.Context, string, string) ([]string, error) {
	return n.existing, nil
}

func testPlatform(compute ComputeClient, ncc NCCClient) *Platform {
	return &Platform{
		cfg: Config{
			CloudRouterName: "cluster-cudn-cr",
			NCCHubName:      "cluster-ncc-hub",
			NCCSpokePrefix:  "cluster-bgp-spoke",
			LocalASN:        65001,
			ClusterID:       "cluster",
		},
		compute: compute,
		ncc:     ncc,
	}
}

func testTopology() *CloudRouterTopology {
	return &CloudRouterTopology{
		CloudRouterASN: 65000,
		InterfaceNames: []string{"if-a", "if-b"},
		InterfaceIPs:   []string{"169.254.1.1", "169.254.1.5"},
	}
}

// TestReconcileNodes_EmptyNodeListLeavesCloudAlone covers a router node
// selector that momentarily matches nothing, which happens whenever the label
// is being moved during a rollout.
//
// Reconciling an empty set the same way as a shrunk one deletes every spoke
// and writes a peer list with none of ours in it, so a transient gap in the
// node list tears down BGP for the whole cluster. Releasing the estate is what
// Cleanup is for, and it runs on deletion, where the intent is unambiguous.
func TestReconcileNodes_EmptyNodeListLeavesCloudAlone(t *testing.T) {
	compute := &recordingCompute{topology: testTopology()}
	ncc := &recordingNCC{existing: []string{"cluster-bgp-spoke-0", "cluster-bgp-spoke-1"}}

	if err := testPlatform(compute, ncc).ReconcileNodes(context.Background(), nil); err != nil {
		t.Fatalf("ReconcileNodes on an empty node list: %v", err)
	}

	if len(ncc.deleted) != 0 {
		t.Errorf("deleted spokes %v, want none: an empty node list must not release the estate", ncc.deleted)
	}
	if compute.reconcilePeers != 0 {
		t.Errorf("ReconcilePeers called %d times, want 0: writing an empty peer set removes every owned peer", compute.reconcilePeers)
	}
}

func TestReconcileNodes_ForwardingOnlyLeavesPeersAlone(t *testing.T) {
	compute := &recordingCompute{topology: testTopology()}
	ncc := &recordingNCC{existing: []string{"cluster-bgp-spoke-0"}}
	p := testPlatform(compute, ncc)
	p.cfg.NestedVirt = true
	nodes := []platform.RouterNode{{
		Name:           "worker-a",
		ProviderID:     "gce://openshift-qe/us-east1-b/worker-a",
		PrivateIP:      "10.0.0.5",
		ForwardingOnly: true,
	}}

	if err := p.ReconcileNodes(context.Background(), nodes); err != nil {
		t.Fatalf("ReconcileNodes: %v", err)
	}
	if compute.canIPForward != 1 {
		t.Errorf("EnsureCanIPForward called %d times, want 1", compute.canIPForward)
	}
	if compute.nestedVirt != 0 || compute.reconcilePeers != 0 || len(ncc.updated) != 0 || len(ncc.deleted) != 0 {
		t.Errorf("nestedVirt=%d peers=%d ncc updated=%v deleted=%v, want none", compute.nestedVirt, compute.reconcilePeers, ncc.updated, ncc.deleted)
	}
}

// TestReconcileNodes_ShrunkNodeListStillReconciles guards the early return
// from swallowing the case it must not: losing one node of several still has
// to reach the Cloud Router, or a removed node keeps its peer forever.
func TestReconcileNodes_ShrunkNodeListStillReconciles(t *testing.T) {
	compute := &recordingCompute{topology: testTopology()}
	ncc := &recordingNCC{existing: []string{"cluster-bgp-spoke-0", "cluster-bgp-spoke-1"}}

	nodes := []platform.RouterNode{{
		Name:       "worker-a",
		ProviderID: "gce://openshift-qe/us-east1-b/worker-a",
		Zone:       "us-east1-b",
		PrivateIP:  "10.0.128.2",
	}}

	if err := testPlatform(compute, ncc).ReconcileNodes(context.Background(), nodes); err != nil {
		t.Fatalf("ReconcileNodes: %v", err)
	}

	if compute.reconcilePeers != 1 {
		t.Errorf("ReconcilePeers called %d times, want 1", compute.reconcilePeers)
	}
	if len(ncc.updated) != 1 || ncc.updated[0] != "cluster-bgp-spoke-0" {
		t.Errorf("reconciled spokes %v, want [cluster-bgp-spoke-0]: one node needs one spoke", ncc.updated)
	}
	if len(ncc.deleted) != 1 || ncc.deleted[0] != "cluster-bgp-spoke-1" {
		t.Errorf("deleted spokes %v, want [cluster-bgp-spoke-1]: the second spoke is now surplus", ncc.deleted)
	}
}

// TestReconcileNodes_SiteToSiteMismatchStillReconcilesPeers covers a
// router node joining while the spec asks for a site-to-site setting
// the spoke cannot take. The node joins the spoke regardless, so it
// still needs its Cloud Router peers; the mismatch is returned after.
func TestReconcileNodes_SiteToSiteMismatchStillReconcilesPeers(t *testing.T) {
	compute := &recordingCompute{topology: testTopology()}
	ncc := &mismatchedNCC{mismatched: "cluster-bgp-spoke-0"}

	err := testPlatform(compute, ncc).ReconcileNodes(context.Background(), testMetricsNodes())
	if !errors.Is(err, errSiteToSiteFixed) {
		t.Errorf("ReconcileNodes error = %v, want the site-to-site mismatch", err)
	}
	if compute.reconcilePeers != 1 {
		t.Errorf("ReconcilePeers called %d times, want 1", compute.reconcilePeers)
	}
}

func TestReconcileNodes_ForwardingFailureSkipsNodeAndContinues(t *testing.T) {
	refusal := errors.New("permission denied")
	compute := &forwardingCompute{
		recordingCompute: recordingCompute{topology: testTopology()},
		results: map[string]forwardingResult{
			"victim":  {known: true, err: refusal},
			"control": {known: true},
		},
	}
	nodes := []platform.RouterNode{
		{Name: "victim", ProviderID: "gce://project/us-east1-b/victim", PrivateIP: "10.0.128.2"},
		{Name: "control", ProviderID: "gce://project/us-east1-c/control", PrivateIP: "10.0.128.3"},
	}

	err := testPlatform(compute, &recordingNCC{}).ReconcileNodes(context.Background(), nodes)
	if !errors.Is(err, refusal) || !strings.Contains(err.Error(), "victim") {
		t.Fatalf("ReconcileNodes error = %v, want victim refusal", err)
	}
	if compute.canIPForward != 2 {
		t.Errorf("EnsureCanIPForward called %d times, want 2", compute.canIPForward)
	}
	if len(compute.peerNodes) != 1 || compute.peerNodes[0].Name != "control" {
		t.Errorf("peer nodes = %v, want only control", compute.peerNodes)
	}
	if len(compute.preservedNodes) != 0 {
		t.Errorf("preserved nodes = %v, want none", compute.preservedNodes)
	}
}

func TestReconcileNodes_UnknownForwardingPreservesExistingPeer(t *testing.T) {
	inspectionFailure := errors.New("read failed")
	compute := &forwardingCompute{
		recordingCompute: recordingCompute{topology: testTopology()},
		results: map[string]forwardingResult{
			"unknown": {err: inspectionFailure},
			"control": {known: true},
		},
	}
	nodes := []platform.RouterNode{
		{Name: "unknown", ProviderID: "gce://project/us-east1-b/unknown", PrivateIP: "10.0.128.2"},
		{Name: "control", ProviderID: "gce://project/us-east1-c/control", PrivateIP: "10.0.128.3"},
	}

	err := testPlatform(compute, &recordingNCC{}).ReconcileNodes(context.Background(), nodes)
	if !errors.Is(err, inspectionFailure) {
		t.Fatalf("ReconcileNodes error = %v, want inspection failure", err)
	}
	if len(compute.peerNodes) != 1 || compute.peerNodes[0].Name != "control" {
		t.Errorf("peer nodes = %v, want only control", compute.peerNodes)
	}
	if len(compute.preservedNodes) != 1 || compute.preservedNodes[0].Name != "unknown" {
		t.Errorf("preserved nodes = %v, want only unknown", compute.preservedNodes)
	}
}
