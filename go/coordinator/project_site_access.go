package main

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"fleet/contract"
)

// Site access authors intent. The private grant independently approves the target and its role bindings.
func parseAgentSiteAccess(raw json.RawMessage, roles rawObject) (*contract.AgentSiteAccess, error) {
	bad := func(field string) error { return fail(400, "Invalid agentSiteAccess "+field) }
	if jsonKind(raw) != '{' || hasNullSiteFields(raw) {
		return nil, bad("setting")
	}
	config, err := decodeValid[contract.AgentSiteAccess](raw, true)
	if err != nil {
		return nil, err
	}
	if config.Mode == contract.AgentSiteAccessModeNotAWebApp {
		if len(config.Targets) != 0 || config.DefaultTargetId != nil {
			return nil, bad("non-web targets")
		}
		return config, nil
	}

	ids := map[string]bool{}
	for _, t := range config.Targets {
		if !idPattern.MatchString(t.Id) || ids[t.Id] {
			return nil, bad("target id")
		}
		ids[t.Id] = true
		if !contract.ValidHTTPSBrowserOrigin(t.Origin) {
			return nil, bad("target origin")
		}
		if len(t.Roles) == 0 {
			return nil, bad("target roles")
		}
		distinct := map[string]bool{}
		for _, role := range t.Roles {
			if !idPattern.MatchString(role) || distinct[role] || !idPattern.MatchString(rawText(roles[role])) {
				return nil, bad("target roles")
			}
			distinct[role] = true
		}
		if !validSiteProbe(t) {
			return nil, bad("probe or expected identity")
		}
	}
	if config.DefaultTargetId != nil && !ids[*config.DefaultTargetId] {
		return nil, bad("default target")
	}
	return config, nil
}

func hasNullSiteFields(raw json.RawMessage) bool {
	switch jsonKind(raw) {
	case '{':
		for _, val := range recOf(raw) {
			if hasNullSiteFields(val) {
				return true
			}
		}
	case '[':
		return slices.ContainsFunc(jsonList(raw), hasNullSiteFields)
	case 'n':
		return true
	}
	return false
}

func validSiteProbe(t contract.AgentSiteTarget) bool {
	p := t.Probe
	if !strings.HasPrefix(p.Path, "/") || strings.HasPrefix(p.Path, "//") ||
		strings.ContainsAny(p.Path, "\\?#") || strings.ContainsFunc(p.Path, unicode.IsSpace) {
		return false
	}
	u, err := url.ParseRequestURI(p.Path)
	if err != nil || u.Host != "" || strings.HasPrefix(u.Path, "//") ||
		strings.ContainsAny(u.Path, "\\") || strings.ContainsFunc(u.Path, unicode.IsControl) {
		return false
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	if p.ExpectedStatus < 200 || p.ExpectedStatus > 599 {
		return false
	}
	if t.AuthKind == contract.AgentSiteAuthKindNone {
		return t.ExpectedIdentity == nil && p.IdentityField == nil
	}
	return p.Method != contract.AgentSiteProbeMethodHEAD &&
		strings.TrimSpace(deref(t.ExpectedIdentity)) != "" && strings.TrimSpace(deref(p.IdentityField)) != "" &&
		!strings.ContainsFunc(deref(t.ExpectedIdentity)+deref(p.IdentityField), unicode.IsControl)
}

// selectSiteTarget shares selection rules between the mediator and the current-run projection.
// Read-only execution access cannot select an operator principal, except an explicit request for the
// screenshot-opted target (captureTarget). A declared default applies only when eligible.
func selectSiteTarget(config *contract.AgentSiteAccess, roles rawObject, projectID, role, profile, access, targetID string) (*contract.AgentSiteTarget, string) {
	if targetID != "" {
		return selectRequestedSiteTarget(config, roles, projectID, role, profile, access, targetID)
	}
	if config == nil {
		return nil, "applicability_unknown"
	}
	if config.Mode == contract.AgentSiteAccessModeNotAWebApp {
		return nil, "not_a_web_app"
	}
	if len(config.Targets) == 0 {
		return nil, "target_missing"
	}
	if role == "" || profile == "" || rawText(roles[role]) != profile {
		return nil, "role_not_eligible"
	}
	eligible := make([]*contract.AgentSiteTarget, 0, len(config.Targets))
	for i := range config.Targets {
		target := &config.Targets[i]
		if slices.Contains(target.Roles, role) && !explicitSessionSiteTarget(projectID, *target) &&
			(target.Scope == contract.AgentSiteAccessScopeVerifyReadOnly || access == "write") {
			eligible = append(eligible, target)
		}
	}
	for _, t := range eligible {
		if t.Id == deref(config.DefaultTargetId) {
			return t, ""
		}
	}
	if len(eligible) == 0 {
		return nil, "role_or_scope_not_eligible"
	}
	if len(eligible) != 1 {
		return nil, "target_selection_required"
	}
	return eligible[0], ""
}

// selectRequestedSiteTarget checks an explicit siteTargetId in the contract order: declared, role bound, scope.
func selectRequestedSiteTarget(config *contract.AgentSiteAccess, roles rawObject, projectID, role, profile, access, targetID string) (*contract.AgentSiteTarget, string) {
	var target *contract.AgentSiteTarget
	if config != nil && config.Mode == contract.AgentSiteAccessModeWeb {
		for i := range config.Targets {
			if config.Targets[i].Id == targetID {
				target = &config.Targets[i]
			}
		}
	}
	if target == nil {
		return nil, "target_not_declared"
	}
	if role == "" || profile == "" || rawText(roles[role]) != profile || !slices.Contains(target.Roles, role) {
		return nil, "role_not_bound_to_target"
	}
	if target.Scope != contract.AgentSiteAccessScopeVerifyReadOnly && access != "write" && !captureTarget(projectID, *target) {
		return nil, "scope_not_eligible"
	}
	return target, ""
}

// captureTarget is the screenshot opt-in of owner decision 1B (T-FLT-1110): only the exact
// cs dev-next target at its opted-in origin. Only an explicit request reaches it.
func captureTarget(projectID string, target contract.AgentSiteTarget) bool {
	return projectID == contract.CyprusBrowserProject && contract.SiteCaptureTarget(projectID, target.Id, target.Origin)
}

func explicitSessionSiteTarget(projectID string, target contract.AgentSiteTarget) bool {
	return isTrue(target.ExplicitSessionOnly) || captureTarget(projectID, target) || fleetCaptureSite(projectID, target)
}

// sessionSiteAccess adds the built-in Fleet target for explicit selection only.
func (p siteAccessProject) sessionSiteAccess(projectID, targetID, role string) *contract.AgentSiteAccess {
	if p.Config != nil || !contract.FleetProductionCaptureTarget(projectID, targetID, contract.ProductionBrowserOrigin) ||
		legacySiteRetired(secretDir(), projectID) {
		return p.Config
	}
	probe := fleetSiteProbe()
	return &contract.AgentSiteAccess{Mode: contract.AgentSiteAccessModeWeb, Targets: []contract.AgentSiteTarget{{
		Id: targetID, Origin: contract.ProductionBrowserOrigin, Roles: []string{role},
		AuthKind: contract.AgentSiteAuthKindCloudflareAccess, Scope: contract.AgentSiteAccessScopeVerifyReadOnly,
		ExpectedIdentity: probe.ExpectedIdentity, Probe: contract.AgentSiteProbe{
			Path: probe.Path, Method: contract.AgentSiteProbeMethod(probe.Method), ExpectedStatus: *probe.Status, IdentityField: probe.IdentityField,
		},
	}}}
}

func fleetCaptureSession(taskID, access string, branch bool, p *Person) bool {
	// The existing site-agents principal can see the whole Fleet installation.
	return taskID != "" && access == "read" && !branch && p != nil && fullAccess(p) && !isViewer(p)
}

func fleetCaptureSite(projectID string, target contract.AgentSiteTarget) bool {
	return contract.FleetProductionCaptureTarget(projectID, target.Id, target.Origin) &&
		target.Scope == contract.AgentSiteAccessScopeVerifyReadOnly &&
		target.AuthKind == contract.AgentSiteAuthKindCloudflareAccess &&
		deref(target.ExpectedIdentity) == contract.ProductionBrowserIdentity
}

// siteTargetReasonText explains the refusal of an explicit siteTargetId, not only its code.
func siteTargetReasonText(reason string) string {
	switch reason {
	case "target_not_declared":
		return reason + " (the project declares no site target with this id)"
	case "role_not_bound_to_target":
		return reason + " (the target does not list the session role, or the role is not mapped to the session profile)"
	case "scope_not_eligible":
		return reason + " (read-only sessions select only verify_read_only targets: start with write access or ask for a verify_read_only target)"
	}
	return reason
}
