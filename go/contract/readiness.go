package contract

import "slices"

// ProjectPolicy: the check reports a setting of the project's repository, not a state of the host that read it. It is
// reported once per project and never makes a host unready.
func (c ReadinessCheck) ProjectPolicy() bool { return c.Check == "forge-pipeline" }

// CheckStarted: an ok browser tool check that started the browser, not only found its files.
const CheckStarted = "started"

// HostPasses: every check of the host itself is ok.
func (r Readiness) HostPasses() bool {
	return !slices.ContainsFunc(r.Checks, func(c ReadinessCheck) bool { return c.Status != CheckStatusOk && !c.ProjectPolicy() })
}

// A route test (docs/designs/fleet-route-health.md) is a readiness host job whose payload holds RouteTestPayload: the
// host also runs a real fetch and adds and removes a worktree, and reports them as these two checks.
const (
	RouteTestPayload   = "routeTest"
	RouteCheckFetch    = "route-fetch"
	RouteCheckWorktree = "route-worktree"
)

// RouteTest: Repair asks for the one safe repair (prune) before the test.
type RouteTest struct {
	Repair bool `json:"repair,omitempty"`
}
