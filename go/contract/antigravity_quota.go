package contract

import "strings"

const (
	AntigravityGeminiGroup          = "gemini-models"
	AntigravityClaudeGPTGroup       = "claude-and-gpt-models"
	AntigravityQuotaStop            = "provider quota reached"
	AntigravityLegacySandboxFailure = "previous sandbox proof predates quota checking"
)

// AntigravityQuotaGroup maps a native model to its provider quota group; "" for a name that tells none (auto, default).
func AntigravityQuotaGroup(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasPrefix(model, "gemini-"):
		return AntigravityGeminiGroup
	case strings.HasPrefix(model, "claude-"), strings.HasPrefix(model, "gpt-"):
		return AntigravityClaudeGPTGroup
	}
	return ""
}
