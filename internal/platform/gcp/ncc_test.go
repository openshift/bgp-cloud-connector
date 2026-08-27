package gcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/api/googleapi"
	"google.golang.org/api/networkconnectivity/v1"
	"google.golang.org/api/option"
)

func spokeWith(siteToSite bool, instances ...*networkconnectivity.RouterApplianceInstance) *networkconnectivity.Spoke {
	return &networkconnectivity.Spoke{
		LinkedRouterApplianceInstances: &networkconnectivity.LinkedRouterApplianceInstances{
			SiteToSiteDataTransfer: siteToSite,
			Instances:              instances,
		},
	}
}

func appliance(name, ip string) *networkconnectivity.RouterApplianceInstance {
	return &networkconnectivity.RouterApplianceInstance{
		VirtualMachine: SelfLink("proj", "us-east1-b", name),
		IpAddress:      ip,
	}
}

func routerNode(name, ip string) RouterNode {
	return RouterNode{
		Name:      name,
		SelfLink:  SelfLink("proj", "us-east1-b", name),
		Zone:      "us-east1-b",
		IPAddress: ip,
	}
}

// TestSpokeMatches covers what a patch can change: the instances and the
// address each is reached on. Comparing only the instance self links would let
// a node keeping its instance while changing address read as nothing to do.
func TestSpokeMatches(t *testing.T) {
	for _, tc := range []struct {
		name  string
		spoke *networkconnectivity.Spoke
		nodes []RouterNode
		want  bool
	}{
		{
			name:  "identical",
			spoke: spokeWith(false, appliance("worker-a", "10.0.1.4")),
			nodes: []RouterNode{routerNode("worker-a", "10.0.1.4")},
			want:  true,
		},
		{
			name:  "a node joins",
			spoke: spokeWith(false, appliance("worker-a", "10.0.1.4")),
			nodes: []RouterNode{routerNode("worker-a", "10.0.1.4"), routerNode("worker-b", "10.0.1.5")},
			want:  false,
		},
		{
			name:  "a node leaves",
			spoke: spokeWith(false, appliance("worker-a", "10.0.1.4"), appliance("worker-b", "10.0.1.5")),
			nodes: []RouterNode{routerNode("worker-a", "10.0.1.4")},
			want:  false,
		},
		{
			name:  "a node keeps its instance and changes address",
			spoke: spokeWith(false, appliance("worker-a", "10.0.1.4")),
			nodes: []RouterNode{routerNode("worker-a", "10.0.1.9")},
			want:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := spokeMatches(tc.spoke, tc.nodes); got != tc.want {
				t.Errorf("spokeMatches = %v, want %v", got, tc.want)
			}
		})
	}
}

// fakeSpokeServer serves one existing spoke as the NCC API does, and
// answers a patch as GCP does: a mask naming
// linkedRouterApplianceInstances.siteToSiteDataTransfer is refused with
// 400 whatever the value, because GCP fixes that setting when a spoke
// is created. Observed against a live spoke on 2026-11-06, both with
// the value unchanged and with it flipped. It records each patch's
// mask.
func fakeSpokeServer(t *testing.T, existing *networkconnectivity.Spoke) (*httptest.Server, *[]string) {
	t.Helper()
	var masks []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if err := json.NewEncoder(w).Encode(existing); err != nil {
				t.Errorf("encoding: %v", err)
			}
		case http.MethodPatch:
			mask := r.URL.Query().Get("updateMask")
			masks = append(masks, mask)
			if strings.Contains(mask, "siteToSiteDataTransfer") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":400,"message":"changing field \"linked_router_appliance_instances.site_to_site_data_transfer\" is not allowed: invalid argument","status":"INVALID_ARGUMENT"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"done":true}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &masks
}

func fakeNCCClient(t *testing.T, srv *httptest.Server) *nccClient {
	t.Helper()
	svc, err := networkconnectivity.NewService(context.Background(),
		option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("building the client: %v", err)
	}
	return &nccClient{api: &gcpNCCAPI{svc: svc}, project: "proj", region: "us-east1"}
}

// A router node joining is the everyday change to a spoke. The patch
// that adds it must leave site-to-site data transfer out of its mask,
// or GCP refuses the whole patch and the node is never added. Observed
// on an OSD cluster when a fourth worker was labelled a router.
func TestReconcileSpokeAddsANodeWithoutNamingSiteToSite(t *testing.T) {
	srv, masks := fakeSpokeServer(t, spokeWith(false, appliance("worker-a", "10.0.1.4")))
	n := fakeNCCClient(t, srv)

	changed, err := n.ReconcileSpoke(context.Background(), "spoke-0", "hub",
		[]RouterNode{routerNode("worker-a", "10.0.1.4"), routerNode("worker-b", "10.0.1.5")}, false)
	if err != nil {
		t.Fatalf("ReconcileSpoke: %v", err)
	}
	if !changed {
		t.Error("ReconcileSpoke reported no change after adding a node")
	}
	if want := []string{"linkedRouterApplianceInstances.instances"}; !slices.Equal(*masks, want) {
		t.Errorf("patch masks = %q, want %q", *masks, want)
	}
}

// GCP will not change site-to-site data transfer on an existing spoke,
// so a spec that differs from the spoke is reported, not patched: no
// patch is sent for it, and the error says how to change it.
func TestReconcileSpokeReportsASiteToSiteItCannotApply(t *testing.T) {
	srv, masks := fakeSpokeServer(t, spokeWith(true, appliance("worker-a", "10.0.1.4")))
	n := fakeNCCClient(t, srv)

	_, err := n.ReconcileSpoke(context.Background(), "spoke-0", "hub",
		[]RouterNode{routerNode("worker-a", "10.0.1.4")}, false)
	if err == nil || !strings.Contains(err.Error(), "only when the spoke is created") {
		t.Errorf("ReconcileSpoke error = %v, want one saying the setting is chosen only when the spoke is created", err)
	}
	if len(*masks) != 0 {
		t.Errorf("sent patches %q; want none, since GCP refuses this change", *masks)
	}
}

type fakeNCCAPI struct {
	spoke  *networkconnectivity.Spoke
	getErr error

	pages [][]*networkconnectivity.Spoke // one entry per List page

	deleteErr error

	createCalls []createSpokeCall
	patchCalls  []patchSpokeCall
	deleted     []string
}

type createSpokeCall struct {
	parent, spokeID string
	spoke           *networkconnectivity.Spoke
}

type patchSpokeCall struct {
	name  string
	spoke *networkconnectivity.Spoke
	mask  string
}

func (f *fakeNCCAPI) GetSpoke(context.Context, string) (*networkconnectivity.Spoke, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.spoke, nil
}

func (f *fakeNCCAPI) CreateSpoke(_ context.Context, parent, spokeID string, spoke *networkconnectivity.Spoke) (*networkconnectivity.GoogleLongrunningOperation, error) {
	f.createCalls = append(f.createCalls, createSpokeCall{parent: parent, spokeID: spokeID, spoke: spoke})
	return &networkconnectivity.GoogleLongrunningOperation{Name: "op"}, nil
}

func (f *fakeNCCAPI) PatchSpoke(_ context.Context, name string, spoke *networkconnectivity.Spoke, mask string) (*networkconnectivity.GoogleLongrunningOperation, error) {
	f.patchCalls = append(f.patchCalls, patchSpokeCall{name: name, spoke: spoke, mask: mask})
	return &networkconnectivity.GoogleLongrunningOperation{Name: "op"}, nil
}

func (f *fakeNCCAPI) DeleteSpoke(_ context.Context, name string) (*networkconnectivity.GoogleLongrunningOperation, error) {
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	f.deleted = append(f.deleted, name)
	return &networkconnectivity.GoogleLongrunningOperation{Name: "op"}, nil
}

func (f *fakeNCCAPI) ListSpokes(_ context.Context, _, pageToken string) (*networkconnectivity.ListSpokesResponse, error) {
	idx := 0
	if pageToken != "" {
		idx, _ = strconv.Atoi(pageToken)
	}
	resp := &networkconnectivity.ListSpokesResponse{Spokes: f.pages[idx]}
	if idx+1 < len(f.pages) {
		resp.NextPageToken = strconv.Itoa(idx + 1)
	}
	return resp, nil
}

func (f *fakeNCCAPI) WaitLRO(context.Context, *networkconnectivity.GoogleLongrunningOperation) error {
	return nil
}

func testNCCClient(api nccAPI) *nccClient {
	return &nccClient{api: api, project: "proj", region: "us-east1"}
}

func TestReconcileSpoke_CreatesWhenAbsent(t *testing.T) {
	api := &fakeNCCAPI{getErr: &googleapi.Error{Code: 404}}
	c := testNCCClient(api)

	nodes := []RouterNode{routerNode("worker-a", "10.0.1.4")}
	changed, err := c.ReconcileSpoke(context.Background(), "cluster-bgp-spoke-0", "cluster-hub", nodes, true)
	if err != nil {
		t.Fatalf("ReconcileSpoke: %v", err)
	}
	if !changed {
		t.Fatalf("reported no change when a spoke had to be created")
	}
	if len(api.createCalls) != 1 {
		t.Fatalf("sent %d creates, want 1", len(api.createCalls))
	}
	call := api.createCalls[0]
	if call.spokeID != "cluster-bgp-spoke-0" {
		t.Errorf("spoke id = %q, want cluster-bgp-spoke-0", call.spokeID)
	}
	if want := hubPath("proj", "cluster-hub"); call.spoke.Hub != want {
		t.Errorf("hub = %q, want %q", call.spoke.Hub, want)
	}
	linked := call.spoke.LinkedRouterApplianceInstances
	if linked == nil || !linked.SiteToSiteDataTransfer {
		t.Fatalf("site-to-site data transfer was not carried into the create")
	}
	if len(linked.Instances) != 1 || linked.Instances[0].VirtualMachine != routerNode("worker-a", "10.0.1.4").SelfLink {
		t.Errorf("appliance instances = %v, want one for worker-a", linked.Instances)
	}
}

func TestReconcileSpoke_NoPatchWhenInstancesReordered(t *testing.T) {
	api := &fakeNCCAPI{spoke: spokeWith(true,
		appliance("worker-b", "10.0.1.5"),
		appliance("worker-a", "10.0.1.4"),
	)}
	c := testNCCClient(api)

	nodes := []RouterNode{
		routerNode("worker-a", "10.0.1.4"),
		routerNode("worker-b", "10.0.1.5"),
	}
	changed, err := c.ReconcileSpoke(context.Background(), "cluster-bgp-spoke-0", "cluster-hub", nodes, true)
	if err != nil {
		t.Fatalf("ReconcileSpoke: %v", err)
	}
	if changed {
		t.Errorf("reported a change for a spoke whose instances differ only in order")
	}
	if len(api.patchCalls) != 0 {
		t.Errorf("patched a spoke that already matched but for instance order")
	}
}

func TestDeleteSpoke_ToleratesAlreadyGone(t *testing.T) {
	api := &fakeNCCAPI{deleteErr: &googleapi.Error{Code: 404}}
	c := testNCCClient(api)

	deleted, err := c.DeleteSpoke(context.Background(), "cluster-bgp-spoke-0")
	if err != nil {
		t.Errorf("a spoke that is already gone must not fail cleanup: %v", err)
	}
	if deleted {
		t.Errorf("reported a delete for a spoke that was already gone")
	}
}

func TestNCCOpDone(t *testing.T) {
	if done, err := nccOpDone(&networkconnectivity.GoogleLongrunningOperation{Done: false}); done || err != nil {
		t.Errorf("nccOpDone(not done) = (%v, %v), want (false, nil)", done, err)
	}
	if done, err := nccOpDone(&networkconnectivity.GoogleLongrunningOperation{Done: true}); !done || err != nil {
		t.Errorf("nccOpDone(done) = (%v, %v), want (true, nil)", done, err)
	}
	done, err := nccOpDone(&networkconnectivity.GoogleLongrunningOperation{
		Done:  true,
		Error: &networkconnectivity.GoogleRpcStatus{Code: 7, Message: "permission denied"},
	})
	if !done || err == nil {
		t.Fatalf("nccOpDone(done with error) = (%v, %v), want (true, non-nil)", done, err)
	}
	if !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("error %q does not carry the operation's message", err)
	}
}

func TestListSpokesByPrefix_PaginatesAndFilters(t *testing.T) {
	hub := hubPath("proj", "cluster-hub")
	other := hubPath("proj", "other-hub")
	sp := func(id, h string) *networkconnectivity.Spoke {
		return &networkconnectivity.Spoke{
			Name: "projects/proj/locations/us-east1/spokes/" + id,
			Hub:  h,
		}
	}
	api := &fakeNCCAPI{pages: [][]*networkconnectivity.Spoke{
		{
			sp("cluster-bgp-spoke-0", hub),
			sp("cluster-bgp-spoke-x", hub), // non-numeric suffix, not ours
		},
		{
			sp("cluster-bgp-spoke-1", hub),
			sp("cluster-bgp-spoke-2", other), // another hub
			sp("unrelated-9", hub),           // wrong prefix
		},
	}}
	c := testNCCClient(api)

	ids, err := c.ListSpokesByPrefix(context.Background(), "cluster-hub", "cluster-bgp-spoke")
	if err != nil {
		t.Fatalf("ListSpokesByPrefix: %v", err)
	}
	want := []string{"cluster-bgp-spoke-0", "cluster-bgp-spoke-1"}
	if len(ids) != len(want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	for i, id := range want {
		if ids[i] != id {
			t.Errorf("id %d = %q, want %q", i, ids[i], id)
		}
	}
}
