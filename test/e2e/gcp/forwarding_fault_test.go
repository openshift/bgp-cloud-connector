package gcp_e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"google.golang.org/api/googleapi"
)

// Everything in this file exists to place and lift the forwarding fault;
// the specs in gcp_e2e_test.go decide when.

// Shared by every run in the project and never deleted: a deleted custom
// role keeps its id and its place in the project's limit of 300.
const forwardingFaultRoleID = "bgpCloudConnectorE2EFault"

// forwardingFault moves the operator's service account to a copy of its
// role without compute.instances.update: instance reads still work, the
// repair's update is refused.
type forwardingFault struct {
	member    string
	role      string
	faultRole string
}

// newForwardingFault binds nothing; attach does that.
func newForwardingFault(ctx context.Context, operator string) (*forwardingFault, error) {
	role, err := operatorProjectRole(ctx, operator)
	if err != nil {
		return nil, err
	}
	permissions, err := rolePermissions(ctx, role)
	if err != nil {
		return nil, err
	}
	const instanceUpdate = "compute.instances.update"
	if !slices.Contains(permissions, instanceUpdate) {
		return nil, fmt.Errorf("role %s holds no %s, so moving off it would refuse nothing", role, instanceUpdate)
	}
	faultRole, err := ensureForwardingFaultRole(ctx, removeString(permissions, instanceUpdate))
	if err != nil {
		return nil, err
	}
	return &forwardingFault{
		member:    "serviceAccount:" + operator,
		role:      role,
		faultRole: faultRole,
	}, nil
}

// attach is idempotent, so a spec can re-arm it every poll.
func (f *forwardingFault) attach(ctx context.Context) error {
	return rewriteProjectPolicy(ctx, func(policy *projectPolicy) (bool, error) {
		changed := false
		for i := len(policy.Bindings) - 1; i >= 0; i-- {
			binding := policy.Bindings[i]
			if binding.Role == f.role && slices.Contains(binding.Members, f.member) {
				if len(binding.Condition) > 0 {
					// The grant changed shape since newForwardingFault
					// read it; removing it would let detach restore it
					// unconditionally, broader than it was.
					return false, fmt.Errorf("the grant of %s to %s became conditional; "+
						"the fault restores grants unconditionally and would broaden it",
						f.role, f.member)
				}
				policy.removeMember(i, f.member)
				changed = true
			}
		}
		if !policy.bound(f.faultRole, f.member) {
			policy.addMember(f.faultRole, f.member)
			changed = true
		}
		return changed, nil
	})
}

// detach is idempotent, and safe whatever attach and the credential
// operator between them left in place.
func (f *forwardingFault) detach(ctx context.Context) error {
	return rewriteProjectPolicy(ctx, func(policy *projectPolicy) (bool, error) {
		changed := false
		for i := len(policy.Bindings) - 1; i >= 0; i-- {
			binding := policy.Bindings[i]
			if binding.Role == f.faultRole && slices.Contains(binding.Members, f.member) {
				policy.removeMember(i, f.member)
				changed = true
			}
		}
		// A grant that became conditional since setup is left as it is:
		// restoring it unconditionally would broaden it.
		if !policy.bound(f.role, f.member) && !policy.conditionallyBound(f.role, f.member) {
			policy.addMember(f.role, f.member)
			changed = true
		}
		return changed, nil
	})
}

func operatorProjectRole(ctx context.Context, operator string) (string, error) {
	policy, err := getProjectPolicy(ctx)
	if err != nil {
		return "", err
	}
	member := "serviceAccount:" + operator
	roles := make([]string, 0, len(policy.Bindings))
	conditional := make([]string, 0, len(policy.Bindings))
	for _, binding := range policy.Bindings {
		if !slices.Contains(binding.Members, member) {
			continue
		}
		if len(binding.Condition) > 0 {
			conditional = append(conditional, binding.Role)
			continue
		}
		roles = append(roles, binding.Role)
	}
	// detach restores grants unconditionally, so a conditional one would
	// come back broader than it left.
	if len(conditional) > 0 {
		return "", fmt.Errorf("the operator's service account holds a conditional grant (%s); "+
			"the fault restores grants unconditionally and would broaden them",
			strings.Join(conditional, ", "))
	}
	switch len(roles) {
	case 1:
		return roles[0], nil
	case 0:
		return "", errors.New("the operator's service account has no project role binding")
	default:
		return "", fmt.Errorf("the operator's service account has %d project role bindings (%s); the fault expects one",
			len(roles), strings.Join(roles, ", "))
	}
}

func ensureForwardingFaultRole(ctx context.Context, permissions []string) (string, error) {
	name := "projects/" + bgpConfig.Spec.GCP.Project + "/roles/" + forwardingFaultRoleID
	spec := &gcpRole{
		Title:               "BGP cloud connector E2E forwarding fault",
		Description:         "The operator's role without compute.instances.update; bound only while E2E-GCP-08 runs.",
		IncludedPermissions: permissions,
		Stage:               "GA",
	}

	found := &gcpRole{}
	err := callGoogleAPI(ctx, http.MethodGet, iamAPI+name, nil, found)
	if err == nil && found.Deleted {
		// The id cannot be created again until GCP has purged the role.
		err = callGoogleAPI(ctx, http.MethodPost, iamAPI+name+":undelete", map[string]any{}, found)
	}
	if err != nil {
		var apiErr *googleapi.Error
		if !errors.As(err, &apiErr) || apiErr.Code != http.StatusNotFound {
			return "", err
		}
		created := &gcpRole{}
		body := map[string]any{"roleId": forwardingFaultRoleID, "role": spec}
		err = callGoogleAPI(ctx, http.MethodPost, iamAPI+"projects/"+bgpConfig.Spec.GCP.Project+"/roles", body, created)
		if err == nil {
			return created.Name, nil
		}
		var createErr *googleapi.Error
		if !errors.As(err, &createErr) || createErr.Code != http.StatusConflict {
			return "", err
		}
		// A soft-deleted role answers no read but keeps its id.
		if err := callGoogleAPI(ctx, http.MethodPost, iamAPI+name+":undelete", map[string]any{}, found); err != nil {
			return "", err
		}
	} else {
		held, wanted := slices.Clone(found.IncludedPermissions), slices.Clone(permissions)
		slices.Sort(held)
		slices.Sort(wanted)
		if slices.Equal(held, wanted) {
			return found.Name, nil
		}
	}

	patchSpec := *spec
	patchSpec.Name = name
	patched := &gcpRole{}
	url := iamAPI + name + "?updateMask=includedPermissions"
	if err := callGoogleAPI(ctx, http.MethodPatch, url, &patchSpec, patched); err != nil {
		return "", err
	}
	return patched.Name, nil
}

type gcpRole struct {
	Name                string   `json:"name"`
	Title               string   `json:"title"`
	Description         string   `json:"description,omitempty"`
	IncludedPermissions []string `json:"includedPermissions"`
	Stage               string   `json:"stage,omitempty"`
	Deleted             bool     `json:"deleted,omitempty"`
}

func rolePermissions(ctx context.Context, role string) ([]string, error) {
	found := &gcpRole{}
	if err := callGoogleAPI(ctx, http.MethodGet, iamAPI+role, nil, found); err != nil {
		return nil, err
	}
	return found.IncludedPermissions, nil
}

// projectPolicy is read whole and written whole: setIamPolicy replaces
// every binding, so writing back less than was read takes permissions
// away from principals this suite never heard of.
type projectPolicy struct {
	Version      int               `json:"version,omitempty"`
	Bindings     []policyBinding   `json:"bindings,omitempty"`
	AuditConfigs []json.RawMessage `json:"auditConfigs,omitempty"`
	Etag         string            `json:"etag,omitempty"`
}

// policyBinding carries its condition rather than understanding it.
type policyBinding struct {
	Role      string          `json:"role"`
	Members   []string        `json:"members"`
	Condition json.RawMessage `json:"condition,omitempty"`
}

// conditionallyBound says whether member is held by role's conditional
// binding: a grant to leave alone rather than replace.
func (p *projectPolicy) conditionallyBound(role, member string) bool {
	for _, binding := range p.Bindings {
		if binding.Role == role && len(binding.Condition) > 0 && slices.Contains(binding.Members, member) {
			return true
		}
	}
	return false
}

// bound says whether member is held by role's unconditional binding.
func (p *projectPolicy) bound(role, member string) bool {
	for _, binding := range p.Bindings {
		if binding.Role == role && len(binding.Condition) == 0 && slices.Contains(binding.Members, member) {
			return true
		}
	}
	return false
}

func (p *projectPolicy) addMember(role, member string) {
	for i := range p.Bindings {
		binding := &p.Bindings[i]
		if binding.Role == role && len(binding.Condition) == 0 {
			if !slices.Contains(binding.Members, member) {
				binding.Members = append(binding.Members, member)
			}
			return
		}
	}
	p.Bindings = append(p.Bindings, policyBinding{Role: role, Members: []string{member}})
}

func (p *projectPolicy) removeMember(i int, member string) {
	binding := &p.Bindings[i]
	if len(binding.Members) == 1 {
		p.Bindings = slices.Delete(p.Bindings, i, i+1)
		return
	}
	binding.Members = slices.DeleteFunc(binding.Members, func(m string) bool { return m == member })
}

// rewriteProjectPolicy retries on etag conflict: the policy is shared,
// and IAM refuses a write from a stale read.
func rewriteProjectPolicy(ctx context.Context, change func(*projectPolicy) (bool, error)) error {
	for attempt := 1; attempt <= 4; attempt++ {
		policy, err := getProjectPolicy(ctx)
		if err != nil {
			return err
		}
		changed, err := change(policy)
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}
		err = setProjectPolicy(ctx, policy)
		var apiErr *googleapi.Error
		if errors.As(err, &apiErr) && apiErr.Code == http.StatusConflict && attempt < 4 {
			continue
		}
		return err
	}
	return errors.New("the project's IAM policy changed under the fault four times running")
}

func getProjectPolicy(ctx context.Context) (*projectPolicy, error) {
	policy := &projectPolicy{}
	// Version 3, without which conditional bindings come back flattened
	// into _withcond_ role names.
	err := callGoogleAPI(ctx, http.MethodPost,
		crmAPI+"projects/"+bgpConfig.Spec.GCP.Project+":getIamPolicy",
		map[string]any{"options": map[string]any{"requestedPolicyVersion": 3}}, policy)
	if err != nil {
		return nil, err
	}
	return policy, nil
}

func setProjectPolicy(ctx context.Context, policy *projectPolicy) error {
	policy.preparedForWrite()
	return callGoogleAPI(ctx, http.MethodPost,
		crmAPI+"projects/"+bgpConfig.Spec.GCP.Project+":setIamPolicy", map[string]any{"policy": policy}, &projectPolicy{})
}

// preparedForWrite raises the version to 3 when a binding has a
// condition; a version-1 write would drop it.
func (p *projectPolicy) preparedForWrite() {
	for _, binding := range p.Bindings {
		if len(binding.Condition) > 0 {
			p.Version = 3
			return
		}
	}
}

// Variables so a test can point them at a fake.
var (
	iamAPI = "https://iam.googleapis.com/v1/"
	crmAPI = "https://cloudresourcemanager.googleapis.com/v1/"
)

func callGoogleAPI(ctx context.Context, method, url string, body, result any) error {
	var requestBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		requestBody = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, requestBody)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := googleHTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := googleapi.CheckResponse(resp); err != nil {
		return err
	}
	return json.NewDecoder(resp.Body).Decode(result)
}

func removeString(from []string, want string) []string {
	return slices.DeleteFunc(slices.Clone(from), func(s string) bool { return s == want })
}
