package contract

import "regexp"

const (
	AccountAuthRequired      = "The provider requires sign-in"
	AccountAuthExpired       = "The provider's OAuth session expired"
	AccountAuthRejected      = "The provider rejected authentication (401)"
	AccountSubscriptionEnded = "The provider subscription has ended"
)

var (
	endedSubscription   = regexp.MustCompile(`(?i)\bsubscription (?:has )?(?:ended|expired)\b|\bsubscription_(?:expired|ended|inactive)\b`)
	expiredAccountAuth  = regexp.MustCompile(`(?i)\bexpired oauth (?:session|token)\b|\binvalid_token\b|\binvalid_grant\b|\btoken_expired\b|\brefresh_token_(expired|reused|invalidated)\b|\b(?:oauth (?:session|token)|access token|refresh token) (?:has )?expired\b|\boauth (?:session |token )?has expired\b`)
	requiredAccountAuth = regexp.MustCompile(`(?i)\bauthentication (?:is )?required\b|\bnot (?:logged|signed) in\b|\b(?:login|sign-in) required\b|\bneeds? to (?:log|sign) in\b|\bunauthenticated\b`)
	rejectedAccountAuth = regexp.MustCompile(`(?i)\b401\s+unauthorized\b|\b(?:http(?: status)?|api error|status(?: code)?|error code|unexpected status)[: =]+401\b|\b401\s*\{|\bauthentication_error\b`)
)

// AccountAuthCause classifies vendor CLI error diagnostics and returns only fixed text.
// Callers must supply an error or failure frame, never model output or tool logs.
func AccountAuthCause(diagnostic string) string {
	switch {
	case endedSubscription.MatchString(diagnostic):
		return AccountSubscriptionEnded
	case expiredAccountAuth.MatchString(diagnostic):
		return AccountAuthExpired
	case requiredAccountAuth.MatchString(diagnostic):
		return AccountAuthRequired
	case rejectedAccountAuth.MatchString(diagnostic):
		return AccountAuthRejected
	default:
		return ""
	}
}

func ValidAccountAuthCause(cause string) bool {
	return cause == AccountAuthRequired || cause == AccountAuthExpired || cause == AccountAuthRejected || cause == AccountSubscriptionEnded
}

// HasAccountAuthProbe identifies harnesses with a read-only authenticated vendor request.
func HasAccountAuthProbe(harness string) bool {
	return harness == "codex" || harness == "claude" || harness == "antigravity"
}
