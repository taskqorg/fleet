package contract

import "slices"

// ProjectPolicy: the check reports a setting of the project's repository, not a state of the host that read it. It is
// reported once per project and never makes a host unready.
func (c ReadinessCheck) ProjectPolicy() bool { return c.Check == "forge-pipeline" }

const (
	CheckFetched = "fetched" // an ok remote check: the repository was fetched into the checkout, not only listed
	CheckStarted = "started" // an ok browser tool check: the browser was started, not only its files found
)

// HostPasses: every check of the host itself is ok. The push dry run is read by the project's readiness alone: it
// holds no work.
func (r Readiness) HostPasses() bool {
	return !slices.ContainsFunc(r.Checks, func(c ReadinessCheck) bool {
		return c.Status != CheckStatusOk && !c.ProjectPolicy() && c.Check != "push"
	})
}
