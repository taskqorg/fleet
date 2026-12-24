package contract

// ProjectPolicy: the check reports a setting of the project's repository, not a state of the host that read it. It is
// reported once per project and never makes a host unready.
func (c ReadinessCheck) ProjectPolicy() bool { return c.Check == "forge-pipeline" }
