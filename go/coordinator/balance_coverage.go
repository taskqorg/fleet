package main

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"fleet/coordinator/db"
)

const (
	loginCoverageSource = "login-coverage"
	loginCoverageDelay  = 10 * time.Minute
	coverageWaitOption  = "Leave empty until reset"
	coverageResetPassed = "The recorded quota reset has passed. Check current coverage before leaving the login empty."
)

type coverageKey struct {
	host, harness string
}

func (k coverageKey) cause() string { return "problem:coverage:" + k.host + ":" + k.harness }

type loginCoverage struct {
	ready   int
	pending bool
	account string
	path    string
	resetAt int64
}

type coverageProblemEvidence struct {
	HostID      string `json:"hostId"`
	Harness     string `json:"harness"`
	AccountID   string `json:"accountId"`
	ResetAt     int64  `json:"resetAt,omitempty"`
	SignInLabel string `json:"signInLabel"`
	SignInPath  string `json:"signInPath"`
}

func init() {
	onStart(func(ctx context.Context, a *App) {
		firstMissing := map[string]time.Time{}
		every(ctx, loginCoverageSource, time.Minute, func(ctx context.Context) error {
			return a.store.Write(ctx, nil, []string{"problems:" + loginCoverageSource}, func(q *Request) error {
				k, err := loadDispatchContext(q, ctx)
				if err != nil {
					return err
				}
				now := time.Now()
				coverage, err := measureLoginCoverage(q, k, now.UnixMilli(), true)
				if err != nil {
					return err
				}
				next, err := syncLoginCoverage(q, coverage, firstMissing, now)
				if err == nil {
					afterCommit(q, func() { firstMissing = next })
				}
				return err
			})
		})
	})
}

// measureLoginCoverage uses the routing snapshot for the ready side and the
// existing account-host login discovery for the sign-in side. Previews only
// need the ready side and never queue discovery or start a login.
func measureLoginCoverage(q *Request, k *dispatchContext, now int64, includeCandidates bool) (map[coverageKey]loginCoverage, error) {
	out := map[coverageKey]loginCoverage{}
	intakes := map[string]string{}
	for _, a := range k.accounts {
		intakes[a.ID] = firstString(k.accountIntakeOverrides[a.ID], deref(a.Intake))
	}
	hostLogins := map[string][]accountHost{}
	for _, a := range k.accounts {
		harness := deref(a.Harness)
		if harness == "" {
			continue
		}
		root := quotaAccountID(a.ID, k.quotaAliases)
		readings := placementReadings(k.readings[root], k.localReadings[a.ID], a.SwitchPct)
		over, _, _ := placementLimit(a.SwitchPct, readings, now, limitRefreshInterval())
		usable := intakes[a.ID] != "paused" && intakes[root] != "paused" && over == ""
		var hosts []accountHost
		limitLeft := slices.ContainsFunc(readings, func(r Reading) bool {
			return r.State == "known" && r.Pct != nil && *r.Pct < 100 && r.ResetsAt != nil && *r.ResetsAt > float64(now)
		})
		if includeCandidates && usable && limitLeft {
			var err error
			if _, ok := hostLogins[harness]; !ok {
				hostLogins[harness], err = accountHosts(q, harness)
				if err != nil {
					return nil, err
				}
			}
			hosts = slices.Clone(hostLogins[harness])
			rec, err := accountGet(q, a.ID)
			if err != nil {
				return nil, err
			}
			if err := accountHostLogins(q, rec, hosts); err != nil {
				return nil, err
			}
		}
		for id, host := range k.hosts {
			allowed := host.Harnesses[harness].Allowed
			if allowed != nil && !*allowed || deref(host.Intake) == "paused" {
				continue
			}
			key := coverageKey{id, harness}
			current := out[key]
			b := bindingOn(&a, id)
			if usable && limitLeft && b.AuthFailedAt == 0 && deref(b.Readiness) == "ready" {
				current.ready++
			}
			if usable && limitLeft && accountLoginWaiting(&b) {
				current.pending = true
			}
			online := accountHostOf(hosts, id)
			path := ""
			if online != nil && online.Eligible && online.OnboardingSupported && online.Connectivity == "online" {
				switch {
				case online.State == "not-signed-in" && online.FreeSlot && online.Reason == "":
					path = "/system/accounts/" + url.PathEscape(a.ID)
				case online.State == "failed" && bindingLoginMetadata(&b, harness) != nil:
					path = "/system/access?" + url.Values{"item": {"account:" + a.ID}, "host": {id}}.Encode()
				}
			}
			if path != "" && current.account == "" {
				current.account, current.path = a.ID, path
			}
			// Use the next reset that can affect either side of the gap.
			if path != "" || deref(b.Readiness) == "ready" {
				for _, r := range readings {
					if r.ResetsAt != nil && *r.ResetsAt > float64(now) && (current.resetAt == 0 || *r.ResetsAt < float64(current.resetAt)) {
						current.resetAt = int64(*r.ResetsAt)
					}
				}
			}
			out[key] = current
		}
	}
	return out, nil
}

func syncLoginCoverage(q *Request, coverage map[coverageKey]loginCoverage, firstMissing map[string]time.Time, now time.Time) (map[string]time.Time, error) {
	open, err := q.db().ProblemsOpenOfSource(q.ctx(), loginCoverageSource)
	if err != nil {
		return nil, err
	}
	held := map[string]bool{}
	for _, p := range open {
		held[p.Cause] = true
		if err := expireLoginCoverageQuestion(q, p.ID, now); err != nil {
			return nil, err
		}
	}
	next := map[string]time.Time{}
	pending := map[string]bool{}
	var current []Problem
	for key, coverage := range coverage {
		cause := key.cause()
		if coverage.ready != 0 {
			continue
		}
		if coverage.account == "" {
			pending[cause] = coverage.pending
			continue
		}
		since := firstMissing[cause]
		if since.IsZero() {
			since = now
		}
		next[cause] = since
		if !held[cause] && now.Sub(since) < loginCoverageDelay {
			continue
		}
		label := "Sign in on " + key.host
		current = append(current, Problem{
			Cause: cause, Rule: loginCoverageSource, RefreshText: true, RefreshData: true,
			Text: fmt.Sprintf("%s has no usable %s login.", key.host, coverageHarnessLabel(key.harness)),
			Data: coverageProblemEvidence{
				HostID: key.host, Harness: key.harness, AccountID: coverage.account, ResetAt: coverage.resetAt,
				SignInLabel: label, SignInPath: coverage.path,
			},
		})
	}
	slices.SortFunc(current, func(a, b Problem) int { return strings.Compare(a.Cause, b.Cause) })
	return next, problemsSyncExcept(q, loginCoverageSource, current, func(cause string) (*Problem, bool) {
		return nil, pending[cause]
	})
}

func coverageHarnessLabel(harness string) string {
	switch harness {
	case "acp":
		return "ACP"
	case "codex", "claude", "antigravity":
		return strings.ToUpper(harness[:1]) + harness[1:]
	default:
		return harness
	}
}

func balanceCoverageWarning(k *dispatchContext, apply func(*dispatchContext), now int64) *string {
	trial := *k
	trial.accountIntakeOverrides = maps.Clone(k.accountIntakeOverrides)
	apply(&trial)
	before, _ := measureLoginCoverage(nil, k, now, false)
	after, _ := measureLoginCoverage(nil, &trial, now, false)
	var lines []string
	for key, state := range before {
		if state.ready > 0 && after[key].ready == 0 {
			lines = append(lines, fmt.Sprintf("%s loses its only usable %s login", key.host, coverageHarnessLabel(key.harness)))
		}
	}
	slices.Sort(lines)
	return optStr(strings.Join(lines, ". "))
}

// Escalation is initiated by the owner bot through problem_escalate. The
// coordinator supplies the same choices and existing sign-in destination.
func loginCoverageDecision(p db.Problem) (string, []string) {
	evidence, _ := jsonAs[coverageProblemEvidence](p.Data)
	options := []string{evidence.SignInLabel}
	if evidence.ResetAt > nowMs() {
		options = append(options, coverageWaitOption)
	}
	return fmt.Sprintf("%s Open %s, then select %s.", p.Text, evidence.SignInPath, evidence.SignInLabel), options
}

func coverageResetExpired(resetAt, now int64) bool {
	return resetAt != 0 && resetAt <= now
}

func coverageQuestionChoices(options []byte, resetAt int64) []string {
	choices := tgChoices(options)
	if coverageResetExpired(resetAt, nowMs()) {
		choices = slices.DeleteFunc(choices, func(choice string) bool { return choice == coverageWaitOption })
	}
	return choices
}
