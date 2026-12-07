package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		})
	}
}
