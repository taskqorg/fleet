package contract

import (
	"slices"
	"strings"
)

// ProjectPolicy: the check reports a setting of the project's repository, not a state of the host that read it. It is
// reported once per project and never makes a host unready.
func (c ReadinessCheck) ProjectPolicy() bool { return c.Check == CheckForgePipeline }

// CheckPush: the push dry run of one repository from a host's checkout.
const CheckPush = "push"

const (
	CheckForgePipeline = "forge-pipeline"
	CheckForgeHygiene  = "forge-hygiene"
	CheckHostCleanup   = "host-cleanup"
)

// ReadinessCheckWorkerScope reports available worker isolation controls.
const ReadinessCheckWorkerScope = "worker-scope"

// ForgeRepositoryVisible ends the reason of a merge check whose repository the publishing API shows.
const ForgeRepositoryVisible = ", repository visible to publishing API"

// RulesUnread: a merge check that saw the repository but could not read its branch rules. It is noted and refuses nothing.
func (c ReadinessCheck) RulesUnread() bool {
	return c.Check == "forge-merge" && c.Status == CheckStatusUnknown && c.Reason != nil && strings.HasSuffix(*c.Reason, ForgeRepositoryVisible)
}

// ReportOnly: the check is read by the project's readiness answer alone: it never makes a host unready or a route down.
func (c ReadinessCheck) ReportOnly() bool {
	return c.ProjectPolicy() || c.Check == CheckPush || c.Check == CheckForgeHygiene || c.Check == CheckHostCleanup || c.RulesUnread()
}

// GitNetworkFailure: git's stderr says it got no answer, not a refusal.
func GitNetworkFailure(stderr string) bool {
	e := strings.ToLower(stderr)
	return slices.ContainsFunc([]string{"could not resolve host", "network is unreachable", "connection timed out", "connection refused",
		"operation timed out", "temporary failure in name resolution", "failed to connect to", "connection reset",
		"connection closed by", "returned error: 429", "returned error: 5"}, func(sign string) bool { return strings.Contains(e, sign) })
}

// CheckFetched: an ok remote check that fetched into the checkout, not only listed the remote.
const CheckFetched = "fetched"

// CheckStarted: an ok browser tool check that started the browser, not only found its files.
const CheckStarted = "started"

// HostPasses: every check of the host itself is ok.
func (r Readiness) HostPasses() bool {
	return !slices.ContainsFunc(r.Checks, func(c ReadinessCheck) bool { return c.Status != CheckStatusOk && !c.ReportOnly() })
}

// A route test (docs/designs/fleet-route-health.md) is a readiness host job whose payload holds RouteTestPayload: the
// host also runs a real fetch and adds and removes a worktree, and reports them as these two checks.
const (
	RouteTestPayload   = "routeTest"
	RouteCheckFetch    = "route-fetch"
	RouteCheckWorktree = "route-worktree"
	RouteFetchFailed   = "fetch-failed" // optionally followed by ": " and a redacted diagnostic
)

// A failed read that no key of the host repairs starts with one of these codes.
const (
	GitReadRefused = "git-read-refused" // Fleet or GitHub refused it: every host gets the same answer
	GitReadBlocked = "git-read-blocked" // something before Fleet, such as the sign-in of its public address, answered in its place
	CheckoutLayout = "checkout-layout"  // the checkout borrows the objects of another clone, keeps its refs as a reftable, has a link for its objects or refs, or names another repository
)

// CheckoutLayoutStep says how to repair a CheckoutLayout.
const CheckoutLayoutStep = "Replace the project's checkout on the host with a full clone of its own: it borrows objects of another clone (objects/info/alternates), keeps its refs as a reftable, has a link in place of a folder of its objects or refs, or names another repository as its origin. When only the address of origin is wrong, correct it in the checkout or in the project's settings instead"

// RouteTest: Repair asks for the one safe repair (prune) before the test.
type RouteTest struct {
	Repair bool `json:"repair,omitempty"`
}
