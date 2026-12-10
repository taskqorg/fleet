package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Requirement (T-FLT-785, owner decision 2026-12-09): every open Problem and every open question has
// an addressee able to act now. Paused, stopped, or silent bot addressees move items to another
// running duty bot if one exists, else to the owner as one grouped notice per root cause via the
// existing critical SLA path. Withdrawn escalations re-raise while their condition still holds, and
// dropped wakes without a trigger are recorded in trigger_log.
func TestReaderAvailabilityPausedSilentAndWithdrawn(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{"problems:watch"}, fn); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	// Create two system duty bots: botA and botB.
	for _, b := range []struct {
		id, name string
		paused   bool
	}{
		{"bot-a", "HAL0", true},
		{"bot-b", "Backup", true},
	} {
		exec(`INSERT INTO bot (id, project_id, director, revision, paused, paused_at, paused_by)
		 VALUES ($1, 'fleet', $2, 1, $3, CASE WHEN $3 THEN now() ELSE NULL END, CASE WHEN $3 THEN $2 ELSE NULL END)`,
			b.id, testOwnerEmail, b.paused)
		exec(`INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you, duty)
		 VALUES ($1, 1, $2, 'Ops', 'pm', '', '', '', 'UTC', true, '{"problems":{"system":true,"projects":["fleet"]}}')`,
			b.id, b.name)
	}

	// 1. Paused addressee with no running fallback duty: two open Problems + one open bot-addressed question
	// produce ONE grouped critical Problem and ONE owner escalation question, without reassigning owner_bot_id.
	exec(`INSERT INTO problem (id, cause, source, text, project_id, owner_bot_id, phase)
	 VALUES ('p-paused-1', 'problem:test:paused-1', 'rules', 'Disk warning 1', 'fleet', 'bot-a', 'new'),
	        ('p-paused-2', 'problem:test:paused-2', 'rules', 'Disk warning 2', 'fleet', 'bot-b', 'new')`)
	exec(`INSERT INTO question (id, kind, project_id, text, addressed_to, asked_at)
	 VALUES ('q-paused-1', 'operator_decision', 'fleet', 'Need PM decision', 'bot:bot-a', now() - interval '5 minutes')`)
	var qCode string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM question WHERE id = 'q-paused-1'`).Scan(&qCode); err != nil {
		t.Fatalf("read question code: %v", err)
	}

	write(problemsWatch)

	var groupedID string
	var qid1 *string
	var groupedText string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT id, text, question_id FROM problem WHERE cause = 'problem:reader-unavailable:paused' AND state = 'open'`,
	).Scan(&groupedID, &groupedText, &qid1); err != nil {
		t.Fatalf("expected grouped paused Problem: %v", err)
	}
	if qid1 == nil || *qid1 == "" {
		t.Fatalf("expected grouped paused Problem to be escalated to owner, text=%q", groupedText)
	}
	if !strings.Contains(groupedText, qCode) || !strings.Contains(groupedText, "2 Problems") {
		t.Fatalf("expected grouped text to mention 2 Problems and %s, got %q", qCode, groupedText)
	}
	// Ownership of p-paused-1 was NOT reassigned while all bots are paused.
	var ownerAfter string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT owner_bot_id FROM problem WHERE id = 'p-paused-1'`).Scan(&ownerAfter); err != nil || ownerAfter != "bot-a" {
		t.Fatalf("expected p-paused-1 to keep owner bot-a, got %q (%v)", ownerAfter, err)
	}
	// Only one grouped owner escalation was created (not one per item).
	var escCount int
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM question WHERE state = 'open' AND addressed_to = $1`, testOwnerEmail,
	).Scan(&escCount); err != nil || escCount != 1 {
		t.Fatalf("expected 1 grouped owner escalation, got %d (%v)", escCount, err)
	}

	// 2. Withdrawn escalation while condition still holds is raised again on the next pass, not dropped.
	write(func(q *Request) error { return questionsWithdraw(q, []string{*qid1}) })
	write(problemsWatch)
	var qid2 *string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT question_id FROM problem WHERE id = $1`, groupedID,
	).Scan(&qid2); err != nil {
		t.Fatalf("read grouped problem after withdrawal: %v", err)
	}
	if qid2 == nil || *qid2 == "" || *qid2 == *qid1 {
		t.Fatalf("expected withdrawn escalation to be re-raised as a new question, old=%v new=%v", qid1, qid2)
	}

	// 3. Dropped wake without a trigger is recorded in trigger_log.
	if err := e.app.store.Write(e.ctx, nil, []string{"bot:bot-a"}, func(q *Request) error {
		b, err := readBotFull(q, "bot-a")
		if err != nil {
			return err
		}
		_, _, _, err = admitBotWake(q, &b, botWakeReq{
			Cause: "needs_you", DedupKey: "blocker-delivery:q-paused-1:k1",
			Thread: "task:t-1", Text: "Delivery merged", SentBy: "Fleet", Source: "trigger",
		})
		return err
	}); err != nil {
		t.Fatalf("admitBotWake write: %v", err)
	}
	var skipCount int
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM trigger_log WHERE bot_id = 'bot-a' AND reason = 'paused' AND trigger_id = 'wake:needs_you'`,
	).Scan(&skipCount); err != nil || skipCount != 1 {
		t.Fatalf("expected 1 logged dropped wake in trigger_log, got %d (%v)", skipCount, err)
	}

	// 4. Resume bot-b (running fallback duty): items on paused bot-a move to running bot-b and grouped Problem closes.
	exec(`UPDATE bot SET paused = false, paused_at = NULL, paused_by = NULL WHERE id = 'bot-b'`)
	write(problemsWatch)

	var movedOwner, movedAddressee, groupedState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT owner_bot_id FROM problem WHERE id = 'p-paused-1'`).Scan(&movedOwner); err != nil || movedOwner != "bot-b" {
		t.Fatalf("expected p-paused-1 to move to running bot-b, got %q (%v)", movedOwner, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT addressed_to FROM question WHERE id = 'q-paused-1'`).Scan(&movedAddressee); err != nil || movedAddressee != "bot:bot-b" {
		t.Fatalf("expected q-paused-1 to move to bot:bot-b, got %q (%v)", movedAddressee, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM problem WHERE id = $1`, groupedID).Scan(&groupedState); err != nil || groupedState != "closed" {
		t.Fatalf("expected grouped paused Problem to close when fallback bot resumed, got %q (%v)", groupedState, err)
	}

	// 5. Silent addressee: bot-b is running, bot-a is paused; age p-paused-2 and q-paused-1 past 30 min with no action.
	// Reset readerMovedAt on q-paused-1 and phase_at on p-paused-2 to simulate 45 minutes of silence by bot-b.
	exec(`UPDATE problem SET opened_at = now() - interval '45 minutes', phase_at = now() - interval '45 minutes' WHERE id = 'p-paused-2'`)
	exec(`UPDATE question SET asked_at = now() - interval '45 minutes', data = data - 'readerMovedAt' WHERE id = 'q-paused-1'`)
	write(problemsWatch)

	var silentText string
	var silentQID *string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT text, question_id FROM problem WHERE cause = 'problem:reader-unavailable:silent' AND state = 'open'`,
	).Scan(&silentText, &silentQID); err != nil {
		t.Fatalf("expected grouped silent Problem: %v", err)
	}
	if silentQID == nil || *silentQID == "" {
		t.Fatalf("expected grouped silent Problem to escalate to owner, text=%q", silentText)
	}
	if !strings.Contains(silentText, "Backup") || !strings.Contains(silentText, qCode) {
		t.Fatalf("expected silent Problem text to name Backup and %s, got %q", qCode, silentText)
	}

	// 6. Resume bot-a so both bots are running: silent items on bot-b move to bot-a once, and do NOT bounce back on the next pass.
	exec(`UPDATE bot SET paused = false, paused_at = NULL, paused_by = NULL WHERE id = 'bot-a'`)
	write(problemsWatch)
	var afterMoveOwner, afterMoveAddr string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT owner_bot_id FROM problem WHERE id = 'p-paused-2'`).Scan(&afterMoveOwner); err != nil || afterMoveOwner != "bot-a" {
		t.Fatalf("expected silent p-paused-2 to move to bot-a, got %q (%v)", afterMoveOwner, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT addressed_to FROM question WHERE id = 'q-paused-1'`).Scan(&afterMoveAddr); err != nil || afterMoveAddr != "bot:bot-a" {
		t.Fatalf("expected silent q-paused-1 to move to bot:bot-a, got %q (%v)", afterMoveAddr, err)
	}
	// Immediate next pass must NOT bounce them back to bot-b.
	write(problemsWatch)
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT owner_bot_id FROM problem WHERE id = 'p-paused-2'`).Scan(&afterMoveOwner); err != nil || afterMoveOwner != "bot-a" {
		t.Fatalf("p-paused-2 bounced back to %q on next pass", afterMoveOwner)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT addressed_to FROM question WHERE id = 'q-paused-1'`).Scan(&afterMoveAddr); err != nil || afterMoveAddr != "bot:bot-a" {
		t.Fatalf("q-paused-1 bounced back to %q on next pass", afterMoveAddr)
	}
}

// Requirement (T-FLT-763 via T-FLT-785): when every action on a current task-recovery Problem is blocked
// or needs evidence and its owner bot is paused, record the blockers and missing evidence in the Problem
// and route it to the owner through the existing escalation.
func TestPausedOwnerTaskRecoveryAllBlockedEscalatesWithEvidence(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{"problems:watch"}, fn); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	exec(`INSERT INTO bot (id, project_id, director, revision, paused, paused_at, paused_by)
	 VALUES ('hal-paused', 'fleet', $1, 1, true, now(), $1)`, testOwnerEmail)
	exec(`INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you, duty)
	 VALUES ('hal-paused', 1, 'HAL0', 'Ops', 'hal0', '', '', '', 'UTC', true, '{"problems":{"system":true,"projects":["fleet"]}}')`)

	// Create an open task with an active running execution so retry, offer, complete_with_gap, and fail are all blocked.
	exec(`INSERT INTO task (id, code, project_id, title, state, directed_by)
	 VALUES ('t-rec-blk', 'T-FLT-999', 'fleet', 'Blocked recovery task', 'in_progress', $1)`, testOwnerEmail)
	exec(`INSERT INTO session (id, project_id, task_id, directed_by) VALUES ('s-rec-blk', 'fleet', 't-rec-blk', $1)`, testOwnerEmail)
	exec(`INSERT INTO execution (id, kind, state, project_id, task_id, session_id, harness, observation, config_ref, data, started_at)
	 VALUES ('e-rec-blk', 'agent_run', 'running', 'fleet', 't-rec-blk', 's-rec-blk', 'codex', 'confirmed', '{}', '{}', now())`)
	exec(`INSERT INTO problem (id, cause, source, project_id, text, data, owner_bot_id, phase)
	 VALUES ('p-rec-blk', 'problem:task-recovery:t-rec-blk:missing_result', 'task-recovery', 'fleet',
	         'Task recovery blocked', '{"taskId":"t-rec-blk","executionId":"e-rec-blk"}', 'hal-paused', 'new')`)

	write(problemsWatch)

	var note string
	var rawData []byte
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT note, data FROM problem WHERE id = 'p-rec-blk'`,
	).Scan(&note, &rawData); err != nil {
		t.Fatalf("read recovery problem: %v", err)
	}
	if !strings.Contains(note, "HAL0 is paused") || !strings.Contains(note, "blocked") {
		t.Fatalf("expected recovery Problem note to record paused owner and blockers, got %q", note)
	}
	var data struct {
		RecoveryBlocked *recoveryBlockedRecord `json:"recoveryBlocked"`
	}
	if err := json.Unmarshal(rawData, &data); err != nil || data.RecoveryBlocked == nil || len(data.RecoveryBlocked.Actions) == 0 {
		t.Fatalf("expected recoveryBlocked retained in problem.data, got %s (%v)", string(rawData), err)
	}

	var escText string
	var escQID *string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT text, question_id FROM problem WHERE cause = 'problem:reader-unavailable:recovery-blocked' AND state = 'open'`,
	).Scan(&escText, &escQID); err != nil {
		t.Fatalf("expected recovery-blocked grouped Problem: %v", err)
	}
	if escQID == nil || *escQID == "" {
		t.Fatalf("expected recovery-blocked Problem to be escalated to owner, text=%q", escText)
	}
}

// Verify hosts_list exposes readiness probe values from host_observation.payload.readiness next to sandboxWriteProof.
func TestHostsListExposesReadinessProbes(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := time.Now().UTC()
	payload := jsonBytes(map[string]any{
		"platform":                       "linux",
		"version":                        "v1.261210.8",
		"antigravitySandboxProbeCurrent": true,
		"antigravitySandboxProbe": map[string]any{
			"state":     "passed",
			"checkedAt": now.UnixMilli(),
		},
		"readiness": []contract.HostReadinessEntry{
			{Check: "worktree-write", Project: ptr("fleet"), State: contract.ReadinessProbeStateFailed, Detail: ptr("read-only root")},
			{Check: "forge-login", Project: ptr("fleet"), State: contract.ReadinessProbeStatePassed},
			{Check: "claude-login", Harness: ptr("claude"), State: contract.ReadinessProbeStatePassed},
		},
	})
	if _, err := e.ownerStore.pool.Exec(e.ctx,
		`INSERT INTO host (id, host_id, state, payload, updated_at) VALUES ('h-ready', 'h-ready', 'active', '{}', $1)`, now); err != nil {
		t.Fatalf("insert host: %v", err)
	}
	if _, err := e.ownerStore.pool.Exec(e.ctx,
		`INSERT INTO host_observation (id, last_seen_at, payload) VALUES ('h-ready', $1, $2)`, now, payload); err != nil {
		t.Fatalf("insert host_observation: %v", err)
	}
	var reply contract.HostsListReply
	e.opInto(t, "hosts_list", map[string]any{}, e.ownerHeaders(), &reply)
	var found *contract.HostRow
	for i := range reply.Hosts {
		if reply.Hosts[i].Id == "h-ready" {
			found = &reply.Hosts[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("host h-ready not found in hosts_list")
	}
	if found.SandboxWriteProof == nil || found.SandboxWriteProof.State != "passed" {
		t.Fatalf("expected sandboxWriteProof passed, got %+v", found.SandboxWriteProof)
	}
	if len(found.Readiness) != 3 || found.Readiness[0].Check != "worktree-write" || found.Readiness[0].State != contract.ReadinessProbeStateFailed {
		t.Fatalf("expected 3 readiness probe entries starting with failed worktree-write, got %+v", found.Readiness)
	}
}

// Replacement bots get a fresh reader window across critical SLA, duty health, and recovery refresh.
func TestReplacementBotGetsFreshReaderWindow(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{"problems:watch"}, fn); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	// Stopped owner bot + live replacement bot that has never run yet.
	exec(`INSERT INTO bot (id, project_id, director, revision) VALUES ('bot-old', 'fleet', $1, 1)`, testOwnerEmail)
	exec(`INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you, duty)
	 VALUES ('bot-old', 1, 'OldBot', 'Ops', 'pm', '', '', '', 'UTC', true, '{"problems":{"system":true,"projects":["fleet"]}}')`)
	exec(`DO $$ BEGIN PERFORM set_config('fleet.deleted', 'on', true); UPDATE bot SET tombstoned_at = now() WHERE id = 'bot-old'; END $$`)

	exec(`INSERT INTO bot (id, project_id, director, revision) VALUES ('bot-rep', 'fleet', $1, 1)`, testOwnerEmail)
	exec(`INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you, duty)
	 VALUES ('bot-rep', 1, 'RepBot', 'Ops', 'pm', '', '', '', 'UTC', true, '{"problems":{"system":true,"projects":["fleet"]}}')`)

	// 1. Aged critical Problem with a withdrawn critical-SLA question owned by tombstoned bot-old.
	exec(`INSERT INTO question (id, project_id, kind, text, asked_by, addressed_to, state, data)
	 VALUES ('q-old-sla', 'fleet', 'operator_decision', 'Critical problem needs your attention.', 'fleet', $1, 'withdrawn',
	         '{"problemId":"p-aged-crit","escalation":"only-you"}')`, testOwnerEmail)
	exec(`INSERT INTO problem (id, cause, source, project_id, text, severity, owner_bot_id, phase, opened_at, phase_at, question_id)
	 VALUES ('p-aged-crit', 'problem:test:aged-crit', 'readiness', 'fleet', 'Aged critical failure', 'critical', 'bot-old', 'new',
	         now() - interval '45 minutes', now() - interval '45 minutes', 'q-old-sla')`)

	write(problemsWatch)
	write(problemsWatch)

	var owner string
	var qid *string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT owner_bot_id, question_id FROM problem WHERE id = 'p-aged-crit'`,
	).Scan(&owner, &qid); err != nil {
		t.Fatalf("read p-aged-crit: %v", err)
	}
	if owner != "bot-rep" {
		t.Fatalf("expected p-aged-crit reassigned to bot-rep, got %q", owner)
	}
	if deref(qid) != "q-old-sla" {
		t.Fatalf("expected withdrawn critical-SLA question NOT re-raised immediately on reassignment, got question_id=%q", deref(qid))
	}
	// Watchdog duty-health must NOT declare bot-rep down on the aged Problem that just moved to it.
	var watchdogCount int
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM problem WHERE source = 'watchdog' AND state = 'open'`,
	).Scan(&watchdogCount); err != nil || watchdogCount != 0 {
		t.Fatalf("expected 0 watchdog duty-outage Problems for fresh replacement bot-rep, got %d (%v)", watchdogCount, err)
	}

	// 2. ProblemRefreshRecovery changing owner records readerMovedAt so replacement gets a fresh window.
	exec(`INSERT INTO problem (id, cause, source, project_id, text, data, owner_bot_id, phase, opened_at, phase_at)
	 VALUES ('p-rec-move', 'problem:task-recovery:t-move:missing_result', 'task-recovery', 'fleet', 'Old recovery',
	         '{"taskId":"t-move"}', 'bot-old', 'new', now() - interval '45 minutes', now() - interval '45 minutes')`)
	write(func(q *Request) error {
		return q.db().ProblemRefreshRecovery(q.ctx(), db.ProblemRefreshRecoveryParams{
			ID: "p-rec-move", Text: "Refreshed recovery", Data: jsonBytes(map[string]any{"taskId": "t-move"}),
			OwnerBotID: ptr("bot-rep"), Wake: true,
		})
	})
	var movedAt *string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT data->>'readerMovedAt' FROM problem WHERE id = 'p-rec-move'`,
	).Scan(&movedAt); err != nil || deref(movedAt) == "" {
		t.Fatalf("expected ProblemRefreshRecovery owner change to record readerMovedAt, got %v (%v)", movedAt, err)
	}
	// Next problemsWatch must NOT treat bot-rep as silent on p-rec-move.
	write(problemsWatch)
	var silentCount int
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM problem WHERE cause = 'problem:reader-unavailable:silent' AND state = 'open'`,
	).Scan(&silentCount); err != nil || silentCount != 0 {
		t.Fatalf("expected 0 silent-reader escalations right after recovery refresh owner change, got %d (%v)", silentCount, err)
	}

	// 3. Withdrawn critical-SLA question WITHOUT owner change (even with fresh phase_at) re-raises immediately.
	exec(`INSERT INTO question (id, project_id, kind, text, asked_by, addressed_to, state, data)
	 VALUES ('q-same-owner-sla', 'fleet', 'operator_decision', 'Critical problem needs your attention.', 'fleet', $1, 'withdrawn',
	         '{"problemId":"p-same-owner-crit","escalation":"only-you"}')`, testOwnerEmail)
	exec(`INSERT INTO problem (id, cause, source, project_id, text, severity, owner_bot_id, phase, opened_at, phase_at, question_id)
	 VALUES ('p-same-owner-crit', 'problem:test:same-owner-crit', 'readiness', 'fleet', 'Same owner critical', 'critical', 'bot-rep', 'working',
	         now() - interval '30 minutes', now(), 'q-same-owner-sla')`)

	// 4. Withdrawn Fleet-authored question with NO escalation field on a normal-severity Problem
	// after a reader handoff (readerMovedAt > asked_at) still re-raises immediately (NULL-safe escalation check).
	exec(`INSERT INTO question (id, project_id, kind, text, asked_by, addressed_to, state, asked_at, data)
	 VALUES ('q-no-esc', 'fleet', 'operator_decision', 'Ordinary fleet decision without escalation metadata.', 'fleet', $1, 'withdrawn',
	         now() - interval '5 minutes', '{"problemId":"p-no-esc"}')`, testOwnerEmail)
	exec(`INSERT INTO problem (id, cause, source, project_id, text, severity, owner_bot_id, phase, opened_at, phase_at, question_id, data)
	 VALUES ('p-no-esc', 'problem:test:no-esc', 'readiness', 'fleet', 'Ordinary decision problem', 'normal', 'bot-rep', 'working',
	         now() - interval '10 minutes', now(), 'q-no-esc', jsonb_build_object('readerMovedAt', now()))`)

	write(problemsWatch)
	var reRaisedSameOwner, reRaisedNoEsc *string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT question_id FROM problem WHERE id = 'p-same-owner-crit'`).Scan(&reRaisedSameOwner); err != nil {
		t.Fatalf("read p-same-owner-crit: %v", err)
	}
	if deref(reRaisedSameOwner) == "" || deref(reRaisedSameOwner) == "q-same-owner-sla" {
		t.Fatalf("expected withdrawn critical-SLA without owner change to re-raise immediately, got %q", deref(reRaisedSameOwner))
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT question_id FROM problem WHERE id = 'p-no-esc'`).Scan(&reRaisedNoEsc); err != nil {
		t.Fatalf("read p-no-esc: %v", err)
	}
	if deref(reRaisedNoEsc) == "" || deref(reRaisedNoEsc) == "q-no-esc" {
		t.Fatalf("expected withdrawn Fleet-authored question without escalation field to re-raise immediately, got %q", deref(reRaisedNoEsc))
	}
}
