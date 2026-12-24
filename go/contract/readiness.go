package contract

import "slices"

// ProjectPolicy: the check reports a setting of the project's repository, not a state of the host that read it. It is
// reported once per project and never makes a host unready.
func (c ReadinessCheck) ProjectPolicy() bool { return c.Check == "forge-pipeline" }

// HostPasses: every check of the host itself is ok.
func (r Readiness) HostPasses() bool {
	return !slices.ContainsFunc(r.Checks, func(c ReadinessCheck) bool { return c.Status != CheckStatusOk && !c.ProjectPolicy() })
}
