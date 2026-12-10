package main

import (
	"encoding/json"
	"errors"
	"fmt"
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

	// Create two system duty bots paused by the burst breaker (not a person) so grouped critical escalation fires.
	for _, b := range []struct {
		id, name string
		paused   bool
	}{
		{"bot-a", "HAL0", true},
		{"bot-b", "Backup", true},
	} {
		exec(`INSERT INTO bot (id, project_id, director, revision, paused, paused_at, paused_by)
		 VALUES ($1, 'fleet', $2, 1, $3, CASE WHEN $3 THEN now() ELSE NULL END, CASE WHEN $3 THEN 'fleet' ELSE NULL END)`,
			b.id, testOwnerEmail, b.paused)
		exec(`INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you, duty)
		 VALUES ($1, 1, $2, 'Ops', 'pm', '', '', '', 'UTC', true, '{"problems":{"system":true,"projects":["fleet"]}}')`,
			b.id, b.name)
	}

	// 1. Paused addressee with no running fallback duty: two open Problems + one open bot-addressed question
	// produce ONE grouped unowned normal reader-watch Problem and ZERO owner questions (D4), without reassigning owner_bot_id.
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

	var groupedID, groupedSeverity string
	var qid1, groupedOwner *string
	var groupedText string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT id, text, question_id, owner_bot_id, severity FROM problem WHERE cause = 'problem:reader-unavailable:paused' AND state = 'open'`,
	).Scan(&groupedID, &groupedText, &qid1, &groupedOwner, &groupedSeverity); err != nil {
		t.Fatalf("expected grouped paused Problem: %v", err)
	}
	if qid1 != nil || groupedOwner != nil || groupedSeverity != "normal" {
		t.Fatalf("reader-watch must be unowned normal with no owner question (D4): qid=%v owner=%v severity=%q", qid1, groupedOwner, groupedSeverity)
	}
	if !strings.Contains(groupedText, qCode) || !strings.Contains(groupedText, "2 Problems") {
		t.Fatalf("expected grouped text to mention 2 Problems and %s, got %q", qCode, groupedText)
	}
	// Ownership of p-paused-1 was NOT reassigned while all bots are paused.
	var ownerAfter string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT owner_bot_id FROM problem WHERE id = 'p-paused-1'`).Scan(&ownerAfter); err != nil || ownerAfter != "bot-a" {
		t.Fatalf("expected p-paused-1 to keep owner bot-a, got %q (%v)", ownerAfter, err)
	}
	// Zero owner escalations created by reader-watch (D4).
	var escCount int
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM question WHERE state = 'open' AND addressed_to = $1`, testOwnerEmail,
	).Scan(&escCount); err != nil || escCount != 0 {
		t.Fatalf("expected 0 owner escalations from reader-watch, got %d (%v)", escCount, err)
	}

	// 2. Dropped wake without a trigger is recorded in trigger_log.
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
	if silentQID != nil {
		t.Fatalf("reader-watch silent Problem must not create an owner question (D4), got %v", silentQID)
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
	 VALUES ('hal-paused', 'fleet', $1, 1, true, now(), 'fleet')`, testOwnerEmail)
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

	var note, work string
	var rawData []byte
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT note, work, data FROM problem WHERE id = 'p-rec-blk'`,
	).Scan(&note, &work, &rawData); err != nil {
		t.Fatalf("read recovery problem: %v", err)
	}
	if !strings.Contains(note, "HAL0 is paused") || !strings.Contains(note, "blocked") {
		t.Fatalf("expected recovery Problem note to record paused owner and blockers, got %q", note)
	}
	if !strings.HasPrefix(work, "T-") {
		t.Fatalf("expected no-eligible-action Problem to link a held task as work (D4), got %q", work)
	}
	var heldState, heldReason, heldProject string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce(pause_reason,''), project_id FROM task WHERE code = $1`, work).
		Scan(&heldState, &heldReason, &heldProject); err != nil || heldState != "paused" || heldReason != "held" || heldProject != ciProject {
		t.Fatalf("held task for no-eligible-action Problem: state=%q reason=%q project=%q (%v)", heldState, heldReason, heldProject, err)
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
	if escQID != nil {
		t.Fatalf("recovery-blocked reader-watch Problem must not create an owner question (D4), got %v", escQID)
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

// Requirement (T-FLT-789, owner decision 2026-12-10):
//  1. A bot paused by a person raises no owner question about its backlog; its Problem updates in place
//     (count, items, first and last seen). A critical item past its deadline may still be asked naming that item.
//  2. One open owner question per cause (via question.cause): a count/text change updates in place, keeps the
//     same code and sends no new notification; question text holds no volatile numbers. A new cause creates a
//     new question; a reopen after clear notifies once.
//  3. An answer to a withdrawn or replaced question for the same cause redirects to the current open question.
//  4. HAL0 replay (counts 64, 65, 66, 67, 65): zero questions while paused by a person, one question when
//     paused by the system (fleet:burst).
func TestOneCauseOneQuestionAndHAL0Replay(t *testing.T) {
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
	 VALUES ('hal0', 'fleet', $1, 1, true, now(), $1)`, testOwnerEmail)
	exec(`INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you, duty)
	 VALUES ('hal0', 1, 'HAL0', 'Ops', 'hal0', '', '', '', 'UTC', true, '{"problems":{"system":true,"projects":["fleet"]}}')`)

	setBacklog := func(n int) {
		t.Helper()
		exec(`DELETE FROM problem WHERE cause LIKE 'problem:hal0-replay:%'`)
		for i := 1; i <= n; i++ {
			id := fmt.Sprintf("p-hal0-%02d", i)
			cause := fmt.Sprintf("problem:hal0-replay:%02d", i)
			exec(`INSERT INTO problem (id, cause, source, text, project_id, owner_bot_id, phase)
			 VALUES ($1, $2, 'rules', 'Backlog item', 'fleet', 'hal0', 'new')`, id, cause)
		}
	}

	// Part A: HAL0 timeline replay (counts 64, 65, 66, 67, 65) while paused by a person -> 0 questions, Problem count updates.
	timeline := []int{64, 65, 66, 67, 65}
	var pausedProblemID string
	var firstOpenedAt time.Time
	for i, n := range timeline {
		setBacklog(n)
		write(problemsWatch)

		var qCount int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE addressed_to = $1`, testOwnerEmail).Scan(&qCount); err != nil || qCount != 0 {
			t.Fatalf("step %d (count=%d, person-paused): expected 0 owner questions, got %d (%v)", i, n, qCount, err)
		}
		var id, severity string
		var count int
		var openedAt, seenAt time.Time
		if err := e.ownerStore.pool.QueryRow(e.ctx,
			`SELECT id, severity, count, opened_at, seen_at FROM problem WHERE cause = 'problem:reader-unavailable:paused' AND state = 'open'`,
		).Scan(&id, &severity, &count, &openedAt, &seenAt); err != nil {
			t.Fatalf("step %d: expected open paused Problem: %v", i, err)
		}
		if severity != "normal" {
			t.Fatalf("step %d: expected normal severity for person-paused Problem, got %q", i, severity)
		}
		if count != n {
			t.Fatalf("step %d: expected Problem count=%d, got %d", i, n, count)
		}
		if i == 0 {
			pausedProblemID, firstOpenedAt = id, openedAt
		} else if id != pausedProblemID || !openedAt.Equal(firstOpenedAt) {
			t.Fatalf("step %d: expected same Problem row in place (id=%s opened=%v), got id=%s opened=%v", i, pausedProblemID, firstOpenedAt, id, openedAt)
		}
	}

	// Part B: Critical-past-deadline exception while paused by a person -> asks at most one question naming that item.
	exec(`INSERT INTO problem (id, cause, source, text, project_id, owner_bot_id, severity, phase, opened_at, phase_at)
	 VALUES ('p-hal0-crit', 'problem:hal0:critical-disk', 'rules', 'Disk full on pds18', 'fleet', 'hal0', 'critical', 'new',
	         now() - interval '30 minutes', now() - interval '30 minutes')`)
	write(problemsWatch)
	var critQID, critCode, critCause, critText string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT q.id, q.code, coalesce(q.cause, ''), q.text FROM problem p JOIN question q ON q.id = p.question_id
		 WHERE p.id = 'p-hal0-crit' AND q.state = 'open'`,
	).Scan(&critQID, &critCode, &critCause, &critText); err != nil {
		t.Fatalf("expected critical-past-deadline item to ask one question while bot paused by person: %v", err)
	}
	var critSeq int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT seq FROM problem WHERE id = 'p-hal0-crit'`).Scan(&critSeq); err != nil {
		t.Fatalf("read p-hal0-crit seq: %v", err)
	}
	critProbCode := problemCode(critSeq)
	if critCause != "problem:hal0:critical-disk" || !strings.Contains(critText, critProbCode) {
		t.Fatalf("expected critical item question to carry cause and item code %s, cause=%q text=%q", critProbCode, critCause, critText)
	}
	// Running another pass must keep the same question without creating another.
	write(problemsWatch)
	var critTotal int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE cause = 'problem:hal0:critical-disk'`).Scan(&critTotal); err != nil || critTotal != 1 {
		t.Fatalf("expected exactly 1 question for critical item cause, got %d (%v)", critTotal, err)
	}
	// Answering the critical item while the owner bot is still paused must NOT re-ask even after 15m pass.
	var critAnswered contract.QuestionRow
	e.opInto(t, "questions_answer", doc{"questionId": critQID, "answer": "Freed disk space"}, e.ownerHeaders(), &critAnswered)
	exec(`UPDATE problem SET phase_at = now() - interval '30 minutes' WHERE id = 'p-hal0-crit'`)
	write(problemsWatch)
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE cause = 'problem:hal0:critical-disk'`).Scan(&critTotal); err != nil || critTotal != 1 {
		t.Fatalf("expected no re-ask after answering critical item on paused bot, got %d (%v)", critTotal, err)
	}
	// Clean up critical item before non-person pause replay.
	exec(`UPDATE problem SET state = 'closed', closed_at = now(), close_reason = 'cleared' WHERE id = 'p-hal0-crit'`)

	// Part C: HAL0 timeline replay (counts 64, 65, 66, 67, 65) when pause is NOT set by a person (fleet:burst)
	// -> D4: reader-watch updates the grouped Problem in place and creates ZERO owner questions.
	exec(`UPDATE bot SET paused_by = 'fleet:burst' WHERE id = 'hal0'`)
	exec(`INSERT INTO problem (id, cause, source, text, project_id, severity, phase, data)
	 VALUES ('p-burst-hal0', 'burst:hal0', 'breaker', 'HAL0 burst pause', 'fleet', 'normal', 'new',
	         jsonb_build_object('bot', 'hal0', 'pausedAt', to_char(now() at time zone 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), 'coolMinutes', 30))`)
	for i, n := range timeline {
		setBacklog(n)
		write(problemsWatch)

		var totalForCause int
		if err := e.ownerStore.pool.QueryRow(e.ctx,
			`SELECT count(*) FROM question WHERE cause = 'problem:reader-unavailable:paused'`,
		).Scan(&totalForCause); err != nil || totalForCause != 0 {
			t.Fatalf("burst step %d (count=%d): expected 0 owner questions for reader-watch paused cause (D4), got %d (%v)", i, n, totalForCause, err)
		}
	}

	// Part D: Non-reader-watch critical Problem creates one owner question; reopen after clear creates one new question,
	// and answering a replaced/withdrawn question for the same cause redirects to the current open question.
	exec(`INSERT INTO problem (id, cause, source, text, project_id, severity, phase, opened_at, phase_at)
	 VALUES ('p-new-cause', 'problem:test:new-cause', 'rules', 'ClickHouse unreachable', 'fleet', 'critical', 'new',
	         now() - interval '20 minutes', now() - interval '20 minutes')`)
	write(problemsWatch)
	var newCauseQID string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT id FROM question WHERE cause = 'problem:test:new-cause' AND state = 'open'`,
	).Scan(&newCauseQID); err != nil || newCauseQID == "" {
		t.Fatalf("expected new cause to create a new question, got %q (%v)", newCauseQID, err)
	}
	// Clear the paused backlog so problem:reader-unavailable:paused closes, then reopen.
	setBacklog(0)
	write(problemsWatch)
	var closedState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM problem WHERE id = $1`, pausedProblemID).Scan(&closedState); err != nil || closedState != "closed" {
		t.Fatalf("expected paused Problem to close when backlog cleared, got %q (%v)", closedState, err)
	}
	setBacklog(2)
	write(problemsWatch)
	var reopenedCount int
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count FROM problem WHERE cause = 'problem:reader-unavailable:paused' AND state = 'open'`,
	).Scan(&reopenedCount); err != nil || reopenedCount != 2 {
		t.Fatalf("expected reopened reader-watch Problem count=2, got %d (%v)", reopenedCount, err)
	}

	// Part E: Answer sent to a replaced/withdrawn question for the same cause redirects to the current open question.
	exec(`UPDATE problem SET state = 'closed', closed_at = now(), close_reason = 'cleared' WHERE id = 'p-new-cause'`)
	exec(`UPDATE question SET state = 'withdrawn', updated_at = now() WHERE id = $1`, newCauseQID)
	exec(`UPDATE problem SET state = 'open', closed_at = NULL, close_reason = NULL, reopened = reopened + 1, question_id = NULL, phase = 'new', phase_at = now() - interval '20 minutes' WHERE id = 'p-new-cause'`)
	write(problemsWatch)
	var reopenedQID string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT id FROM question WHERE cause = 'problem:test:new-cause' AND state = 'open'`,
	).Scan(&reopenedQID); err != nil || reopenedQID == "" || reopenedQID == newCauseQID {
		t.Fatalf("expected reopen after clear to create one new question, old=%q new=%q (%v)", newCauseQID, reopenedQID, err)
	}
	var answered contract.QuestionRow
	e.opInto(t, "questions_answer", doc{"questionId": newCauseQID, "answer": "Investigating ClickHouse"}, e.ownerHeaders(), &answered)
	if answered.Id != reopenedQID || answered.State != "answered" || deref(answered.Answer) != "Investigating ClickHouse" {
		t.Fatalf("expected answer to replaced question %s to land on current %s, got %+v", newCauseQID, reopenedQID, answered)
	}

	// Part F: Any lingering open question on a reader-watch Problem is withdrawn on the next pass (D4).
	exec(`INSERT INTO question (id, kind, project_id, text, asked_by, addressed_to, state, data)
	 VALUES ('q-rw-lingering', 'operator_decision', 'fleet', 'Legacy reader-watch ask', 'fleet', $1, 'open', jsonb_build_object('problemId', $2::text))`, testOwnerEmail, pausedProblemID)
	write(problemsWatch)
	var lingeringState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text FROM question WHERE id = 'q-rw-lingering'`).Scan(&lingeringState); err != nil || lingeringState != "withdrawn" {
		t.Fatalf("expected lingering reader-watch question to be withdrawn (D4), got %q (%v)", lingeringState, err)
	}
	exec(`INSERT INTO bot (id, project_id, director, revision, paused, paused_at, paused_by)
	 VALUES ('hal1', 'fleet', $1, 1, true, now(), $1)`, testOwnerEmail)
	exec(`INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you, duty)
	 VALUES ('hal1', 1, 'PersonBot', 'Ops', 'hal0', '', '', '', 'UTC', true, '{"problems":{"system":false,"projects":["fleet"]}}')`)
	exec(`UPDATE bot SET paused_by = $1 WHERE id = 'hal0'`, testOwnerEmail)
	exec(`UPDATE problem SET state = 'closed', closed_at = now(), close_reason = 'cleared' WHERE id = 'p-burst-hal0'`)

	// Part G: Regression checks for optionless->options 409, repeat-escalation Telegram suppression,
	// and routine refresh preserving ordinary Fleet-authored normal-severity questions.
	exec(`INSERT INTO problem (id, cause, source, text, project_id, owner_bot_id, phase, severity)
	 VALUES ('p-normal-guard', 'problem:test:normal-guard', 'rules', 'Normal problem v1', 'fleet', 'hal1', 'working', 'normal')`)
	var normalQID string
	write(func(q *Request) error {
		p, err := q.db().ProblemGet(q.ctx(), "p-normal-guard")
		if err != nil {
			return err
		}
		reply, err := createProblemDecision(q, p, questionAsk{
			Kind: "operator_decision", Text: "Ordinary prompt", AskedBy: ptr("fleet"), ProjectID: "fleet",
			Data: jsonBytes(map[string]any{"problemId": p.ID}),
		}, testOwnerEmail)
		if err != nil {
			return err
		}
		normalQID = reply.QuestionId
		// Adding options onto an optionless open question must fail with 409.
		p, _ = q.db().ProblemGet(q.ctx(), "p-normal-guard")
		_, optErr := createProblemDecision(q, p, questionAsk{
			Kind: "operator_decision", Text: "Now with options", AskedBy: ptr("fleet"), ProjectID: "fleet",
			Options: jsonBytes([]string{"A", "B"}),
			Data:    jsonBytes(map[string]any{"problemId": p.ID}),
		}, testOwnerEmail)
		var he *HTTPError
		if !errors.As(optErr, &he) || he.Code != 409 {
			t.Fatalf("expected 409 when adding options to optionless open question, got %v", optErr)
		}
		// Routine refresh on a normal Problem must not overwrite an ordinary Fleet-authored prompt.
		if err := syncGenericProblemQuestionText(q, p.ID, true); err != nil {
			return err
		}
		qu, err := q.db().TaskQuestion(q.ctx(), normalQID)
		if err != nil {
			return err
		}
		if qu.Text != "Ordinary prompt" {
			t.Fatalf("expected routine refresh to preserve ordinary prompt, got %q", qu.Text)
		}
		return nil
	})
	// Answer the normal Problem question (clears problem.question_id), then escalate the same open Problem again:
	// the new question must set suppressTelegram=true so no second outbound notification fires.
	e.opInto(t, "questions_answer", doc{"questionId": normalQID, "answer": "Noted"}, e.ownerHeaders(), &answered)
	var secondNormalQID string
	write(func(q *Request) error {
		p, err := q.db().ProblemGet(q.ctx(), "p-normal-guard")
		if err != nil {
			return err
		}
		reply, err := createProblemDecision(q, p, questionAsk{
			Kind: "operator_decision", Text: "Follow-up prompt", AskedBy: ptr("fleet"), ProjectID: "fleet",
			Data: jsonBytes(map[string]any{"problemId": p.ID}),
		}, testOwnerEmail)
		if err != nil {
			return err
		}
		secondNormalQID = reply.QuestionId
		return nil
	})
	var suppressed string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'suppressTelegram', '') FROM question WHERE id = $1`, secondNormalQID).Scan(&suppressed); err != nil || suppressed != "true" {
		t.Fatalf("expected repeat escalation on still-open normal problem to set suppressTelegram=true, got %q (%v)", suppressed, err)
	}
	// Successful in-place update on a reopened Problem must preserve notifyCycle/notifySeverity,
	// so answering and re-escalating in that reopened cycle still suppresses Telegram.
	exec(`UPDATE problem SET reopened = 1, question_id = NULL WHERE id = 'p-normal-guard'`)
	exec(`UPDATE question SET state = 'withdrawn' WHERE id = $1`, secondNormalQID)
	var reopenedNormalQID string
	write(func(q *Request) error {
		p, err := q.db().ProblemGet(q.ctx(), "p-normal-guard")
		if err != nil {
			return err
		}
		reply, err := createProblemDecision(q, p, questionAsk{
			Kind: "operator_decision", Text: "Reopened prompt v1", AskedBy: ptr("fleet"), ProjectID: "fleet",
			Data: jsonBytes(map[string]any{"problemId": p.ID}),
		}, testOwnerEmail)
		if err != nil {
			return err
		}
		reopenedNormalQID = reply.QuestionId
		// Update in place with fresh data lacking notifyCycle/notifySeverity.
		p, _ = q.db().ProblemGet(q.ctx(), "p-normal-guard")
		if _, err := createProblemDecision(q, p, questionAsk{
			Kind: "operator_decision", Text: "Reopened prompt v2", AskedBy: ptr("fleet"), ProjectID: "fleet",
			Data: jsonBytes(map[string]any{"problemId": p.ID}),
		}, testOwnerEmail); err != nil {
			return err
		}
		return nil
	})
	e.opInto(t, "questions_answer", doc{"questionId": reopenedNormalQID, "answer": "Noted again"}, e.ownerHeaders(), &answered)
	var reopenedRepeatQID string
	write(func(q *Request) error {
		p, err := q.db().ProblemGet(q.ctx(), "p-normal-guard")
		if err != nil {
			return err
		}
		reply, err := createProblemDecision(q, p, questionAsk{
			Kind: "operator_decision", Text: "Reopened follow-up", AskedBy: ptr("fleet"), ProjectID: "fleet",
			Data: jsonBytes(map[string]any{"problemId": p.ID}),
		}, testOwnerEmail)
		if err != nil {
			return err
		}
		reopenedRepeatQID = reply.QuestionId
		return nil
	})
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'suppressTelegram', '') FROM question WHERE id = $1`, reopenedRepeatQID).Scan(&suppressed); err != nil || suppressed != "true" {
		t.Fatalf("expected in-place update on reopened problem to preserve notifyCycle and suppress repeat alert, got %q (%v)", suppressed, err)
	}
	// Rising from normal to critical while an open normal-severity question exists must fire one fresh critical alert.
	exec(`UPDATE problem SET severity = 'critical' WHERE id = 'p-normal-guard'`)
	var criticalRiseQID string
	write(func(q *Request) error {
		p, err := q.db().ProblemGet(q.ctx(), "p-normal-guard")
		if err != nil {
			return err
		}
		reply, err := createProblemDecision(q, p, questionAsk{
			Kind: "operator_decision", Text: "Now critical", AskedBy: ptr("fleet"), ProjectID: "fleet",
			Data: jsonBytes(map[string]any{"problemId": p.ID}),
		}, testOwnerEmail)
		if err != nil {
			return err
		}
		criticalRiseQID = reply.QuestionId
		return nil
	})
	var riseSuppressed, riseSeverity string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT coalesce(data->>'suppressTelegram', ''), coalesce(data->>'notifySeverity', '') FROM question WHERE id = $1`, criticalRiseQID,
	).Scan(&riseSuppressed, &riseSeverity); err != nil || riseSuppressed == "true" || riseSeverity != "critical" {
		t.Fatalf("expected rise to critical to create a non-suppressed critical question, got suppressed=%q severity=%q (%v)", riseSuppressed, riseSeverity, err)
	}
	// Pre-existing open card lacking notifySeverity on a normal Problem that rises to critical via ProblemObserve
	// must be picked up by the watchdog (problemsWatch) and replaced with a fresh critical notification.
	exec(`INSERT INTO problem (id, cause, source, text, project_id, phase, phase_at, severity)
	 VALUES ('p-legacy-rise', 'problem:test:legacy-rise', 'rules', 'Legacy normal problem', 'fleet', 'new', now() - interval '2 hours', 'normal')`)
	exec(`INSERT INTO question (id, kind, project_id, text, asked_by, addressed_to, state, cause, asked_at, data)
	 VALUES ('q-legacy-rise', 'operator_decision', 'fleet', 'Legacy card', 'fleet', $1, 'open', 'problem:test:legacy-rise', now() - interval '1 hour', '{"problemId":"p-legacy-rise"}')`, testOwnerEmail)
	exec(`UPDATE problem SET question_id = 'q-legacy-rise' WHERE id = 'p-legacy-rise'`)
	write(func(q *Request) error {
		return q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{
			ID: "p-legacy-rise", Severity: ptr(string(contract.ProblemSeverityCritical)),
		})
	})
	write(problemsWatch)
	var legacyNewQID, legacyNewSuppressed, legacyNewSeverity string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT q.id, coalesce(q.data->>'suppressTelegram', ''), coalesce(q.data->>'notifySeverity', '')
		 FROM problem p JOIN question q ON q.id = p.question_id
		 WHERE p.id = 'p-legacy-rise' AND q.state = 'open'`,
	).Scan(&legacyNewQID, &legacyNewSuppressed, &legacyNewSeverity); err != nil || legacyNewQID == "q-legacy-rise" || legacyNewSuppressed == "true" || legacyNewSeverity != "critical" {
		t.Fatalf("expected watchdog to replace pre-existing card on rise to critical with fresh alert, got id=%q suppressed=%q severity=%q (%v)", legacyNewQID, legacyNewSuppressed, legacyNewSeverity, err)
	}
	// A card withdrawn while its Telegram outbox row is still pending (not yet sent) must NOT suppress its replacement.
	exec(`INSERT INTO problem (id, cause, source, text, project_id, phase, severity)
	 VALUES ('p-undelivered', 'problem:test:undelivered', 'rules', 'Undelivered problem', 'fleet', 'working', 'normal')`)
	exec(`INSERT INTO question (id, kind, project_id, text, asked_by, addressed_to, state, cause, data)
	 VALUES ('q-undelivered-1', 'operator_decision', 'fleet', 'Withdrawn before send', 'fleet', $1, 'withdrawn', 'problem:test:undelivered', '{"problemId":"p-undelivered","notifyCycle":0,"notifySeverity":"normal"}')`, testOwnerEmail)
	exec(`INSERT INTO telegram_outbox (id, chat_id, kind, text, state)
	 VALUES ('qp:q-undelivered-1', 1001, 'text', 'Pending card', 'pending')`)
	var undeliveredReplacementID string
	write(func(q *Request) error {
		p, err := q.db().ProblemGet(q.ctx(), "p-undelivered")
		if err != nil {
			return err
		}
		reply, err := createProblemDecision(q, p, questionAsk{
			Kind: "operator_decision", Text: "Replacement after pending withdrawal", AskedBy: ptr("fleet"), ProjectID: "fleet",
			Data: jsonBytes(map[string]any{"problemId": p.ID}),
		}, testOwnerEmail)
		if err != nil {
			return err
		}
		undeliveredReplacementID = reply.QuestionId
		return nil
	})
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'suppressTelegram', '') FROM question WHERE id = $1`, undeliveredReplacementID).Scan(&suppressed); err != nil || suppressed == "true" {
		t.Fatalf("expected replacement after pending-outbox withdrawal to allow Telegram alert, got suppressed=%q (%v)", suppressed, err)
	}
	// A second rise to critical in the same open cycle (after dropping to normal) while the first critical
	// card is STILL OPEN must be picked up by problemsWatch, fire one fresh alert, and stay stable on the next pass.
	exec(`INSERT INTO telegram_outbox (id, chat_id, kind, text, state)
	 VALUES ('qp:' || $1, 1001, 'text', 'First critical card', 'sent')`, legacyNewQID)
	write(func(q *Request) error {
		if err := q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{
			ID: "p-legacy-rise", Severity: ptr(string(contract.ProblemSeverityNormal)),
		}); err != nil {
			return err
		}
		// Intervening ProblemMissed data replacement must preserve criticalRiseSeq.
		if err := q.db().ProblemMissed(q.ctx(), db.ProblemMissedParams{
			ID: "p-legacy-rise", Misses: 1, Data: jsonBytes(map[string]any{"telemetry": "missing"}),
		}); err != nil {
			return err
		}
		return q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{
			ID: "p-legacy-rise", Severity: ptr(string(contract.ProblemSeverityCritical)),
		})
	})
	write(problemsWatch)
	var secondRiseQID string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT q.id, coalesce(q.data->>'suppressTelegram', '')
		 FROM problem p JOIN question q ON q.id = p.question_id
		 WHERE p.id = 'p-legacy-rise' AND q.state = 'open'`,
	).Scan(&secondRiseQID, &suppressed); err != nil || secondRiseQID == legacyNewQID || suppressed == "true" {
		t.Fatalf("expected problemsWatch to replace still-open first critical card on second rise with fresh alert, got id=%q suppressed=%q (%v)", secondRiseQID, suppressed, err)
	}
	// Next watchdog pass must keep the new card without churning it.
	write(problemsWatch)
	var stableSecondRiseQID string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT q.id FROM problem p JOIN question q ON q.id = p.question_id WHERE p.id = 'p-legacy-rise' AND q.state = 'open'`,
	).Scan(&stableSecondRiseQID); err != nil || stableSecondRiseQID != secondRiseQID {
		t.Fatalf("expected next watchdog pass to keep %q, got %q (%v)", secondRiseQID, stableSecondRiseQID, err)
	}
	// A pending room card (q:<id>) whose question was withdrawn before send must be dropped at send time.
	exec(`INSERT INTO telegram_outbox (id, chat_id, kind, text, state)
	 VALUES ('q:q-undelivered-1', 1001, 'text', 'Withdrawn room card', 'pending')`)
	write(func(q *Request) error {
		return telegramSendStep(q, time.Now().UTC(), &kitClaim{Key: "q:q-undelivered-1"})
	})
	var droppedCount int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM telegram_outbox WHERE id = 'q:q-undelivered-1'`).Scan(&droppedCount); err != nil || droppedCount != 0 {
		t.Fatalf("expected withdrawn room card outbox row to be dropped at send time, count=%d (%v)", droppedCount, err)
	}
	// Overlap settlement checks for an in-flight room card (q:q-undelivered-1):
	// 1) While send-in-flight is active, the replacement is NOT permanently muted (suppressTelegram != true)
	//    but is deferred by TelegramPrivateDecisions until the old attempt settles.
	// 2) After a definite refusal (fence cleared, retry drops withdrawn row), the replacement becomes eligible.
	// 3) After an unconfirmed send (state = 'unknown'), ProblemNotifiedInCycle suppresses any duplicate.
	exec(`INSERT INTO telegram_outbox (id, chat_id, kind, text, state, error)
	 VALUES ('q:q-undelivered-1', 1001, 'text', 'In-flight room card', 'pending', 'send-in-flight:')`)
	write(func(q *Request) error {
		cards, err := q.db().TelegramPrivateDecisions(q.ctx(), db.TelegramPrivateDecisionsParams{})
		if err != nil {
			return err
		}
		for _, c := range cards {
			if c.ID == undeliveredReplacementID {
				t.Fatalf("expected replacement %s to be deferred while sibling q: card is send-in-flight", undeliveredReplacementID)
			}
		}
		return nil
	})
	// Definite refusal clears send-in-flight; retry drops withdrawn row -> replacement becomes eligible.
	exec(`UPDATE telegram_outbox SET error = '429 retry' WHERE id = 'q:q-undelivered-1'`)
	write(func(q *Request) error {
		if err := telegramSendStep(q, time.Now().UTC(), &kitClaim{Key: "q:q-undelivered-1"}); err != nil {
			return err
		}
		cards, err := q.db().TelegramPrivateDecisions(q.ctx(), db.TelegramPrivateDecisionsParams{})
		if err != nil {
			return err
		}
		found := false
		for _, c := range cards {
			if c.ID == undeliveredReplacementID {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected replacement %s to become eligible after definite refusal dropped withdrawn sibling", undeliveredReplacementID)
		}
		return nil
	})
	// Link owner to chat 1001 so qp: private dispatch is otherwise eligible (control before sibling settlement).
	exec(`INSERT INTO telegram_person (email, telegram_user_id, username, language)
	 VALUES ($1, 1001, 'owner', 'en') ON CONFLICT (email) DO UPDATE SET telegram_user_id = 1001`, testOwnerEmail)
	exec(`INSERT INTO telegram_outbox (id, chat_id, kind, text, state)
	 VALUES ('qp:' || $1, 1001, 'text', 'Eligible replacement private card', 'pending')`, undeliveredReplacementID)
	write(func(q *Request) error {
		c := &kitClaim{Key: "qp:" + undeliveredReplacementID}
		if err := telegramSendStep(q, time.Now().UTC(), c); err != nil {
			return err
		}
		if c.Call == nil {
			t.Fatalf("control failed: eligible private card %s did not reach send fence before sibling settled", undeliveredReplacementID)
		}
		return nil
	})
	// Reset qp: row to unfenced pending, then settle the sibling as 'unknown':
	// 1) ProblemNotifiedInCycle reports true (preventing duplicates).
	// 2) Explicit question_id lookup in TelegramPrivateDecisions STILL returns the replacement for tap/reply handling.
	// 3) Both q: room dispatch and qp: private dispatch drop the replacement without invoking Telegram.
	exec(`UPDATE telegram_outbox SET error = NULL WHERE id = 'qp:' || $1`, undeliveredReplacementID)
	exec(`INSERT INTO telegram_outbox (id, chat_id, kind, text, state, error)
	 VALUES ('q:q-undelivered-1', 1001, 'text', 'Unconfirmed room card', 'unknown', 'interrupted')`)
	exec(`INSERT INTO telegram_outbox (id, chat_id, kind, text, state)
	 VALUES ('q:' || $1, 1001, 'text', 'Queued replacement room card', 'pending')`, undeliveredReplacementID)
	var unknownNotified bool
	write(func(q *Request) error {
		var err error
		unknownNotified, err = q.db().ProblemNotifiedInCycle(q.ctx(), db.ProblemNotifiedInCycleParams{
			ProblemID: "p-undelivered", Reopened: 0, Severity: string(contract.ProblemSeverityNormal),
		})
		if err != nil {
			return err
		}
		// Explicit question_id lookup must still find the replacement for Telegram answer handling.
		rows, err := q.db().TelegramPrivateDecisions(q.ctx(), db.TelegramPrivateDecisionsParams{QuestionID: &undeliveredReplacementID})
		if err != nil || len(rows) != 1 || rows[0].ID != undeliveredReplacementID {
			t.Fatalf("expected explicit TelegramPrivateDecisions lookup to return replacement %s, got %+v (%v)", undeliveredReplacementID, rows, err)
		}
		// Room dispatch and private dispatch must both drop the queued replacement without calling Telegram.
		rc := &kitClaim{Key: "q:" + undeliveredReplacementID}
		if err := telegramSendStep(q, time.Now().UTC(), rc); err != nil {
			return err
		}
		if rc.Call != nil {
			t.Fatalf("expected room dispatch to drop replacement without calling provider")
		}
		pc := &kitClaim{Key: "qp:" + undeliveredReplacementID}
		if err := telegramSendStep(q, time.Now().UTC(), pc); err != nil {
			return err
		}
		if pc.Call != nil {
			t.Fatalf("expected private dispatch to drop replacement without calling provider")
		}
		return nil
	})
	if !unknownNotified {
		t.Fatalf("expected unconfirmed 'unknown' outbox row to count as notified in cycle")
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM telegram_outbox WHERE id IN ('q:' || $1, 'qp:' || $1)`, undeliveredReplacementID).Scan(&droppedCount); err != nil || droppedCount != 0 {
		t.Fatalf("expected queued replacement room and private cards to be dropped on dispatch after sibling settled, count=%d (%v)", droppedCount, err)
	}
	// Site-access approval with different siteAccessKeys must NOT redirect an answer from a withdrawn card.
	exec(`INSERT INTO question (id, kind, project_id, text, options, asked_by, addressed_to, state, cause, data)
	 VALUES ('q-site-old', 'operator_decision', 'fleet', 'Approve target A', '["Approve site access","Decline"]', 'fleet', $1, 'withdrawn', 'problem:test:site-scope', '{"problemId":"p-undelivered","siteAccessKeys":["key-a"]}'),
	        ('q-site-new', 'operator_decision', 'fleet', 'Approve target B', '["Approve site access","Decline"]', 'fleet', $1, 'open', 'problem:test:site-scope', '{"problemId":"p-undelivered","siteAccessKeys":["key-b"]}')`, testOwnerEmail)
	write(func(q *Request) error {
		resolved, err := resolveQuestionForAnswer(q, "q-site-old")
		if err != nil {
			return err
		}
		if resolved.ID != "q-site-old" {
			t.Fatalf("expected site-access key mismatch to block redirect, redirected to %q", resolved.ID)
		}
		return nil
	})
	// Agent-set pause (execution:...) is NOT a person-set pause.
	if botPausedByPerson(true, "execution:abc-123") || botPausedByPerson(true, "bot:hal0") || botPausedByPerson(true, "fleet:burst") || !botPausedByPerson(true, testOwnerEmail) {
		t.Fatalf("botPausedByPerson misclassified actor")
	}
}

func TestReaderWatchD4Rules(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, fn); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	const botID = "hal0-d4"
	exec(`INSERT INTO bot (id, project_id, director, revision) VALUES ($1, 'fleet', $2, 1)`, botID, testOwnerEmail)
	exec(`INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you, duty)
		VALUES ($1, 1, 'HAL0', 'Ops', 'hal0', '', '', '', 'UTC', true, '{"problems":{"system":true,"projects":["fleet"]}}')`, botID)
	// Give HAL0 a recent completed run so duty:hal0-d4:down does not fire; only reader-watch runs on silent items.
	exec(`INSERT INTO session (id, project_id, bot_id, subject, directed_by) VALUES ('s-hal0-d4', 'fleet', $1, 'problems', $2)`, botID, testOwnerEmail)
	exec(`INSERT INTO execution (id, kind, state, project_id, session_id, bot_id, harness, observation, config_ref, data, started_at, ended_at)
		VALUES ('e-hal0-d4', 'agent_run', 'succeeded', 'fleet', 's-hal0-d4', $1, 'codex', 'confirmed', '{}', '{}', now() - interval '5 minutes', now() - interval '4 minutes')`, botID)

	// 1. D2 counting action: a note alone on phase=new without work is still a silent miss;
	//    it stays with the duty bot, is not routed to HAL0, and creates zero owner questions.
	exec(`INSERT INTO problem (id, cause, source, project_id, text, note, owner_bot_id, phase, opened_at, phase_at)
		VALUES ('p-note-only', 'problem:test:d4-note-only', 'rules', 'fleet', 'Needs action', 'just a note', $1, 'new',
		        now() - interval '45 minutes', now() - interval '45 minutes')`, botID)
	write(problemsWatch)

	var silentOwner, silentQID *string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT owner_bot_id, question_id FROM problem WHERE cause = 'problem:reader-unavailable:silent' AND state = 'open'`,
	).Scan(&silentOwner, &silentQID); err != nil {
		t.Fatalf("expected note-only Problem to trigger reader-watch silent (D2): %v", err)
	}
	if silentOwner != nil || silentQID != nil {
		t.Fatalf("reader-watch must not route to HAL0 or ask owner (D4): owner=%v qid=%v", silentOwner, silentQID)
	}
	// Saving duty / ProblemsSetOwner must NOT adopt reader-watch into HAL0.
	write(func(q *Request) error {
		return q.db().ProblemsSetOwner(q.ctx(), db.ProblemsSetOwnerParams{Bot: botID, System: true, Projects: []string{"fleet"}})
	})
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT owner_bot_id FROM problem WHERE cause = 'problem:reader-unavailable:silent' AND state = 'open'`,
	).Scan(&silentOwner); err != nil || silentOwner != nil {
		t.Fatalf("ProblemsSetOwner routed reader-watch to bot %v (%v)", silentOwner, err)
	}
	// The eligible miss stays owned by the duty bot.
	var itemOwner string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT owner_bot_id FROM problem WHERE id = 'p-note-only'`).Scan(&itemOwner); err != nil || itemOwner != botID {
		t.Fatalf("eligible miss owner = %q, want %q (%v)", itemOwner, botID, err)
	}

	// 2. Daily reconciliation / operations digest includes the Reader watch line scoped to the conversation's project.
	var sysDigest, fleetDigest, otherDigest string
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		s, err := readOperationsSignals(q, time.Now(), nil)
		if err != nil {
			return err
		}
		sysDigest = s.digest()
		fProj, oProj := "fleet", "other"
		sf, err := readOperationsSignals(q, time.Now(), &fProj)
		if err != nil {
			return err
		}
		fleetDigest = sf.digest()
		so, err := readOperationsSignals(q, time.Now(), &oProj)
		if err != nil {
			return err
		}
		otherDigest = so.digest()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sysDigest, "Reader watch: 1 waiting (silent ×1)") ||
		!strings.Contains(fleetDigest, "Reader watch: 1 waiting (silent ×1)") ||
		!strings.Contains(otherDigest, "Reader watch: 0 misses") {
		t.Fatalf("digest Reader watch scoping: sys=%q fleet=%q other=%q", sysDigest, fleetDigest, otherDigest)
	}

	// 3. A D2 counting action (phase=working) clears the silent miss.
	exec(`UPDATE problem SET phase = 'working' WHERE id = 'p-note-only'`)
	write(problemsWatch)
	var silentOpen int
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM problem WHERE cause = 'problem:reader-unavailable:silent' AND state = 'open'`,
	).Scan(&silentOpen); err != nil || silentOpen != 0 {
		t.Fatalf("counting action should clear silent reader-watch, got %d (%v)", silentOpen, err)
	}

	// 4. Two silent task-recovery Problems with NO eligible action share ONE held task against their rule,
	//    ignoring a same-title non-held queued task, and legacy reader-watch ownership is cleared on refresh.
	exec(`INSERT INTO task (id, project_id, title, state, directed_by)
		VALUES ('t-unheld-same-title', 'fleet', 'Reader watch: no eligible action for task-recovery:missing_result', 'queued', $1)`, testOwnerEmail)
	var unheldCode string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM task WHERE id = 't-unheld-same-title'`).Scan(&unheldCode); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"t-noact-1", "t-noact-2"} {
		exec(`INSERT INTO task (id, project_id, title, state, directed_by) VALUES ($1, 'fleet', 'Blocked task', 'in_progress', $2)`, id, testOwnerEmail)
		exec(`INSERT INTO session (id, project_id, task_id, directed_by) VALUES ('s-'||$1, 'fleet', $1, $2)`, id, testOwnerEmail)
		exec(`INSERT INTO execution (id, kind, state, project_id, task_id, session_id, harness, observation, config_ref, data, started_at)
			VALUES ('e-'||$1, 'agent_run', 'running', 'fleet', $1, 's-'||$1, 'codex', 'confirmed', '{}', '{}', now())`, id)
		exec(`INSERT INTO problem (id, cause, source, project_id, text, data, owner_bot_id, phase, opened_at, phase_at)
			VALUES ('p-'||$1, 'problem:task-recovery:'||$1||':missing_result', 'task-recovery', 'fleet',
			        'No eligible action', jsonb_build_object('taskId', $1::text, 'executionId', 'e-'||$1), $2, 'new',
			        now() - interval '45 minutes', now() - interval '45 minutes')`, id, botID)
	}
	write(problemsWatch)
	var work1, work2 string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT work FROM problem WHERE id = 'p-t-noact-1'`).Scan(&work1); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT work FROM problem WHERE id = 'p-t-noact-2'`).Scan(&work2); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(work1, "T-") || work1 != work2 || work1 == unheldCode {
		t.Fatalf("expected both blocked Problems of same rule to share one NEW held task (not unheld %q), got %q and %q", unheldCode, work1, work2)
	}
	// Legacy HAL0 ownership on a reader-watch Problem is cleared on refresh.
	exec(`UPDATE problem SET owner_bot_id = $1, wake_reason = 'changed' WHERE cause = 'problem:reader-unavailable:recovery-blocked' AND state = 'open'`, botID)
	exec(`UPDATE problem SET work = '' WHERE id = 'p-t-noact-1'`)
	write(problemsWatch)
	var rwOwner, rwWake *string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT owner_bot_id, wake_reason FROM problem WHERE cause = 'problem:reader-unavailable:recovery-blocked' AND state = 'open'`,
	).Scan(&rwOwner, &rwWake); err != nil || rwOwner != nil || rwWake != nil {
		t.Fatalf("legacy reader-watch owner/wake not cleared on refresh: owner=%v wake=%v (%v)", rwOwner, rwWake, err)
	}
	// Reopening a linked task-recovery Problem at same severity must fall back to working, never watching.
	write(func(q *Request) error {
		if err := problemClose(q, "problem:task-recovery:t-noact-1:missing_result"); err != nil {
			return err
		}
		_, err := problemRaiseID(q, "task-recovery", Problem{
			Cause: "problem:task-recovery:t-noact-1:missing_result", Text: "Returned",
			Data: map[string]string{"taskId": "t-noact-1", "executionId": "e-t-noact-1"},
		})
		return err
	})
	var recPhase string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT phase FROM problem WHERE id = 'p-t-noact-1'`).Scan(&recPhase); err != nil || recPhase != "working" {
		t.Fatalf("reopened linked task-recovery phase = %q, want working (%v)", recPhase, err)
	}
	var ownerQ int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE state = 'open' AND addressed_to = $1`, testOwnerEmail).Scan(&ownerQ); err != nil || ownerQ != 0 {
		t.Fatalf("expected 0 owner questions from reader-watch, got %d (%v)", ownerQ, err)
	}
}
