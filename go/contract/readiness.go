package contract

import "slices"

// ProjectPolicy: the check reports a setting of the project's repository, not a state of the host that read it. It is
// reported once per project and never makes a host unready.
func (c ReadinessCheck) ProjectPolicy() bool { return c.Check == "forge-pipeline" }

// HoldsNoWork: a project setting, or the push dry run, which the project's readiness alone reads.
func (c ReadinessCheck) HoldsNoWork() bool { return c.ProjectPolicy() || c.Check == "push" }

const (
	CheckFetched = "fetched" // an ok remote check: the repository was fetched into the checkout, not only listed
	CheckStarted = "started" // an ok browser tool check: the browser was started, not only its files found
)

// HostPasses: every check of the host itself that can hold work is ok.
func (r Readiness) HostPasses() bool {
	return !slices.ContainsFunc(r.Checks, func(c ReadinessCheck) bool {
		return c.Status != CheckStatusOk && !c.HoldsNoWork()
	})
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
