package main

import "testing"

func TestRunOutcomeTwoFailuresThenMarkAndRefusal(t *testing.T) {
	tracker := NewCombinationTracker()
	key := RunOutcomeKey{Host: "owner-mac", AgentKind: "antigravity", Account: "acc-1"}

	// Initially unknown and not refused.
	if got := tracker.Get(key); got.Works != WorksUnknown || got.NotReady {
		t.Fatalf("initial state = %+v, want WorksUnknown and notReady=false", got)
	}
	if refused, _ := tracker.IsRefused(key); refused {
		t.Fatal("initial state should not be refused")
	}

	// First deterministic failure does not mark not ready yet.
	marked, title := tracker.RecordOutcome(RunOutcomeRecord{
		Host:      key.Host,
		AgentKind: key.AgentKind,
		Account:   key.Account,
		Project:   "fleet",
		Cause:     RunOutcomeWorktreeUnwritable,
	}, 1000)
	if marked || title != "" {
		t.Fatalf("first failure marked=%v title=%q, want false/empty", marked, title)
	}

	// Second consecutive deterministic failure with the same cause marks not ready and opens one Problem.
	marked, title = tracker.RecordOutcome(RunOutcomeRecord{
		Host:      key.Host,
		AgentKind: key.AgentKind,
		Account:   key.Account,
		Project:   "fleet",
		Cause:     RunOutcomeWorktreeUnwritable,
	}, 2000)
	if !marked || title == "" {
		t.Fatalf("second failure marked=%v title=%q, want true and non-empty", marked, title)
	}

	got := tracker.Get(key)
	if !got.NotReady || got.Works != WorksNo || got.Why != RunOutcomeWorktreeUnwritable {
		t.Fatalf("after 2nd failure = %+v, want NotReady=true Works=no Why=%s", got, RunOutcomeWorktreeUnwritable)
	}
	if refused, reason := tracker.IsRefused(key); !refused || reason == "" {
		t.Fatalf("IsRefused = (%v, %q), want (true, non-empty)", refused, reason)
	}
}

func TestRunOutcomePreparationRequeueBound(t *testing.T) {
	for i := 0; i < maxPreparationRequeues; i++ {
		if !ShouldRequeuePreparationFailure(i) {
			t.Fatalf("ShouldRequeuePreparationFailure(%d) = false, want true", i)
		}
	}
	if ShouldRequeuePreparationFailure(maxPreparationRequeues) {
		t.Fatalf("ShouldRequeuePreparationFailure(%d) = true, want false", maxPreparationRequeues)
	}
}

func TestRunOutcomeClearingBySuccessAndCanary(t *testing.T) {
	tracker := NewCombinationTracker()

	// Normal harness (codex): real run clears not-ready.
	codexKey := RunOutcomeKey{Host: "pds18", AgentKind: "codex", Account: "acc-2"}
	tracker.RecordOutcome(RunOutcomeRecord{Host: "pds18", AgentKind: "codex", Account: "acc-2", Cause: RunOutcomeForgeUnreachable}, 100)
	tracker.RecordOutcome(RunOutcomeRecord{Host: "pds18", AgentKind: "codex", Account: "acc-2", Cause: RunOutcomeForgeUnreachable}, 200)
	if !tracker.Get(codexKey).NotReady {
		t.Fatal("expected codex combination to be not ready")
	}
	tracker.RecordOutcome(RunOutcomeRecord{Host: "pds18", AgentKind: "codex", Account: "acc-2", Cause: RunOutcomeSuccess}, 300)
	if got := tracker.Get(codexKey); got.NotReady || got.Works != WorksYes || got.CanaryCount != 0 {
		t.Fatalf("codex after success = %+v, want NotReady=false Works=yes CanaryCount=0", got)
	}

	// Antigravity over ACP: real run does NOT clear not-ready; canary run DOES clear it.
	agKey := RunOutcomeKey{Host: "owner-mac", AgentKind: "antigravity", Account: "acc-1"}
	tracker.RecordOutcome(RunOutcomeRecord{Host: "owner-mac", AgentKind: "antigravity", Account: "acc-1", Cause: RunOutcomeWorktreeUnwritable}, 100)
	tracker.RecordOutcome(RunOutcomeRecord{Host: "owner-mac", AgentKind: "antigravity", Account: "acc-1", Cause: RunOutcomeWorktreeUnwritable}, 200)
	tracker.RecordOutcome(RunOutcomeRecord{Host: "owner-mac", AgentKind: "antigravity", Account: "acc-1", Cause: RunOutcomeSuccess, IsCanary: false}, 300)
	if !tracker.Get(agKey).NotReady {
		t.Fatal("antigravity should remain not ready after non-canary success")
	}
	tracker.RecordOutcome(RunOutcomeRecord{Host: "owner-mac", AgentKind: "antigravity", Account: "acc-1", Cause: RunOutcomeSuccess, IsCanary: true}, 400)
	if got := tracker.Get(agKey); got.NotReady || got.Works != WorksYes || got.CanaryCount != 1 {
		t.Fatalf("antigravity after canary = %+v, want NotReady=false Works=yes CanaryCount=1", got)
	}
}

func TestClassifyRunOutcome(t *testing.T) {
	cases := []struct {
		status string
		detail string
		cause  string
		check  string
	}{
		{"succeeded", "", RunOutcomeSuccess, ""},
		{"failed", "preparation failed: profile_check: missing key", RunOutcomePreparationFailed, "profile_check"},
		{"failed", "read-only sandbox: cannot write worktree", RunOutcomeWorktreeUnwritable, ""},
		{"failed", "could not resolve host: github.com (forge)", RunOutcomeForgeUnreachable, ""},
		{"failed", "login rejected: token expired", RunOutcomeLoginRejected, ""},
		{"failed", "HTTP 429 insufficient_quota", RunOutcomeQuotaRejected, ""},
		{"failed", "harness exited 1: panic: nil pointer", RunOutcomeHarnessCrashed, ""},
		{"failed", "something unexpected happened", RunOutcomeUnknown, ""},
	}
	for _, tc := range cases {
		cause, check := ClassifyRunOutcome(tc.status, tc.detail)
		if cause != tc.cause || check != tc.check {
			t.Errorf("ClassifyRunOutcome(%q, %q) = (%q, %q), want (%q, %q)", tc.status, tc.detail, cause, check, tc.cause, tc.check)
		}
	}
}
