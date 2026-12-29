package main

import (
	"bytes"
	"context"
	"maps"
	"os"
	"slices"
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

// appRouteHold: the repository App route keeps its last passing answer for this long through probes that stay unknown
// (a timeout, a 5xx, a rate limit): dropping the publishing capabilities on one inconclusive probe made every
// publishing call on every host fail with "no verified repository App route" (T-FLT-1066). A refusal is never held.
const appRouteHold = 5 * time.Minute

// appRoutePassedAt: when the App probe last passed; appServiceDownSince: since when the publisher service has not
// answered at all. Both keyed like forgeLogins and guarded by its lock.
var appRoutePassedAt, appServiceDownSince = map[string]time.Time{}, map[string]time.Time{}

// forgeLoginHold maps a probe answer (state and publisher reason) at now to the state kept. Call with forgeLogins locked.
// Unknown reads passed within appRouteHold of the last pass and unknown after; a publisher service that stays
// unreachable for appRouteHold reads failed.
func forgeLoginHold(key, provider string, st contract.ReadinessProbeState, reason string, now time.Time) contract.ReadinessProbeState {
	if provider != projectpublisher.Mode {
		return st
	}
	if reason == appServiceUnavailable {
		if appServiceDownSince[key].IsZero() {
			appServiceDownSince[key] = now
		}
	} else {
		delete(appServiceDownSince, key)
	}
	switch st {
	case contract.ReadinessProbeStatePassed:
		appRoutePassedAt[key] = now
	case contract.ReadinessProbeStateFailed:
		delete(appRoutePassedAt, key) // a refusal ends the hold: a later timeout must not restore the route
	case contract.ReadinessProbeStateUnknown:
		if reason == appServiceUnavailable && now.Sub(appServiceDownSince[key]) >= appRouteHold {
			delete(appRoutePassedAt, key)
			return contract.ReadinessProbeStateFailed
		}
		if at, ok := appRoutePassedAt[key]; ok {
			if now.Sub(at) < appRouteHold {
				return contract.ReadinessProbeStatePassed
			}
			delete(appRoutePassedAt, key)
		}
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
			var st contract.ReadinessProbeState
			reason := ""
			if provider == projectpublisher.Mode {
				r := appProbe(projectpublisher.Repo, 20*time.Second)
				st, reason = appProbeState(r), r.Reason
			} else {
				st = forgeLoginCheckState(provider, host)
			}
			forgeLogins.Lock()
			st = forgeLoginHold(key, provider, st, reason, time.Now())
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

// awaitForgeLogins waits until every started forge login check has answered or ctx ends.
func awaitForgeLogins(ctx context.Context) {
	for ctx.Err() == nil {
		forgeLogins.Lock()
		busy := slices.Contains(slices.Collect(maps.Values(forgeLogins.busy)), true)
		forgeLogins.Unlock()
		if !busy {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// appServiceUnavailable: the publisher service itself did not answer the probe (socket missing or probe timed out).
const appServiceUnavailable = "publisher-service-unavailable"

// appProbeState: the publisher answered ready (passed); could not answer, or GitHub could not answer it (service
// unreachable, provider timeout, 408, 429, 5xx, a cut reply: unknown, held by forgeLoginHold); or gave any other reason,
// a definite refusal (App visibility, App ID/slug/owner identity, installation binding, repository scope, token
// permission mismatch, 401, 404: failed, never held).
func appProbeState(r projectpublisher.Readiness) contract.ReadinessProbeState {
	switch {
	case r.Ready:
		return contract.ReadinessProbeStatePassed
	case r.Reason == "" || r.Reason == appServiceUnavailable || projectpublisher.InconclusiveReason(r.Reason):
		return contract.ReadinessProbeStateUnknown
	}
	return contract.ReadinessProbeStateFailed
}

func forgeLoginCheckState(provider, host string) contract.ReadinessProbeState {
	if provider == projectpublisher.Mode {
		return appProbeState(appProbe(projectpublisher.Repo, 20*time.Second))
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
