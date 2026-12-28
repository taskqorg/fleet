package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

const accountAuthInterval = 50 * time.Minute

// accountAuthPassInterval is also the retry time after a first failed check, so one failure that says nothing about the
// login (a slow or busy host) does not keep a good login out of placement for hours.
const accountAuthPassInterval = 5 * time.Minute

const accountAuthWatchdog = "account-auth-watchdog"

type accountAuthState struct {
	AuthVerifiedAt  int64 `json:"authVerifiedAt,omitempty"`
	AuthCheckedAt   int64 `json:"authCheckedAt,omitempty"`
	AuthFailedAt    int64 `json:"authFailedAt,omitempty"`
	AuthRetryAt     int64 `json:"authRetryAt,omitempty"`
	AuthProbeErrors int   `json:"authProbeErrors,omitempty"`
}

// recheckPause: how long a host check that gave no verdict waits before it runs again, after failures such checks in a
// row. Login checks and the unknown-forge readiness retry share it.
func recheckPause(failures int) time.Duration {
	if failures <= 1 {
		return accountAuthPassInterval
	}
	return accountAuthInterval << min(failures, 6)
}

func (s *accountAuthState) backOff(now int64) {
	s.AuthProbeErrors = min(s.AuthProbeErrors+1, 6)
	s.AuthRetryAt = now + recheckPause(s.AuthProbeErrors).Milliseconds()
}

// loginNoVerdict: what to do when the last login check said nothing about the login and nothing has rejected it. Empty
// when a person must act on the login: the provider rejected it, or the host has no login or no reviewed entry for it.
func (b accountBinding) loginNoVerdict() string {
	if b.AuthFailedAt > 0 {
		return ""
	}
	check, _ := jsonAs[accountLastCheck](b.LastCheck)
	host := deref(b.HostID)
	switch check.Reason {
	case "auth-failed":
		return "Find out why the login check fails on " + host + "; no check has rejected the login"
	case "configuration-error", "executable-missing":
		program := "the vendor program"
		if roots, _ := jsonAs[contract.AccountRoots](b.Roots); deref(roots.Executable) != "" {
			program += " " + *roots.Executable
		}
		return "Repair " + host + ": it could not read its login registry (the FLEET_NATIVE_ACCOUNTS file), or could not use its login directories or run " +
			program + "; no check has rejected the login"
	case "status-unknown":
		return "Find out whether the login on " + host + " works; this harness has no login check, and nothing has rejected the login"
	}
	return ""
}

// loginRecheckPending: a login that worked failed one check without a verdict and the retry is due. A rejected
// login, a second failure or a retry that does not come is not pending.
func (b accountBinding) loginRecheckPending(now int64) bool {
	return b.loginNoVerdict() != "" && b.AuthVerifiedAt > 0 && b.AuthProbeErrors == 1 &&
		now < b.AuthRetryAt+2*accountAuthPassInterval.Milliseconds()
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
	for _, fixed := range []string{contract.AccountAuthRequired, contract.AccountAuthExpired, contract.AccountAuthRejected} {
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
	if cause != "" && b.AuthCheckedAt > 0 && startedAt < b.AuthCheckedAt {
		return nil
	}
	var patch rawObject
	if err := lenientDecode(b.raw, &patch); err != nil {
		return err
	}
	now := nowMs()
	switch {
	case cause != "":
		if b.AuthFailedAt > 0 {
			return nil // the already-recorded rejection keeps its original time and cause
		}
		patch["readiness"], patch["observedAt"] = jsonBytes("unavailable"), jsonBytes(now)
		patch["authFailedAt"] = jsonBytes(now)
		patch["lastCheck"] = jsonBytes(accountLastCheck{Readiness: "unavailable", Reason: "auth-expired", AuthCause: cause, Quota: "unknown", ObservedAt: now})
	case b.AuthFailedAt == 0 && deref(b.Readiness) == "ready":
		patch["authVerifiedAt"] = jsonBytes(now)
	default:
		return nil
	}
	err = q.db().AccountBindingAuthPut(q.ctx(), db.AccountBindingAuthPutParams{
		ID: id, HostID: host, Binding: name, Observation: jsonBytes(patch),
	})
	if err == nil && cause != "" {
		wakeDispatchAfter(q)
	}
	return err
}

func accountAuthDue(b accountBinding, h *accountHost, now int64) bool {
	if h == nil || !h.Eligible || !h.OnboardingSupported || h.Connectivity != "online" ||
		h.Inspector != nil && *h.Inspector != h.ID || !contract.AccountBindingName.MatchString(deref(b.Binding)) {
		return false
	}
	if now < b.AuthRetryAt || b.AuthProbeErrors == 0 && now-max(b.AuthVerifiedAt, b.AuthFailedAt) < accountAuthInterval.Milliseconds() {
		return false
	}
	return b.Login == nil || b.Login.State != "waiting" || now-b.Login.StartedAt >= contract.AccountLoginWindow.Milliseconds()
}

func init() {
	onStart(func(ctx context.Context, a *App) {
		everyWake(ctx, "account-auth", accountAuthPassInterval, nil, true, func(ctx context.Context, _ bool) error {
			return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error { return accountAuthPass(a, q) })
		})
	})
}

func accountAuthPass(app *App, q *Request) error {
	accounts, err := accountRecs(q)
	if err != nil {
		return err
	}
	now := nowMs()
	live, err := executionHostIDs(q)
	if err != nil {
		return err
	}
	hosts := map[string][]accountHost{}
	for _, a := range accounts {
		if err := app.clearReadyLogin(q, a, accounts, live, now); err != nil {
			return err
		}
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
			held, err := tightCleanupProbeHeld(q, a, host.ID, deref(b.Binding))
			if err != nil {
				return err
			}
			if held {
				continue
			}
			if _, err := queueAccountInspection(q, a, *host, b.Binding, "status", accountAuthWatchdog, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// clearReadyLogin closes the not-ready Problem of a subscription that is paused, or whose login passed its check on every
// host that is not removed. Without it the Problem stays until a run starts on that subscription. A refusal within the
// last window keeps it, so a cause other than the login does not close and reopen it.
func (a *App) clearReadyLogin(q *Request, account accountRec, accounts []accountRec, live []string, now int64) error {
	cause := defectProblemCause("subscription:"+account.ID, RefusalSubscriptionNotReady)
	if a.defectProducer == nil {
		return nil
	}
	opened, quiet := a.defectProducer.openedAndQuiet(cause, time.UnixMilli(now))
	if !opened {
		return nil
	}
	links, err := activeQuotaLinks(q)
	if err != nil {
		return err
	}
	why, root := "subscription paused", quotaAccountID(account.ID, links.aliases)
	if account.Intake != "paused" && !slices.ContainsFunc(accounts, func(x accountRec) bool { return x.ID == root && x.Intake == "paused" }) {
		why = "login ready on every host"
		bindings := account.bindings()
		if !quiet || len(bindings) == 0 || slices.ContainsFunc(bindings, func(b accountBinding) bool {
			return inList(live, deref(b.HostID)) && (b.AuthFailedAt > 0 || deref(b.Readiness) != "ready")
		}) {
			return nil
		}
	}
	if err := problemsCloseOf(q, db.ProblemsOpenOfParams{Causes: []string{cause}}, why); err != nil {
		return err
	}
	afterCommit(q, func() { a.defectProducer.forgetCause(cause) })
	return nil
}
