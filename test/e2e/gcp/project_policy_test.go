package gcp_e2e

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	networkingapi "github.com/openshift/bgp-cloud-connector/api/v1beta1"
)

// The member operations touch only unconditional bindings, and removing
// a member never takes another principal's with it.
func TestPolicyMemberOperations(t *testing.T) {
	policy := &projectPolicy{Bindings: []policyBinding{
		conditionalBinding(t, "roles/one", "serviceAccount:op"),
		unconditionalBinding("roles/one", "serviceAccount:other"),
		unconditionalBinding("roles/fault", "serviceAccount:op"),
	}}

	if policy.bound("roles/one", "serviceAccount:op") {
		t.Error("a conditional binding must not count as bound")
	}

	policy.addMember("roles/one", "serviceAccount:op")
	policy.addMember("roles/one", "serviceAccount:op") // idempotent
	conditional, unconditional := policy.Bindings[0], policy.Bindings[1]
	if len(conditional.Members) != 1 {
		t.Errorf("conditional binding members = %v, want untouched [op]", conditional.Members)
	}
	if len(unconditional.Members) != 2 || unconditional.Members[1] != "serviceAccount:op" {
		t.Errorf("unconditional binding members = %v, want other and op", unconditional.Members)
	}
	if !policy.bound("roles/one", "serviceAccount:op") {
		t.Error("the member must end up unconditionally bound")
	}
	policy.addMember("roles/two", "serviceAccount:op")
	if !policy.bound("roles/two", "serviceAccount:op") {
		t.Error("a binding with no condition must be added for a new role")
	}

	// Removing a sole member drops its binding; removing one of several
	// leaves the rest alone.
	policy.removeMember(2, "serviceAccount:op")
	if len(policy.Bindings) != 3 || policy.Bindings[2].Role != "roles/two" {
		t.Fatalf("bindings = %v, want the fault binding dropped", policy.Bindings)
	}
	policy.removeMember(1, "serviceAccount:op")
	if members := policy.Bindings[1].Members; len(members) != 1 || members[0] != "serviceAccount:other" {
		t.Errorf("roles/one members = %v, want only other", members)
	}
}

// The read must ask for version 3 and the write must carry an unrelated
// conditional binding and the etag back unchanged.
func TestProjectPolicyRoundTripPreservesConditions(t *testing.T) {
	const conditionalExpression = `request.time < timestamp("2027-01-01T00:00:00Z")`
	served := `{
		"version": 3,
		"etag": "etag-7",
		"bindings": [
			{"role": "roles/one", "members": ["serviceAccount:someone-else"]},
			{"role": "roles/conditional", "members": ["serviceAccount:cond-user"],
			 "condition": {"title": "office hours", "expression": "request.time < timestamp(\"2027-01-01T00:00:00Z\")"}}
		]
	}`
	var getBody, setBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":getIamPolicy"):
			var err error
			if getBody, err = io.ReadAll(r.Body); err != nil {
				t.Errorf("reading the get: %v", err)
			}
			_, _ = w.Write([]byte(served))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":setIamPolicy"):
			var err error
			if setBody, err = io.ReadAll(r.Body); err != nil {
				t.Errorf("reading the set: %v", err)
			}
			_, _ = w.Write([]byte(served))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	// The suite's globals, borrowed and restored.
	httpClient, config, crm := googleHTTP, bgpConfig, crmAPI
	googleHTTP, bgpConfig, crmAPI = srv.Client(),
		&networkingapi.BGPCloudConfiguration{Spec: networkingapi.BGPCloudConfigurationSpec{
			GCP: &networkingapi.GCPConfig{Project: "proj"},
		}}, srv.URL+"/"
	t.Cleanup(func() { googleHTTP, bgpConfig, crmAPI = httpClient, config, crm })

	err := rewriteProjectPolicy(context.Background(), func(policy *projectPolicy) (bool, error) {
		policy.addMember("roles/one", "serviceAccount:op")
		return true, nil
	})
	if err != nil {
		t.Fatalf("rewriteProjectPolicy: %v", err)
	}

	var getRequest struct {
		Options struct {
			RequestedPolicyVersion int `json:"requestedPolicyVersion"`
		} `json:"options"`
	}
	if err := json.Unmarshal(getBody, &getRequest); err != nil {
		t.Fatalf("decoding the get %s: %v", getBody, err)
	}
	if getRequest.Options.RequestedPolicyVersion != 3 {
		t.Errorf("the read requested policy version %d, want 3: a version-1 read flattens conditions away",
			getRequest.Options.RequestedPolicyVersion)
	}

	var setRequest struct {
		Policy projectPolicy `json:"policy"`
	}
	if err := json.Unmarshal(setBody, &setRequest); err != nil {
		t.Fatalf("decoding the set %s: %v", setBody, err)
	}
	if setRequest.Policy.Etag != "etag-7" {
		t.Errorf("the write carried etag %q, want the read's", setRequest.Policy.Etag)
	}
	if setRequest.Policy.Version != 3 {
		t.Errorf("the write carried version %d, want 3: conditions survive only a version-3 write", setRequest.Policy.Version)
	}
	var conditional *policyBinding
	for i, binding := range setRequest.Policy.Bindings {
		if binding.Role == "roles/conditional" {
			conditional = &setRequest.Policy.Bindings[i]
		}
	}
	if conditional == nil {
		t.Fatalf("the write dropped the conditional binding: %s", setBody)
	}
	var condition struct {
		Expression string `json:"expression"`
	}
	if err := json.Unmarshal(conditional.Condition, &condition); err != nil {
		t.Fatalf("decoding the carried condition %s: %v", conditional.Condition, err)
	}
	if condition.Expression != conditionalExpression {
		t.Errorf("the condition's expression did not survive: %q", condition.Expression)
	}
	if len(conditional.Members) != 1 || conditional.Members[0] != "serviceAccount:cond-user" {
		t.Errorf("the conditional binding's members did not survive: %v", conditional.Members)
	}
}

func unconditionalBinding(role string, members ...string) policyBinding {
	return policyBinding{Role: role, Members: members}
}

func conditionalBinding(t *testing.T, role string, members ...string) policyBinding {
	t.Helper()
	// A condition the fault must carry untouched rather than understand.
	return policyBinding{
		Role:    role,
		Members: members,
		Condition: json.RawMessage(`{
			"expression": "resource.name.startsWith(\"projects/prefix/\")",
			"title": "a condition the fault must not touch"
		}`),
	}
}

// A grant that turned conditional after setup: attach must refuse rather
// than remove it, and detach must leave it alone rather than restore an
// unconditional -- and broader -- copy.
func TestForwardingFaultLeavesConditionalGrantsAlone(t *testing.T) {
	fault := &forwardingFault{
		member:    "serviceAccount:op",
		role:      "roles/one",
		faultRole: "roles/fault",
	}
	served := `{
		"version": 3,
		"etag": "etag-7",
		"bindings": [
			{"role": "roles/one", "members": ["serviceAccount:op"],
			 "condition": {"expression": "true", "title": "appeared after setup"}},
			{"role": "roles/fault", "members": ["serviceAccount:op"]}
		]
	}`
	var sets int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":getIamPolicy"):
			_, _ = w.Write([]byte(served))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":setIamPolicy"):
			sets++
			body, _ := io.ReadAll(r.Body)
			var request struct {
				Policy projectPolicy `json:"policy"`
			}
			if err := json.Unmarshal(body, &request); err != nil {
				t.Errorf("decoding the set %s: %v", body, err)
			}
			for _, binding := range request.Policy.Bindings {
				if binding.Role == fault.role && len(binding.Condition) == 0 &&
					slices.Contains(binding.Members, fault.member) {
					t.Error("detach restored an unconditional grant beside the conditional one")
				}
			}
			_, _ = w.Write([]byte(served))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	httpClient, config, crm := googleHTTP, bgpConfig, crmAPI
	googleHTTP, bgpConfig, crmAPI = srv.Client(),
		&networkingapi.BGPCloudConfiguration{Spec: networkingapi.BGPCloudConfigurationSpec{
			GCP: &networkingapi.GCPConfig{Project: "proj"},
		}}, srv.URL+"/"
	t.Cleanup(func() { googleHTTP, bgpConfig, crmAPI = httpClient, config, crm })

	if err := fault.attach(context.Background()); err == nil {
		t.Error("attach accepted a conditional source grant")
	}
	if err := fault.detach(context.Background()); err != nil {
		t.Fatalf("detach: %v", err)
	}
	if sets != 1 {
		t.Errorf("setIamPolicy called %d times, want 1: only detach writes", sets)
	}
}
