package contract

const TightCleanupMode = "tight-cleanup-t-flt-1683"

// TightCleanupBindings limits the one-time command on both sides of the host protocol.
func TightCleanupBindings(host string) (legacy, keep string) {
	switch host {
	case "pds18-native":
		return "fleet-codex-pds", "fleet-primary-pds18-native"
	case "windows":
		return "fleet-codex-windows", "fleet-primary-windows"
	default:
		return "", ""
	}
}
