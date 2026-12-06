package main

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"fleet/coordinator/db"
)

type harnessHome struct {
	Host        *string `json:"host"`
	Account     *string `json:"account,omitempty"`
	Binding     *string `json:"binding,omitempty"`
	NativeStale bool    `json:"nativeStale,omitempty"`
}

// conversationHomes uses the ordered routing projection, without reading execution transcripts.
// Turns on another harness cannot invalidate the native history of this harness.
func conversationHomes(s *agentSession, runs []db.ExecutionTurnsOfSessionRow) map[string]harnessHome {
	homes := map[string]harnessHome{}
	currentHarness := s.harness()
	native := s.NativeSessions[s.continuationKey()]
	var nativeHost string
	for _, run := range runs {
		if run.Kind != "agent_run" || run.HostID == "" || !run.Started || run.Actor == "program-worker" {
			continue
		}
		harness := firstString(run.DispatchHarness, run.Harness, "codex")
		home := homes[harness]
		home.Host, home.Account, home.Binding = ptr(run.HostID), agentOpt(run.EffectiveAccountID), agentOpt(run.EffectiveBinding)
		if harness == currentHarness {
			if s.NativeSessionID != "" && native.NativeSessionID == s.NativeSessionID && native.ExecutionID == run.ID {
				nativeHost = run.HostID
			}
			home.NativeStale = home.NativeStale || nativeHost != "" && nativeHost != run.HostID
		}
		homes[harness] = home
	}
	return homes
}

func (d *dispatchSpec) selectHarness(harness string) {
	d.Harness = harness
	if d.Homes != nil {
		home := d.Homes[harness]
		d.Last, d.LastAccount, d.LastBinding, d.NativeStale = home.Host, home.Account, home.Binding, home.NativeStale
	}
}

// continuationHostWait bounds an offline or updating home hold (work allocation B12).
const continuationHostWait = int64(15 * time.Minute / time.Millisecond)

// The shared stuck-work interval observes a wait. Placement continues to follow B12.
const homeCapacityStallAfter = 2 * time.Hour

type homeCapacityWait struct {
	Host  string `json:"host"`
	Since int64  `json:"since"`
}

func (a *App) continuationCapacityWait(held *candidate, cause string, prior *homeCapacityWait) (*homeCapacityWait, bool) {
	if held == nil || cause != "host:"+held.Host+":concurrency" {
		return nil, false
	}
	now := kitOf(a).now().UnixMilli()
	if prior == nil || prior.Host != held.Host {
		return &homeCapacityWait{Host: held.Host, Since: now}, false
	}
	return prior, now-prior.Since >= homeCapacityStallAfter.Milliseconds()
}

type placementMove struct {
	Host    string  `json:"fromHost"`
	Account *string `json:"fromAccount,omitempty"`
	Cause   string  `json:"cause"`
	Reason  string  `json:"reason"`
}

func pausedHomeCanMove(q *Request, e *dispatchExecution, d dispatchSpec, routes []*candidate, environments []projectEnvironment) (bool, error) {
	home := deref(d.Last)
	if home == "" || deref(d.Host) != "" || d.Reviewer != "" || e.PipelineRunID != nil ||
		deref(d.WorkingDirectory) != "" || deref(d.WorkspaceKey) != "" {
		return false, nil
	}
	if !slices.ContainsFunc(routes, func(c *candidate) bool { return c.Cause == "host:"+home+":paused" }) ||
		!slices.ContainsFunc(routes, func(c *candidate) bool { return c.Host != home && c.Skipped == "" }) {
		return false, nil
	}
	s, err := dispatchSessionByID(q, e.SessionID)
	if err != nil || s.ForkNativeSessionID != "" {
		return false, err
	}
	if deref(d.Access) == "read" && d.Branch != nil && !*d.Branch {
		return true, nil
	}
	if e.BotContext == nil && deref(s.BotID) == "" && deref(s.NativeSessionID) != "" {
		return false, nil
	}
	project := deref(d.ProjectID)
	if project == "" {
		return true, nil
	}
	// ponytail: hold writable checkouts until dispatch has a reliable worktree
	// status observation. Check the frozen workspace and the next turn's settings.
	var workspace struct {
		WorkingDirectory string          `json:"workingDirectory"`
		Project          json.RawMessage `json:"project"`
	}
	var prior runSettings
	if json.Unmarshal(s.WorkspaceSnapshots[home+":"+project+":"], &workspace) != nil || workspace.WorkingDirectory != "" ||
		!jsonIsObject(workspace.Project) || json.Unmarshal(workspace.Project, &prior) != nil {
		return false, nil
	}
	hasCheckout := func(env projectEnvironment) bool { return env.HostID == home && env.CheckoutPath != "" }
	return !slices.ContainsFunc(environments, hasCheckout) && !slices.ContainsFunc(prior.Environments, hasCheckout), nil
}

// placeContinuation either promotes the exact home, holds the turn there, or records why
// it can use the regular order. Explicit choices can override home without relaxing eligibility.
func (a *App) placeContinuation(cs []*candidate, k *dispatchContext, x dispatchSpec, requested *dispatchAccountRec, e *dispatchExecution, now int64, movePausedHome bool) []*candidate {
	host := deref(x.Last)
	if host == "" {
		return cs
	}
	account := deref(x.LastAccount)
	move := &placementMove{Host: host, Account: x.LastAccount}
	if to := deref(x.Host); to != "" && to != host {
		move.Cause, move.Reason = "host:"+to+":requested", "Requested host "+to
	} else if requested != nil && requested.ID != account {
		move.Cause, move.Reason = "placement:requested-subscription", "Requested a different subscription"
	} else {
		home := &candidate{Host: host, Harness: x.Harness, Model: e.Model,
			Skipped: "Previous login is no longer ready on " + host, Cause: "placement:home-login"}
		for _, s := range k.accounts {
			if s.ID == account {
				home.Subscription = subOf(&s)
				break
			}
		}
		for i, c := range cs {
			if c.Host != host || balanceCandidateAccount(c) != account {
				continue
			}
			if x.LastBinding != nil && c.binding != nil && !sameText(x.LastBinding, c.binding.Binding) {
				break // a replacement login is eligible for a fresh start, never for the old native thread
			}
			home = c
			cs = slices.Delete(cs, i, i+1)
			break
		}

		var forced bool
		switch {
		case k.hosts[host].ID == "":
			home.Skipped, home.Cause, forced = host+" was removed", "host:"+host+":removed", true
		case home.Skipped == "":
			home.isHome = true
			return append([]*candidate{home}, cs...)
		case home.Cause == "host:"+host+":paused":
			forced = movePausedHome
		case home.Cause == "host:"+host+":offline":
			since := e.CreatedAt
			if seen := a.placementHostSeen(k.persistedSeen, host); seen > 0 {
				since = int64(seen) + onlineMs
			}
			forced = since > 0 && now-since >= continuationHostWait
		case home.Cause == "host:"+host+":updating":
			forced = e.HomeUpdateWaitSince != nil && now-*e.HomeUpdateWaitSince >= continuationHostWait
		case home.Cause == "placement:home-login" || strings.HasPrefix(home.Cause, "placement:only:"):
			forced = true
		case strings.HasPrefix(home.Cause, "subscription:"):
			for _, suffix := range []string{":not-ready", ":paused", ":refused", ":limit"} {
				forced = forced || strings.HasSuffix(home.Cause, suffix)
			}
			forced = forced || strings.HasPrefix(home.Cause, "subscription:"+account+":model:")
		}
		if !forced {
			home.isHome = true
			home.HoldsHome = deref(k.hosts[host].Intake) != "paused"
			return append([]*candidate{home}, cs...)
		}
		move.Cause, move.Reason = home.Cause, home.Skipped
		cs = append([]*candidate{home}, cs...)
	}
	for _, c := range cs {
		if c.Skipped == "" {
			c.move = move
			break
		}
	}
	return cs
}
