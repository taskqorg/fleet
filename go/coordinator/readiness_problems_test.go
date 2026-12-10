package main

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestAntigravitySandboxProbeThreeValueAndSkipReason(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	const cause = "host:" + host + ":antigravity-sandbox-write"
	secret := e.registerHost(t, host)
	headers := map[string]string{"Authorization": "Bearer " + secret}

	poll := func(probe *contract.AntigravitySandboxProbe, caps ...string) {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/api/hosts/poll", contract.PollRequest{
			HostId: host, Platform: contract.PlatformWin32,
			Capabilities: append([]string{}, caps...), Stores: []contract.StoreReport{}, Problems: []contract.EdgeProblem{},
			ProjectRoots: []string{}, GitConnections: []string{}, ActiveExecutions: []string{},
			AntigravitySandboxProbe: probe,
		}, headers)
		if code != 200 {
			t.Fatalf("poll %d: %v", code, reply)
		}
	}

	// 1. Cold start: not-measured with since 13:10 UTC.
	since := time.Date(2026, 12, 10, 13, 10, 0, 0, time.UTC).UnixMilli()
	measuring := contract.ReadinessProbeStateNotMeasured
	detail := "the probe turn did not create one commit on the scratch branch"
	poll(&contract.AntigravitySandboxProbe{State: &measuring, Since: &since, Detail: &detail})

	// Must NOT open a Problem while measuring.
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM problem WHERE cause=$1", cause).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("not-measured raised a Problem (count=%d)", count)
	}

	// hosts_list exposes sandboxWriteProof as not-measured with since.
	var listReply contract.HostsListReply
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		var err error
		listReply, err = hostsListReply(q, false)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var found *contract.HostRow
	for i := range listReply.Hosts {
		if listReply.Hosts[i].Id == host {
			found = &listReply.Hosts[i]
			break
		}
	}
	if found == nil || found.SandboxWriteProof == nil || found.SandboxWriteProof.State != "not-measured" || found.SandboxWriteProof.Since == nil || *found.SandboxWriteProof.Since != since {
		t.Fatalf("hosts_list sandboxWriteProof = %+v, want not-measured since %d", found, since)
	}
	if got := deref(found.SandboxWriteProof.Detail); got != detail {
		t.Fatalf("hosts_list sandboxWriteProof detail = %q, want %q", got, detail)
	}

	// Dispatch context records sandboxMeasuring and NOT sandboxRefused.
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		k, err := loadDispatchContext(q, q.ctx())
		if err != nil {
			return err
		}
		if k.sandboxRefused[host] {
			t.Fatal("not-measured marked host sandboxRefused")
		}
		if k.sandboxMeasuring[host] != since {
			t.Fatalf("sandboxMeasuring[%s] = %d, want %d", host, k.sandboxMeasuring[host], since)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Passed probe transitions hosts_list to passed.
	passed := contract.ReadinessProbeStatePassed
	measuredAt := since + 30_000
	poll(&contract.AntigravitySandboxProbe{State: &passed, CheckedAt: &measuredAt, Ok: ptr(true)}, string(contract.CapabilityAntigravitySandboxWriteV1))
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		var err error
		listReply, err = hostsListReply(q, false)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for i := range listReply.Hosts {
		if listReply.Hosts[i].Id == host {
			found = &listReply.Hosts[i]
			break
		}
	}
	if found.SandboxWriteProof == nil || found.SandboxWriteProof.State != "passed" || found.SandboxWriteProof.MeasuredAt == nil || *found.SandboxWriteProof.MeasuredAt != measuredAt {
		t.Fatalf("hosts_list sandboxWriteProof after pass = %+v", found.SandboxWriteProof)
	}
}

func TestSyncReadinessProblemsAllFourStatesAndRecovery(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	secret := e.registerHost(t, host)
	headers := map[string]string{"Authorization": "Bearer " + secret}
	ownerHeaders := e.ownerHeaders()

	const checkoutPath = "/repos/tight"
	var created projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "readiness-tight-create", "id": "tight", "content": doc{
		"settings": doc{
			"id": "tight", "name": "Tight", "contextFiles": []string{"rules.md"},
			"repos":        []doc{{"id": "main", "remote": "https://gitlab.ufobe.com/team/tight", "forge": "gitlab", "defaultBranch": "main"}},
			"environments": []doc{{"hostId": host, "checkoutPath": checkoutPath}},
			"execution":    doc{"forge": true},
		},
		"contextFiles": []doc{{"path": "rules.md", "text": "Tight readiness test."}},
	}}, ownerHeaders, &created)

	now := nowMs()
	expiredStart := now - int64(20*time.Minute/time.Millisecond)

	// Seed two accounts:
	// 1. claude-work: unfinished waiting sign-in started 20 minutes ago (expired).
	// 2. codex-work: ready binding on windows, never produced a quota reading.
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		claudeAcct := accountRec{
			ID:        "claude-work",
			Name:      "Claude Work",
			Harness:   "claude",
			Intake:    "active",
			ProjectID: ptr("fleet"),
			accountPayload: accountPayload{
				Bindings: []json.RawMessage{jsonBytes(accountBindingOut{
					HostID:    host,
					Binding:   "b1",
					Readiness: "login-required",
					Login: &contract.AccountLoginPrompt{
						State:     "waiting",
						StartedAt: expiredStart,
					},
				})},
			},
		}
		if err := accountPut(q, claudeAcct); err != nil {
			return err
		}
		codexAcct := accountRec{
			ID:        "codex-work",
			Name:      "Codex Work",
			Harness:   "codex",
			Intake:    "active",
			ProjectID: ptr("fleet"),
			accountPayload: accountPayload{
				Bindings: []json.RawMessage{jsonBytes(accountBindingOut{
					HostID:    host,
					Binding:   "b2",
					Readiness: "ready",
				})},
			},
		}
		return accountPut(q, codexAcct)
	}); err != nil {
		t.Fatal(err)
	}

	// Poll from windows with missing GitLab credentials and read-only worktree root for claude.
	checkedAt := now - 1000
	proj := "tight"
	harness := "claude"
	acct := "claude-work"
	forgeTarget := "gitlab:gitlab.ufobe.com"
	causeRO := "worktree-root-readonly"
	causeForge := "forge-credentials-missing"
	checkoutTarget := checkoutPath
	code, reply := e.callJSON(t, "POST", "/api/hosts/poll", contract.PollRequest{
		HostId: host, Platform: contract.PlatformWin32,
		Capabilities: []string{}, Stores: []contract.StoreReport{}, Problems: []contract.EdgeProblem{},
		ProjectRoots: []string{}, GitConnections: []string{}, ActiveExecutions: []string{},
		Readiness: []contract.HostReadinessEntry{
			{Project: &proj, Check: readinessCheckForgeLogin, Target: &forgeTarget, State: contract.ReadinessProbeStateFailed, Cause: &causeForge, CheckedAt: &checkedAt},
			{Project: &proj, Target: &checkoutTarget, Harness: &harness, Account: &acct, Check: readinessCheckWorktreeWrite, State: contract.ReadinessProbeStateFailed, Cause: &causeRO, CheckedAt: &checkedAt},
		},
	}, headers)
	if code != 200 {
		t.Fatalf("poll %d: %v", code, reply)
	}

	// Run syncReadinessProblems twice to verify all 4 Problems open AND do not duplicate.
	for range 2 {
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			return syncReadinessProblems(q, now)
		}); err != nil {
			t.Fatal(err)
		}
	}

	worktreeCause := "problem:readiness:worktree-readonly:windows:tight:claude:claude-work:" + worktreeCheckoutKey(checkoutPath)
	wantCauses := map[string]string{
		"problem:readiness:signin-expired:windows:claude:claude-work":               "Claude sign-in expired",
		"problem:readiness:forge-credentials:windows:tight:gitlab:gitlab.ufobe.com": "GitLab credentials missing",
		"problem:readiness:no-quota-reading:windows:codex:codex-work":               "No quota reading yet",
		worktreeCause: "Worktree root is read-only",
	}
	for cause, wantTitle := range wantCauses {
		var state sql.NullString
		var count int
		var dataRaw []byte
		err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state, count, data FROM problem WHERE cause=$1", cause).Scan(&state, &count, &dataRaw)
		if err != nil {
			t.Fatalf("missing readiness problem %s: %v", cause, err)
		}
		if state.String != "open" || count != 1 {
			t.Fatalf("problem %s: state=%q count=%d, want open/1", cause, state.String, count)
		}
		var data readinessProblemData
		if err := json.Unmarshal(dataRaw, &data); err != nil {
			t.Fatalf("problem %s data unmarshal: %v", cause, err)
		}
		if data.Readiness.Title != wantTitle || data.Readiness.Actor == "" || data.Readiness.Remedy == "" || data.Readiness.Href == "" {
			t.Fatalf("problem %s readiness payload incomplete: %+v", cause, data.Readiness)
		}
		if cause == "problem:readiness:forge-credentials:windows:tight:gitlab:gitlab.ufobe.com" && data.Readiness.Href != "/access?item=forge%3Agitlab%7Cgitlab.ufobe.com" {
			t.Fatalf("forge finding href = %q, want forge instance link", data.Readiness.Href)
		}
	}

	// Verify hostWorktreeReadOnly scopes strictly to (project, checkout, harness, bindingName) and never wildcards empty bindingName.
	roCheckout := "/repos/tight-ro"
	entries := []contract.HostReadinessEntry{
		{Project: &proj, Target: &roCheckout, Harness: &harness, Account: &acct, Check: readinessCheckWorktreeWrite, State: contract.ReadinessProbeStateFailed},
	}
	if !hostWorktreeReadOnly(entries, "tight", roCheckout, "claude", "claude-work") {
		t.Fatal("expected worktree read-only refusal for matching tuple")
	}
	if hostWorktreeReadOnly(entries, "tight", "/repos/tight-rw", "claude", "claude-work") {
		t.Fatal("sibling writable checkout on same host/project was refused")
	}
	if hostWorktreeReadOnly(entries, "tight", roCheckout, "claude", "") {
		t.Fatal("unmanaged empty binding wildcard-matched account-scoped failure")
	}
	if hostWorktreeReadOnly(entries, "fleet", roCheckout, "claude", "claude-work") {
		t.Fatal("unrelated project was refused")
	}
	if hostWorktreeReadOnly(entries, "tight", roCheckout, "codex", "codex-work") {
		t.Fatal("unrelated harness/account was refused")
	}
	// Verify bindingSignInExpired remains true after executor reports a failed 15-minute timeout.
	if !bindingSignInExpired(accountBinding{
		Readiness: ptr("login-required"),
		Login:     &contract.AccountLoginPrompt{State: "failed", StartedAt: expiredStart, Text: ptr("login timed out")},
	}, now) {
		t.Fatal("failed timeout login should remain expired")
	}
	if code, _ := ClassifyCauseString(antigravitySandboxMeasuringCause(host)); code != RefusalHostAntigravitySandboxMeasuring {
		t.Fatalf("ClassifyCauseString(measuring) = %q, want %q", code, RefusalHostAntigravitySandboxMeasuring)
	}
	if def, ok := LookupRefusalCause(RefusalHostAntigravitySandboxMeasuring); !ok || def.Class != ClassPassing {
		t.Fatalf("RefusalHostAntigravitySandboxMeasuring class = %+v, want ClassPassing", def)
	}
	if code, _ := ClassifyCauseString("subscription:claude-work:signin-expired"); code != RefusalReadinessSignInExpired {
		t.Fatalf("ClassifyCauseString(signin-expired) = %q, want %q", code, RefusalReadinessSignInExpired)
	}

	// Verify an omitted/not-measured poll holds open readiness Problems instead of clearing them.
	code, reply = e.callJSON(t, "POST", "/api/hosts/poll", contract.PollRequest{
		HostId: host, Platform: contract.PlatformWin32,
		Capabilities: []string{}, Stores: []contract.StoreReport{}, Problems: []contract.EdgeProblem{},
		ProjectRoots: []string{}, GitConnections: []string{}, ActiveExecutions: []string{},
		Readiness: []contract.HostReadinessEntry{
			{Project: &proj, Target: &checkoutTarget, Harness: &harness, Account: &acct, Check: readinessCheckWorktreeWrite, State: contract.ReadinessProbeStateNotMeasured, Since: &now},
		},
	}, headers)
	if code != 200 {
		t.Fatalf("remeasuring poll %d: %v", code, reply)
	}
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return syncReadinessProblems(q, now+500)
	}); err != nil {
		t.Fatal(err)
	}
	var heldState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM problem WHERE cause=$1", worktreeCause).Scan(&heldState); err != nil || heldState != "open" {
		t.Fatalf("worktree-readonly should stay open while remeasuring, got state=%q err=%v", heldState, err)
	}

	// Recovery: sign-in becomes ready, forge + worktree probes pass -> Problems close immediately.
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return accountPut(q, accountRec{
			ID:        "claude-work",
			Name:      "Claude Work",
			Harness:   "claude",
			Intake:    "active",
			ProjectID: ptr("fleet"),
			accountPayload: accountPayload{
				Bindings: []json.RawMessage{jsonBytes(accountBindingOut{
					HostID:    host,
					Binding:   "b1",
					Readiness: "ready",
					Login:     &contract.AccountLoginPrompt{State: "done", StartedAt: expiredStart},
				})},
			},
		})
	}); err != nil {
		t.Fatal(err)
	}
	code, reply = e.callJSON(t, "POST", "/api/hosts/poll", contract.PollRequest{
		HostId: host, Platform: contract.PlatformWin32,
		Capabilities: []string{}, Stores: []contract.StoreReport{}, Problems: []contract.EdgeProblem{},
		ProjectRoots: []string{}, GitConnections: []string{}, ActiveExecutions: []string{},
		Readiness: []contract.HostReadinessEntry{
			{Project: &proj, Check: readinessCheckForgeLogin, Target: &forgeTarget, State: contract.ReadinessProbeStatePassed, CheckedAt: &now},
			{Project: &proj, Target: &checkoutTarget, Harness: &harness, Account: &acct, Check: readinessCheckWorktreeWrite, State: contract.ReadinessProbeStatePassed, CheckedAt: &now},
		},
	}, headers)
	if code != 200 {
		t.Fatalf("recovery poll %d: %v", code, reply)
	}
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return syncReadinessProblems(q, now+1000)
	}); err != nil {
		t.Fatal(err)
	}
	for _, cause := range []string{
		"problem:readiness:signin-expired:windows:claude:claude-work",
		"problem:readiness:forge-credentials:windows:tight:gitlab:gitlab.ufobe.com",
		worktreeCause,
	} {
		var state string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM problem WHERE cause=$1", cause).Scan(&state); err != nil {
			t.Fatalf("problem %s scan: %v", cause, err)
		}
		if !strings.EqualFold(state, "closed") {
			t.Fatalf("recovered problem %s state = %q, want closed", cause, state)
		}
	}
}

func TestReadinessRetirementAndPausedOwnerAvailability(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	secret := e.registerHost(t, host)
	headers := map[string]string{"Authorization": "Bearer " + secret}
	ownerHeaders := e.ownerHeaders()

	const checkoutPath = "/repos/tight"
	var created projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "readiness-retire-create", "id": "tight", "content": doc{
		"settings": doc{
			"id": "tight", "name": "Tight", "contextFiles": []string{"rules.md"},
			"repos": []doc{
				{"id": "app", "remote": "https://github.com/taskqorg/fleet", "forge": "github", "defaultBranch": "main"},
				{"id": "secondary", "remote": "https://gitlab.ufobe.com:8443/team/tight", "forge": "gitlab", "defaultBranch": "main"},
			},
			"environments": []doc{{"hostId": host, "checkoutPath": checkoutPath}},
			"execution":    doc{"forge": true},
		},
		"contextFiles": []doc{{"path": "rules.md", "text": "Tight readiness test."}},
	}}, ownerHeaders, &created)

	now := nowMs()
	proj := "tight"
	harness := "claude"
	acct := "claude-work"
	checkoutTarget := checkoutPath
	forgeTarget := "gitlab:gitlab.ufobe.com:8443"
	causeRO := "worktree-root-readonly"
	causeForge := "forge-credentials-missing"
	code, reply := e.callJSON(t, "POST", "/api/hosts/poll", contract.PollRequest{
		HostId: host, Platform: contract.PlatformWin32,
		Capabilities: []string{}, Stores: []contract.StoreReport{}, Problems: []contract.EdgeProblem{},
		ProjectRoots: []string{}, GitConnections: []string{}, ActiveExecutions: []string{},
		Readiness: []contract.HostReadinessEntry{
			{Project: &proj, Check: readinessCheckForgeLogin, Target: &forgeTarget, State: contract.ReadinessProbeStateFailed, Cause: &causeForge, CheckedAt: &now},
			{Project: &proj, Target: &checkoutTarget, Harness: &harness, Account: &acct, Check: readinessCheckWorktreeWrite, State: contract.ReadinessProbeStateFailed, Cause: &causeRO, CheckedAt: &now},
		},
	}, headers)
	if code != 200 {
		t.Fatalf("poll %d: %v", code, reply)
	}
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return syncReadinessProblems(q, now)
	}); err != nil {
		t.Fatal(err)
	}

	// An omitted readiness report on an online host (e.g., transient error or older executor rollback) must HOLD open Problems for active targets, including custom-port forges.
	code, reply = e.callJSON(t, "POST", "/api/hosts/poll", contract.PollRequest{
		HostId: host, Platform: contract.PlatformWin32,
		Capabilities: []string{}, Stores: []contract.StoreReport{}, Problems: []contract.EdgeProblem{},
		ProjectRoots: []string{}, GitConnections: []string{}, ActiveExecutions: []string{},
		Readiness: []contract.HostReadinessEntry{},
	}, headers)
	if code != 200 {
		t.Fatalf("omitted poll %d: %v", code, reply)
	}
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return syncReadinessProblems(q, now+250)
	}); err != nil {
		t.Fatal(err)
	}
	for _, cause := range []string{
		"problem:readiness:forge-credentials:windows:tight:gitlab:gitlab.ufobe.com:8443",
		"problem:readiness:worktree-readonly:windows:tight:claude:claude-work:" + worktreeCheckoutKey(checkoutPath),
	} {
		var state string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM problem WHERE cause=$1", cause).Scan(&state); err != nil || state != "open" {
			t.Fatalf("active project problem %s should stay open on omitted poll, got state=%q err=%v", cause, state, err)
		}
	}

	// Remove tight's last environment on windows: both project Problems must close immediately.
	var updated projectWriteResult
	e.opInto(t, "project_update", doc{"requestId": "readiness-retire-update", "projectId": "tight", "baseRevision": 1, "content": doc{
		"settings": doc{
			"id": "tight", "name": "Tight", "contextFiles": []string{"rules.md"},
			"repos": []doc{
				{"id": "app", "remote": "https://github.com/taskqorg/fleet", "forge": "github", "defaultBranch": "main"},
				{"id": "secondary", "remote": "https://gitlab.ufobe.com:8443/team/tight", "forge": "gitlab", "defaultBranch": "main"},
			},
			"environments": []doc{},
			"execution":    doc{"forge": true},
		},
		"contextFiles": []doc{{"path": "rules.md", "text": "Tight readiness test."}},
	}}, ownerHeaders, &updated)
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return syncReadinessProblems(q, now+500)
	}); err != nil {
		t.Fatal(err)
	}
	for _, cause := range []string{
		"problem:readiness:forge-credentials:windows:tight:gitlab:gitlab.ufobe.com:8443",
		"problem:readiness:worktree-readonly:windows:tight:claude:claude-work:" + worktreeCheckoutKey(checkoutPath),
	} {
		var state string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM problem WHERE cause=$1", cause).Scan(&state); err != nil {
			t.Fatalf("problem %s scan: %v", cause, err)
		}
		if state != "closed" {
			t.Fatalf("retired project problem %s state = %q, want closed", cause, state)
		}
	}

	// Verify problems_list marks OwnerPaused when the assigned owner bot is paused.
	botID := newID()
	var botSaved contract.BotSettingsSaveReply
	e.opInto(t, "bot_settings_save", doc{
		"botId": botID, "projectId": "tight", "baseRevision": 0,
		"settings": doc{"name": "Duty Bot", "purpose": "Test duty", "profileId": "pm", "duty": doc{"problems": doc{"projects": []string{"tight"}}}},
	}, ownerHeaders, &botSaved)
	var raisedID string
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		var err error
		raisedID, err = problemRaiseID(q, "direct", Problem{
			Cause: "problem:readiness:paused-owner-test", Rule: "placement-defect",
			ProjectID: "tight", Text: "Placement blocked. Action: Check host.",
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var pauseReply contract.BotPauseReply
	e.opInto(t, "bot_pause", doc{"botId": botID, "paused": true}, ownerHeaders, &pauseReply)
	var listed contract.ProblemsListReply
	e.opInto(t, "problems_list", doc{"state": "open", "limit": 50}, ownerHeaders, &listed)
	found := false
	for _, row := range listed.Problems {
		if row.Id == raisedID {
			found = true
			if row.OwnerPaused == nil || !*row.OwnerPaused {
				t.Fatalf("expected OwnerPaused=true for paused bot owner, got %+v", row)
			}
		}
	}
	if !found {
		t.Fatalf("raised problem %s not returned by problems_list", raisedID)
	}

	// Verify envMatchesRepo / readinessReposForEnv matches Access: omitted repo selects all repos, explicitly empty "" selects none unless a repo has ID "".
	reposCfg := runSettings{Repos: []projectRepo{{ID: "main"}, {ID: "secondary"}}}
	if got := readinessReposForEnv(reposCfg, projectEnvironment{HostID: host, Repo: nil}); len(got) != 2 {
		t.Fatalf("omitted repo matched %d repos, want 2", len(got))
	}
	emptyRepo := ""
	if got := readinessReposForEnv(reposCfg, projectEnvironment{HostID: host, Repo: &emptyRepo}); len(got) != 0 {
		t.Fatalf("explicitly empty repo matched %d repos, want 0", len(got))
	}
}
