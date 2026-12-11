package main

import (
	"testing"

	"fleet/contract"
)

func TestRunOutcomeTwoFailuresThenMarkAndRefusal(t *testing.T) {
	tracker := NewCombinationTracker()
	key := RunOutcomeKey{Host: "owner-mac", AgentKind: "Antigravity", Account: "acc-1", Project: "fleet"}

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
		Project:   key.Project,
		Cause:     "host-remote",
		CheckName: "remote",
	}, 1000)
	if marked || title != "" {
		t.Fatalf("first failure marked=%v title=%q, want false/empty", marked, title)
	}

	// Second consecutive deterministic failure with the same cause marks not ready.
	marked, title = tracker.RecordOutcome(RunOutcomeRecord{
		Host:      key.Host,
		AgentKind: key.AgentKind,
		Account:   key.Account,
		Project:   key.Project,
		Cause:     "host-remote",
		CheckName: "remote",
	}, 2000)
	if !marked || title == "" {
		t.Fatalf("second failure marked=%v title=%q, want true and non-empty", marked, title)
	}

	got := tracker.Get(key)
	if !got.NotReady || got.Works != WorksNo || got.Why != "host-remote: remote" {
		t.Fatalf("after 2nd failure = %+v, want NotReady=true Works=no Why=host-remote: remote", got)
	}
	if refused, reason := tracker.IsRefused(key); !refused || reason == "" {
		t.Fatalf("IsRefused = (%v, %q), want (true, non-empty)", refused, reason)
	}
}

func TestRunOutcomeStreakResets(t *testing.T) {
	tracker := NewCombinationTracker()
	base := RunOutcomeRecord{Host: "h1", AgentKind: "codex", Account: "a1", Project: "fleet"}

	// Different deterministic cause resets streak.
	r1 := base
	r1.Cause = "host-remote"
	tracker.RecordOutcome(r1, 100)
	r2 := base
	r2.Cause = "host-checkout"
	marked, _ := tracker.RecordOutcome(r2, 200)
	if marked {
		t.Fatal("different deterministic causes should not mark not ready")
	}
	if got := tracker.Get(RunOutcomeKey{Host: "h1", AgentKind: "codex", Account: "a1", Project: "fleet"}); got.ConsecutiveFailures != 1 {
		t.Fatalf("ConsecutiveFailures = %d, want 1", got.ConsecutiveFailures)
	}

	// Non-deterministic cause between failures resets streak.
	r3 := base
	r3.Cause = "other"
	tracker.RecordOutcome(r3, 300)
	marked, _ = tracker.RecordOutcome(r1, 400)
	if marked {
		t.Fatal("non-deterministic cause between failures should reset streak")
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
	codexKey := RunOutcomeKey{Host: "pds18", AgentKind: "codex", Account: "acc-2", Project: "fleet"}
	tracker.RecordOutcome(RunOutcomeRecord{Host: "pds18", AgentKind: "codex", Account: "acc-2", Project: "fleet", Cause: "host-remote"}, 100)
	tracker.RecordOutcome(RunOutcomeRecord{Host: "pds18", AgentKind: "codex", Account: "acc-2", Project: "fleet", Cause: "host-remote"}, 200)
	if !tracker.Get(codexKey).NotReady {
		t.Fatal("expected codex combination to be not ready")
	}
	tracker.RecordOutcome(RunOutcomeRecord{Host: "pds18", AgentKind: "codex", Account: "acc-2", Project: "fleet", Cause: RunOutcomeSuccess}, 300)
	if got := tracker.Get(codexKey); got.NotReady || got.Works != WorksYes || got.CanaryCount != 0 {
		t.Fatalf("codex after success = %+v, want NotReady=false Works=yes CanaryCount=0", got)
	}

	// Antigravity over ACP: real run and failed canary do NOT clear not-ready; successful canary DOES.
	agKey := RunOutcomeKey{Host: "owner-mac", AgentKind: "Antigravity", Account: "acc-1", Project: "fleet"}
	tracker.RecordOutcome(RunOutcomeRecord{Host: "owner-mac", AgentKind: "antigravity", Account: "acc-1", Project: "fleet", Cause: "host-files"}, 100)
	tracker.RecordOutcome(RunOutcomeRecord{Host: "owner-mac", AgentKind: "antigravity", Account: "acc-1", Project: "fleet", Cause: "host-files"}, 200)
	tracker.RecordOutcome(RunOutcomeRecord{Host: "owner-mac", AgentKind: "antigravity", Account: "acc-1", Project: "fleet", Cause: RunOutcomeSuccess, IsCanary: false}, 300)
	if !tracker.Get(agKey).NotReady {
		t.Fatal("antigravity should remain not ready after non-canary success")
	}
	// Failed canary must not count as a canary or clear not-ready.
	tracker.RecordOutcome(RunOutcomeRecord{Host: "owner-mac", AgentKind: "antigravity", Account: "acc-1", Project: "fleet", Cause: "host-files", IsCanary: true}, 350)
	if got := tracker.Get(agKey); !got.NotReady || got.CanaryCount != 0 {
		t.Fatalf("failed canary = %+v, want NotReady=true CanaryCount=0", got)
	}
	// Successful canary clears not-ready and increments CanaryCount.
	tracker.RecordOutcome(RunOutcomeRecord{Host: "owner-mac", AgentKind: "antigravity", Account: "acc-1", Project: "fleet", Cause: RunOutcomeSuccess, IsCanary: true}, 400)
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
		{"failed", "preparation failed: readiness-check-failed: remote: missing key", "host-remote", "remote"},
		{"failed", "preparation failed: readiness-check-failed: checkout", "host-checkout", "checkout"},
		{"failed", "preparation failed", "preparation", ""},
		{"failed", "harness exited 1: panic", "agent-crashed", ""},
		{"failed", "infra:http-429", "provider-limit", ""},
		{"failed", "provider quota reached", "provider-limit", ""},
		// False-positive substrings in unstructured text must not misclassify.
		{"failed", "tool output: error 1429 permission denied on forge expired", "other", ""},
	}
	for _, tc := range cases {
		cause, check := ClassifyRunOutcome(tc.status, tc.detail)
		if cause != tc.cause || check != tc.check {
			t.Errorf("ClassifyRunOutcome(%q, %q) = (%q, %q), want (%q, %q)", tc.status, tc.detail, cause, check, tc.cause, tc.check)
		}
	}
}

func TestRunOutcomeUsesChildCallAttribution(t *testing.T) {
	env := openTestCoordinator(t, false)
	host := "invented-outcome-host"
	lifecycleSQL(t, env, `INSERT INTO execution(id,kind,state,host_id,harness,problem) VALUES
	 ('invented-agent-outcome','agent_run','failed',$1,'codex','unknown:provider-timeout')`, host)
	lifecycleSQL(t, env, `INSERT INTO execution(id,kind,state,parent_execution_id,data) VALUES
	 ('invented-call-outcome','tool_run','failed','invented-agent-outcome',
	  '{"connection":"invented-provider","errorCode":"provider-timeout","tokenId":"invented-token-id"}')`)
	err := env.app.store.Write(env.ctx, nil, nil, func(q *Request) error {
		run, err := q.db().ExecutionByID(q.ctx(), "invented-agent-outcome")
		if err != nil {
			return err
		}
		return ingestRunOutcome(q, run)
	})
	if err != nil {
		t.Fatal(err)
	}
	got := defaultCombinationTracker.Get(RunOutcomeKey{Host: host, AgentKind: "codex"})
	if got.LastCallClass != contract.CallService || got.LastConnection != "invented-provider" || got.LastTokenID != "invented-token-id" {
		t.Fatalf("run outcome lost the retained child call: %+v", got)
	}
}
