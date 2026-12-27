package contract

import "strings"

const (
	AntigravityGeminiGroup          = "gemini-models"
	AntigravityClaudeGPTGroup       = "claude-and-gpt-models"
	AntigravityQuotaStop            = "provider quota reached"
	AntigravityLegacySandboxFailure = "previous sandbox proof predates quota checking"
	AntigravityLegacySandboxPrefix  = AntigravityLegacySandboxFailure + " | "
)

// HasLegacyFailure recognizes the old proof invalidation marker, with or without a newer diagnostic.
func (p *AntigravitySandboxProbe) HasLegacyFailure() bool {
	if !p.Unknown() || p.Detail == nil {
		return false
	}
	return *p.Detail == AntigravityLegacySandboxFailure || strings.HasPrefix(*p.Detail, AntigravityLegacySandboxPrefix)
}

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
