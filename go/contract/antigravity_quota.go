package contract

import "strings"

const (
	AntigravityGeminiGroup          = "gemini-models"
	AntigravityClaudeGPTGroup       = "claude-and-gpt-models"
	AntigravityQuotaStop            = "provider quota reached"
	AntigravityLegacySandboxFailure = "previous sandbox proof predates quota checking"
)

// AntigravityQuotaGroup maps a native model to its provider quota group.
func AntigravityQuotaGroup(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	switch {
	case model == "", model == "unknown", model == "default":
		return ""
	case strings.HasPrefix(model, "gemini-"):
		return AntigravityGeminiGroup
	default:
		return AntigravityClaudeGPTGroup
	}
}
