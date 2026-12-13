package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

const accountAuthInterval = 50 * time.Minute

const accountAuthWatchdog = "account-auth-watchdog"

type accountAuthState struct {
	AuthVerifiedAt  int64 `json:"authVerifiedAt,omitempty"`
	AuthCheckedAt   int64 `json:"authCheckedAt,omitempty"`
	AuthFailedAt    int64 `json:"authFailedAt,omitempty"`
	AuthRetryAt     int64 `json:"authRetryAt,omitempty"`
	AuthProbeErrors int   `json:"authProbeErrors,omitempty"`
}

func (s *accountAuthState) backOff(now int64) {
	s.AuthProbeErrors = min(s.AuthProbeErrors+1, 6)
	s.AuthRetryAt = now + (accountAuthInterval << s.AuthProbeErrors).Milliseconds()
}

func applyAccountAuthObservation(out *accountBindingOut, previous *accountBinding, harness string, sentAt int64) bool {
	if !contract.HasAccountAuthProbe(harness) {
		return true
	}
	reason := out.LastCheck.Reason
	if previous != nil {
		out.accountAuthState = previous.accountAuthState
	}
	keepPrevious := func() {
		if previous != nil {
			out.Readiness = deref(previous.Readiness)
			out.LastCheck, _ = jsonAs[accountLastCheck](previous.LastCheck)
			out.ObservedAt, _ = jsonAs[int64](previous.ObservedAt)
			out.QuotaIdentityAfter = ptr(previous.quotaIdentityAfter())
		}
	}
	if out.Login == nil && sentAt > 0 && sentAt < max(out.AuthCheckedAt, out.AuthFailedAt) {
		return false
	}
	switch reason {
	case "auth-verified":
		out.accountAuthState = accountAuthState{AuthVerifiedAt: out.ObservedAt, AuthCheckedAt: out.ObservedAt}
	case "auth-expired":
		out.AuthFailedAt = out.ObservedAt
		out.AuthRetryAt = 0
		out.AuthProbeErrors = 0
	case "auth-failed", "status-unknown", "configuration-error", "binding-unprovisioned", "binding-absent":
		out.backOff(out.ObservedAt)
		if out.AuthFailedAt > 0 {
			keepPrevious()
		}
	default:
		// Login progress, catalogue and older executor reports carry no new OAuth evidence.
		if out.Login == nil && sentAt > 0 && reason != "catalogue-only" {
			out.backOff(out.ObservedAt)
		}
		if previous != nil {
			keepPrevious()
		} else if out.Readiness == "ready" {
			out.Readiness = "unknown"
		}
	}
	return true
}

func accountAuthFailureCause(problem string) string {
	for _, fixed := range []string{contract.AccountAuthRequired, contract.AccountAuthExpired, contract.AccountAuthRejected, contract.AccountSubscriptionEnded} {
		if strings.HasSuffix(problem, "limits read failed: "+fixed) {
			return fixed
		}
	}
	return contract.AccountAuthCause(problem)
}

// noteAccountAuthFailure consumes only errors from the owning harness run or limits job.
// The command binds the evidence to the exact credential roots selected for that execution.
func noteAccountAuthFailure(q *Request, e db.Execution, problem string) error {
	if e.AccountID == nil || e.HostID == nil {
		return nil
	}
	cause := accountAuthFailureCause(problem)
	if cause == "" {
		return nil
	}
	switch e.Kind {
	case db.ExecutionKindAgentRun, db.ExecutionKindHostJob:
	default:
		return nil
	}
	c, err := q.db().AccountAuthCommand(q.ctx(), db.AccountAuthCommandParams{ExecutionID: &e.ID, HostID: e.HostID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var command rawObject
	if err := lenientDecode(c.Payload, &command); err != nil {
		return err
	}
	binding := authCommandBinding(c.Kind, command.object("payload"))
	return observeAccountAuthUse(q, *e.AccountID, *e.HostID, binding, authExecutionStartedAt(e), cause)
}

func authExecutionStartedAt(e db.Execution) int64 {
	if e.StartedAt != nil {
		return e.StartedAt.UnixMilli()
	}
	var data rawObject
	_ = lenientDecode(e.Data, &data)
	at, _ := jsonAs[int64](data["createdAt"])
	return at
}

func authCommandBinding(kind string, payload rawObject) string {
	switch kind {
	case "start":
		return payload.text("account")
	case "account-inspect":
		if payload.text("mode") == "limits" {
			return payload.text("binding")
		}
	}
	return ""
}

// observeAccountAuthUse never lets a late run override newer verification, or clear a confirmed expiry.
func observeAccountAuthUse(q *Request, id, host, name string, startedAt int64, cause string) error {
	if id == "" || host == "" || name == "" {
		return nil
	}
	a, err := accountGetForUpdate(q, id)
	if err == errNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	b := a.binding(host, &name, true)
	if b == nil || !contract.HasAccountAuthProbe(a.Harness) {
		return nil
	}
	if cause != "" && startedAt < max(b.AuthCheckedAt, b.AuthVerifiedAt) {
		return nil
	}
	bindings := []accountBinding{*b}
	if cause == contract.AccountSubscriptionEnded {
		// A provider can end the subscription while several hosts still show
		// ready logins. Invalidate them all under the same account row lock.
		bindings = a.bindings()
	}
	now := nowMs()
	for _, login := range bindings {
		if err := recordAccountAuthUse(q, id, login, startedAt, now, cause); err != nil {
			return err
		}
	}
	if cause != "" {
		wakeDispatchAfter(q)
	}
	return nil
}

func recordAccountAuthUse(q *Request, id string, b accountBinding, startedAt, now int64, cause string) error {
	patch, err := accountAuthUsePatch(b, startedAt, now, cause)
	if err != nil || patch == nil {
		return err
	}
	return q.db().AccountBindingAuthPut(q.ctx(), db.AccountBindingAuthPutParams{
		ID: id, HostID: *b.HostID, Binding: *b.Binding, Observation: patch,
	})
}

func accountAuthUsePatch(b accountBinding, startedAt, now int64, cause string) (json.RawMessage, error) {
	if deref(b.HostID) == "" || deref(b.Binding) == "" || b.AuthFailedAt > 0 ||
		cause != "" && startedAt < max(b.AuthCheckedAt, b.AuthVerifiedAt) {
		return nil, nil
	}
	var patch rawObject
	if err := lenientDecode(b.raw, &patch); err != nil {
		return nil, err
	}
	switch {
	case cause != "":
		patch["readiness"], patch["observedAt"] = jsonBytes("unavailable"), jsonBytes(now)
		patch["authFailedAt"] = jsonBytes(now)
		patch["lastCheck"] = jsonBytes(accountLastCheck{Readiness: "unavailable", Reason: "auth-expired", AuthCause: cause, Quota: "unknown", ObservedAt: now})
	case deref(b.Readiness) == "ready":
		patch["authVerifiedAt"] = jsonBytes(now)
	default:
		return nil, nil
	}
	return jsonBytes(patch), nil
}

func accountAuthDue(b accountBinding, h *accountHost, now int64) bool {
	if h == nil || !h.Eligible || !h.OnboardingSupported || h.Connectivity != "online" ||
		h.Inspector != nil && *h.Inspector != h.ID || !contract.AccountBindingName.MatchString(deref(b.Binding)) {
		return false
	}
	if now < b.AuthRetryAt || now-max(b.AuthVerifiedAt, b.AuthFailedAt) < accountAuthInterval.Milliseconds() {
		return false
	}
	return b.Login == nil || b.Login.State != "waiting" || now-b.Login.StartedAt >= contract.AccountLoginWindow.Milliseconds()
}

func init() {
	onStart(func(ctx context.Context, a *App) {
		everyWake(ctx, "account-auth", 5*time.Minute, nil, true, func(ctx context.Context, _ bool) error {
			return a.store.Write(ctx, nil, []string{GLOBAL}, accountAuthPass)
		})
	})
}

func accountAuthPass(q *Request) error {
	accounts, err := accountRecs(q)
	if err != nil {
		return err
	}
	now := nowMs()
	hosts := map[string][]accountHost{}
	for _, a := range accounts {
		if !contract.HasAccountAuthProbe(a.Harness) {
			continue
		}
		if _, ok := hosts[a.Harness]; !ok {
			hs, err := accountHosts(q, a.Harness)
			if err != nil {
				return err
			}
			hosts[a.Harness] = hs
		}
		for _, b := range a.bindings() {
			host := accountHostOf(hosts[a.Harness], deref(b.HostID))
			if !accountAuthDue(b, host, now) {
				continue
			}
			if _, err := queueAccountInspection(q, a, *host, b.Binding, "status", accountAuthWatchdog, nil); err != nil {
				return err
			}
		}
	}
	return nil
}
