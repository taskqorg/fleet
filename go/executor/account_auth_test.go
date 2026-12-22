package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestAccountStatusUsesAuthenticatedVendorProbe(t *testing.T) {
	for _, tc := range []struct {
		name, harness, script, readiness, reason, cause string
	}{
		{"expired RPC", "codex", `printf '%s\n' '{"id":2,"error":{"code":401,"message":"invented sensitive diagnostic"}}'`,
			"unavailable", "auth-expired", contract.AccountAuthRejected},
		{"expired stderr", "codex", `echo 'expired OAuth session (invented sensitive diagnostic)' >&2`,
			"unavailable", "auth-expired", contract.AccountAuthExpired},
		{"transient timeout", "codex", `printf '%s\n' '{"id":2,"error":{"message":"upstream timeout: invented sensitive diagnostic"}}'`,
			"unknown", "auth-failed", ""},
		{"empty response", "codex", `printf '%s\n' '{"id":2,"result":{}}'`,
			"unknown", "auth-failed", ""},
		{"authenticated", "codex", `printf '%s\n' '{"id":2,"result":{"rateLimits":{"primary":null,"secondary":null},"data":[{"id":"fixture-model"}]}}'`,
			"ready", "auth-verified", ""},
		{"authenticated flat limits", "codex", `printf '%s\n' '{"id":2,"result":{"primary":null,"secondary":null}}'`,
			"ready", "auth-verified", ""},
		{"headless sign-in refusal", "antigravity", `[ "$1 $2" = "-p /usage" ] && [ ! -t 0 ] || exit 3
echo 'Authentication required: invented sensitive diagnostic' >&2`,
			"unavailable", "auth-expired", contract.AccountAuthRequired},
		{"authenticated Antigravity", "antigravity", `[ "$1 $2" = "-p /usage" ] || exit 3
printf 'Gemini Models\tWeekly Limit Remaining\t42%%\t2026-12-08T01:00:00Z\n'`, "ready", "auth-verified", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := privateCaptureTestRoot(t)
			path := filepath.Join(dir, "fixture-cli")
			script := "#!/bin/sh\n"
			if tc.harness == "codex" {
				script += "IFS= read -r first\nIFS= read -r second\nIFS= read -r third\n"
			}
			if err := os.WriteFile(path, []byte(script+tc.script+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			// Presence cannot make an expired login healthy. Fleet never interprets these bytes.
			if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte("invented opaque credential bytes"), 0o600); err != nil {
				t.Fatal(err)
			}
			x := registryEntry{Harness: tc.harness, Home: dir, NativeHome: dir, Executable: path, Readiness: "ready"}
			if err := runnable(x); err != nil {
				t.Fatalf("fixture binding is not runnable: %v", err)
			}
			obs := inspectAccountStatus(contract.AccountObservation{}, x)
			if obs.Readiness != tc.readiness || obs.Reason != tc.reason || str0(obs.AuthCause) != tc.cause {
				t.Fatalf("readiness=%q reason=%q cause=%q", obs.Readiness, obs.Reason, str0(obs.AuthCause))
			}
			final := loginObservation(contract.AccountObservation{}, x, contract.AccountLoginPrompt{State: "signed-in"})
			if final.Login.State != "signed-in" || final.Readiness != tc.readiness || final.Reason != tc.reason ||
				strings.Contains(enc(final), "invented sensitive diagnostic") {
				t.Fatalf("login completion did not return a sanitized authenticated observation: %+v", final)
			}
			if tc.harness == "antigravity" && final.NativeLoginObserved != nil {
				t.Fatal("Antigravity login verification must use its authenticated probe without assuming a credential file")
			}
		})
	}
}

// The code relay starts from the vendor prompt and writes a single line to the same process.
// A rejected code must leave a usable diagnostic without recording the pasted value.
func TestAccountLoginPromptAndDiagnostic(t *testing.T) {
	prevGrace := loginLinkGrace
	loginLinkGrace = 50 * time.Millisecond // each fixture prints its whole prompt in one write
	t.Cleanup(func() { loginLinkGrace = prevGrace })
	for _, tc := range []struct {
		name, harness, prompt string
		needsCode             bool
	}{
		{"Antigravity implicit stdin", "antigravity", "https://provider.example.invalid/login", true},
		{"Claude implicit stdin", "claude", "https://provider.example.invalid/login", true},
		{"callback in URL", "codex", "https://provider.example.invalid/oauth-callback", true},
		{"encoded callback URI", "codex", "https://provider.example.invalid/login?redirect_uri=https%3A%2F%2Fexample.invalid%2Foauth-callback", true},
		{"authorization prompt", "codex", "https://provider.example.invalid/login\nEnter the authorization code:", true},
		{"device code", "codex", "https://provider.example.invalid/login\nF1XT-UR30", false},
		{"exit before prompt", "antigravity", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const code = "invented-oauth#code-for-621"
			dir := privateCaptureTestRoot(t)
			path := filepath.Join(dir, "fixture-cli")
			script := "#!/bin/sh\n"
			if tc.prompt != "" {
				script += "printf '%s\\n' '" + tc.prompt + "'\nIFS= read -r code\n"
				if tc.needsCode {
					script += "[ \"$code\" = '" + code + "' ] || exit 3\nprintf 'Read %s\\n' \"$code\"\n"
				}
			}
			script += `printf '\033[31mError code: invalid_grant\033[0m\naccess_token="invented-token"\n' >&2
exit 1
`
			if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			x := registryEntry{Harness: tc.harness, Home: dir, NativeHome: dir, Executable: path}
			prompt, active := runLogin(t.Context(), x, loginArgvOf(tc.harness), 42)
			if tc.prompt != "" {
				if prompt.State != "waiting" || prompt.Url == nil || active == nil {
					t.Fatalf("expected waiting login, got %+v", prompt)
				}
				t.Cleanup(func() { active.proc.Kill(); _ = active.proc.Wait() })
				if got := prompt.NeedsCode != nil && *prompt.NeedsCode; got != tc.needsCode || active.needsCode.Load() != tc.needsCode {
					t.Fatal("incorrect code mode for the waiting login")
				}
				if tc.needsCode {
					attempt := contract.AccountLoginAttempt{AccountId: "fixture", Binding: "fixture", StartedAt: 42}
					e := &executor{}
					e.accountLogins.Store(attempt, active)
					e.deliverLoginCodes([]contract.AccountLoginDelivery{{Attempt: attempt, Code: code}})
				} else {
					if str0(prompt.Code) != "F1XT-UR30" {
						t.Fatal("device code missing from waiting login")
					}
					_ = active.stdin.Close()
				}
				prompt = loginOutcome(42, active.proc, active.output)
			}
			if diagnostic := str0(prompt.Text); prompt.State != "failed" || !strings.Contains(diagnostic, "Error code: invalid_grant") ||
				strings.Contains(diagnostic, "invented-") || strings.Contains(diagnostic, "https://") ||
				strings.Contains(diagnostic, "F1XT-UR30") || strings.Contains(diagnostic, "\x1b") {
				t.Fatal("terminal outcome did not retain a sanitized CLI error")
			}
		})
	}
}
