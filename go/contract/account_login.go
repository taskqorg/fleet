package contract

import "time"

// AccountLoginWindow bounds both the CLI's wait and the coordinator's memory-only handoff.
const AccountLoginWindow = 15 * time.Minute

// ValidAccountLoginCode accepts one printable line. In particular, a paste cannot send
// extra lines or terminal control characters to a vendor CLI.
func ValidAccountLoginCode(code string) bool {
	if len(code) == 0 || len(code) >= 4096 {
		return false
	}
	for _, char := range code {
		if char < '!' || char > '~' {
			return false
		}
	}
	return true
}
