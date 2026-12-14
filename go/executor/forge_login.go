package main

import (
	"bytes"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/projectpublisher"
)

// Forge login checks behind the publishing capabilities (capabilities): a host advertises publishing:<provider>:<host>:*
// only after the forge CLI answered as a user from Fleet's forge store, not because a config file exists (DAM Lab,
// 2026-11-25: owner-mac advertised gitlab.ufobe.com with no working glab login, and its runs failed
// forge-actor-auth-unready). A check runs in the background, so a poll never waits on the forge; until the first
// answer the capability stays off.
var forgeLogins = struct {
	sync.Mutex
	ok, busy map[string]bool
	state    map[string]contract.ReadinessProbeState
	at       map[string]time.Time
	since    map[string]time.Time
}{
	ok:    map[string]bool{},
	busy:  map[string]bool{},
	state: map[string]contract.ReadinessProbeState{},
	at:    map[string]time.Time{},
	since: map[string]time.Time{},
}

// forgeLoginRecheck: how old a forge login answer may be before it is checked again.
const forgeLoginRecheck = 10 * time.Minute

// forgeLoginRetryRecheck: how soon a failed forge login check is retried so transient errors recover quickly.
const forgeLoginRetryRecheck = 30 * time.Second

// appLoginGrace: how long the repository App route keeps its last passing answer through probes that stay unknown
// (a timeout or a busy host). Dropping the publishing capabilities on one slow probe made every publishing call on
// every host fail with "no verified repository App route" until the next probe passed (T-FLT-1066). A definite
// failed answer is never held.
const appLoginGrace = 5 * time.Minute

var appLoginPassedAt = map[string]time.Time{}

// forgeLoginHold maps a probe answer to the state kept: the App route holds Passed for appLoginGrace after its
// last pass while the probe is merely unknown. Call with forgeLogins locked.
func forgeLoginHold(key, provider string, st contract.ReadinessProbeState, now time.Time) contract.ReadinessProbeState {
	if provider != projectpublisher.Mode {
		return st
	}
	if st == contract.ReadinessProbeStatePassed {
		appLoginPassedAt[key] = now
	} else if st == contract.ReadinessProbeStateFailed {
		delete(appLoginPassedAt, key) // a refusal ends the grace: a later timeout must not restore the route
	} else if at, ok := appLoginPassedAt[key]; st == contract.ReadinessProbeStateUnknown && ok && now.Sub(at) < appLoginGrace {
		return contract.ReadinessProbeStatePassed
	}
	return st
}

// forgeLoginVerified: the last answer for provider and host; a missing or stale one starts a background check.
func forgeLoginVerified(provider, host string) bool {
	state, _, _ := forgeLoginObserve(provider, host)
	return state == contract.ReadinessProbeStatePassed
}

// forgeLoginObserve returns the probe state (passed, failed, not-measured, unknown) for provider and host,
// starting a background check when absent or stale.
func forgeLoginObserve(provider, host string) (contract.ReadinessProbeState, int64, int64) {
	key := provider + "|" + strings.ToLower(host)
	now := time.Now()
	forgeLogins.Lock()
	defer forgeLogins.Unlock()
	recheck := forgeLoginRecheck
	if provider == projectpublisher.Mode || !forgeLogins.ok[key] {
		recheck = forgeLoginRetryRecheck
	}
	at, seen := forgeLogins.at[key]
	if !seen && forgeLogins.since[key].IsZero() {
		forgeLogins.since[key] = now
	}
	if (!seen || now.Sub(at) > recheck) && !forgeLogins.busy[key] {
		forgeLogins.busy[key] = true
		errtrack.Go("forge-login", func() {
			st := forgeLoginCheckState(provider, host)
			forgeLogins.Lock()
			st = forgeLoginHold(key, provider, st, time.Now())
			forgeLogins.state[key] = st
			forgeLogins.ok[key], forgeLogins.at[key], forgeLogins.busy[key] = st == contract.ReadinessProbeStatePassed, time.Now(), false
			delete(forgeLogins.since, key)
			forgeLogins.Unlock()
		})
	}
	if !seen {
		return contract.ReadinessProbeStateNotMeasured, 0, forgeLogins.since[key].UnixMilli()
	}
	if st := forgeLogins.state[key]; st != "" {
		return st, at.UnixMilli(), 0
	}
	if forgeLogins.ok[key] {
		return contract.ReadinessProbeStatePassed, at.UnixMilli(), 0
	}
	return contract.ReadinessProbeStateFailed, at.UnixMilli(), 0
}

// forgeLoginCheck: the forge CLI of provider answers its user endpoint on host from the forge store.
func forgeLoginCheck(provider, host string) bool {
	return forgeLoginCheckState(provider, host) == contract.ReadinessProbeStatePassed
}

// appProbeState: the publisher answered ready (passed); named the installation or its repository access as refused
// (suspended installation, lost repository: failed, never held by forgeLoginHold); or gave any other answer or none
// (unreachable, GitHub identity, visibility or token checks that a provider error can also fail: unknown, held).
// ponytail: the publisher folds a provider read error into the binding/scope reasons; a blip there reads failed
// until the next probe (30 s); split the reasons in projectpublisher if that shows up in telemetry.
func appProbeState(r projectpublisher.Readiness) contract.ReadinessProbeState {
	switch {
	case r.Ready:
		return contract.ReadinessProbeStatePassed
	case r.Reason == "publisher-installation-binding-unverified" || r.Reason == "publisher-repository-scope-unverified":
		return contract.ReadinessProbeStateFailed
	}
	return contract.ReadinessProbeStateUnknown
}

func forgeLoginCheckState(provider, host string) contract.ReadinessProbeState {
	if provider == projectpublisher.Mode {
		return appProbeState(appProbe(20 * time.Second))
	}
	store := os.Getenv("FLEET_FORGE_CONFIG_DIR")
	ctx := forgeContext{Provider: provider, Host: host, Store: store, GlabStore: resolveGlabStore(store), Home: os.TempDir(),
		CredentialHome: os.Getenv("HOME"), Workdir: os.TempDir()}
	if !ctx.hasCredentialStore(provider) {
		return contract.ReadinessProbeStateFailed
	}
	name, field := "gh", "login"
	if provider == "gitlab" {
		name, field = "glab", "username"
	}
	cmd := forgeCommand(ctx, name, "api", "--hostname", host, "user")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := boundedOutput(cmd, probeWait)
	if err != nil {
		msg := strings.ToLower(err.Error() + " " + string(out) + " " + stderr.String())
		if strings.Contains(msg, "401") || strings.Contains(msg, "unauthorized") ||
			strings.Contains(msg, "not logged") || strings.Contains(msg, "no token") ||
			strings.Contains(msg, "invalid token") || strings.Contains(msg, "authentication") {
			return contract.ReadinessProbeStateFailed
		}
		return contract.ReadinessProbeStateUnknown
	}
	user := typedRaw[map[string]any](out)
	v, _ := user[field].(string)
	if strings.TrimSpace(v) == "" {
		return contract.ReadinessProbeStateFailed
	}
	if provider == "gitlab" {
		if patOut, patErr := boundedOutput(forgeCommand(ctx, "glab", "api", "--hostname", host, "personal_access_tokens/self"), probeWait); patErr == nil {
			pat := typedRaw[struct {
				Active *bool    `json:"active"`
				Scopes []string `json:"scopes"`
			}](patOut)
			if pat.Active != nil && !*pat.Active {
				return contract.ReadinessProbeStateFailed
			}
			if len(pat.Scopes) > 0 {
				hasAPI := false
				for _, s := range pat.Scopes {
					if s == "api" {
						hasAPI = true
						break
					}
				}
				if !hasAPI {
					return contract.ReadinessProbeStateFailed
				}
			}
		}
	}
	return contract.ReadinessProbeStatePassed
}

// forgeLoginReport: every answered forge login check, for the poll (System › Access shows a missing login).
func forgeLoginReport() []contract.ForgeLogin {
	forgeLogins.Lock()
	defer forgeLogins.Unlock()
	out := []contract.ForgeLogin{}
	for key, at := range forgeLogins.at {
		if forgeLogins.state[key] == contract.ReadinessProbeStateUnknown {
			continue
		}
		provider, host, _ := strings.Cut(key, "|")
		ms := at.UnixMilli()
		out = append(out, contract.ForgeLogin{Provider: provider, Host: host, Ok: forgeLogins.ok[key], CheckedAt: &ms})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider+out[i].Host < out[j].Provider+out[j].Host })
	return out
}
