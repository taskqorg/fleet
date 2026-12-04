package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"

	"github.com/jackc/pgx/v5"
)

// Requirement: history (docs/designs/fleet-history.md) records runs, tasks and audit changes as they are written, folds
// repeats of one subject into one entry with n, narrows to a section or an object with the same read, pages with
// before, and leaves a person's own preferences out. Risk: a write records nothing, a repeat floods the feed, or a
// scope leaks entries of other objects.
func TestHistoryView(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	now := time.Now().UTC()
	exec(`INSERT INTO session (id, created_at, updated_at) VALUES ('hs-s', $1, $1)`, now)
	// Three host jobs on one host finish: one entry of three. An agent run enters History only when it fails.
	for i := range 3 {
		exec(`INSERT INTO execution (id, kind, state, host_id, started_at, ended_at, data, observation, config_ref)
		 VALUES ($1, 'host_job', 'succeeded', 'mac', $2, $2, '{}', 'confirmed', '{}')`, "hs-job-"+string(rune('a'+i)), now.Add(time.Duration(i)*time.Second))
	}
	exec(`INSERT INTO execution (id, kind, state, session_id, harness, started_at, data, observation, config_ref)
	 VALUES ('hs-run', 'agent_run', 'running', 'hs-s', 'codex', $1, '{}', 'confirmed', '{}')`, now.Add(5*time.Second))
	exec(`UPDATE execution SET state = 'failed', ended_at = $1 WHERE id = 'hs-run'`, now.Add(6*time.Second))
	// The owner's own pins are not history; a change to a host is.
	exec(`INSERT INTO audit_log (id, target, field, value, actor) VALUES ('hs-a1', $1, 'pins', '["live"]', $2)`, "person:"+testOwnerEmail, testOwnerEmail)
	exec(`INSERT INTO audit_log (id, target, field, value, actor) VALUES ('hs-a2', 'host:mac', 'paused', 'true', $1)`, testOwnerEmail)

	// A question asked in the session and answered: two entries of one subject with different verbs.
	exec(`INSERT INTO question (id, kind, session_id, text, asked_at) VALUES ('hs-q', 'agent_question', 'hs-s', 'Merge it?', $1)`, now.Add(7*time.Second))
	exec(`UPDATE question SET state = 'answered', answer = 'yes', answered_by = $1, answered_at = $2 WHERE id = 'hs-q'`, testOwnerEmail, now.Add(8*time.Second))

	var all contract.HistoryViewReply
	e.opInto(t, "history_view", map[string]any{}, e.ownerHeaders(), &all)
	got := map[string]contract.HistoryEntry{}
	for _, x := range all.Entries {
		got[x.Subject+" "+x.Verb] = x
	}
	if len(all.Entries) != 5 {
		t.Fatalf("entries %+v, want 5: the host change, the question answered and asked, the failed run and the three folded host jobs", all.Entries)
	}
	if a := got["question:hs-q answered"]; a.Outcome != "ok" || string(a.Detail["answer"]) != `"yes"` || a.Actor == nil || *a.Actor != testOwnerEmail {
		t.Fatalf("answer: %+v", a)
	}
	if j := got["execution:hs-job-c finished"]; j.N != 3 || j.Section != "system" || j.FirstAt >= j.At {
		t.Fatalf("host jobs: %+v", j)
	}
	if r := got["execution:hs-run failed"]; r.Outcome != "failed" || r.SessionId == nil || *r.SessionId != "hs-s" {
		t.Fatalf("failed run: %+v", r)
	}
	if _, ok := got["execution:hs-run started"]; ok {
		t.Fatal("an active run belongs in Live")
	}
	if a, ok := got["host:mac changed"]; !ok || a.Kind != "settings" || string(a.Detail["value"]) != "true" {
		t.Fatalf("host change: %+v", a)
	}
	if all.Entries[0].Subject != "question:hs-q" || all.Entries[2].Subject != "host:mac" {
		t.Fatalf("newest first: %s", all.Entries[0].Subject)
	}

	// One object: the session's entries only.
	var one contract.HistoryViewReply
	e.opInto(t, "history_view", map[string]any{"sessionId": "hs-s"}, e.ownerHeaders(), &one)
	if one.ScopeTitle == nil || *one.ScopeTitle == "" {
		t.Fatal("an untitled session is named by its code")
	}
	if len(one.Entries) != 3 || one.NextCursor != nil {
		t.Fatalf("session scope: %+v", one)
	}
	// A page of one, then the rest from its cursor.
	var p1, p2 contract.HistoryViewReply
	e.opInto(t, "history_view", map[string]any{"section": "work", "limit": 1}, e.ownerHeaders(), &p1)
	if len(p1.Entries) != 1 || p1.Entries[0].Verb != "answered" || p1.NextCursor == nil {
		t.Fatalf("first page: %+v", p1)
	}
	e.opInto(t, "history_view", map[string]any{"section": "work", "limit": 1, "before": *p1.NextCursor}, e.ownerHeaders(), &p2)
	if len(p2.Entries) != 1 || p2.Entries[0].Verb != "asked" {
		t.Fatalf("second page: %+v", p2)
	}

	// Two trials of one experiment start.
	exec(`INSERT INTO experiment (id, project_id, kind, pipeline_id, examples, variants, evaluators, primary_evaluator, lab_group) VALUES ('hs-x', 'fleet', 'ab', 'p', '[]', '[]', '[]', 'e', 'code-mode')`)
	for _, id := range []string{"hs-t1", "hs-t2"} {
		exec(`INSERT INTO execution (id, kind, state, project_id, experiment_id, started_at, data, observation, config_ref) VALUES ($1, 'agent_run', 'running', 'fleet', 'hs-x', $2, '{}', 'confirmed', '{}')`, id, now.Add(9*time.Second))
	}
	// Only the trial that finished is counted. The other trial still belongs in Live.
	exec(`UPDATE execution SET state = 'succeeded', ended_at = $1 WHERE id = 'hs-t1'`, now.Add(10*time.Second))
	exec(`UPDATE activity SET title = 'Conversation' WHERE subject = 'execution:hs-t1'`)
	var lab contract.HistoryViewReply
	e.opInto(t, "history_view", map[string]any{"section": "lab", "kinds": []string{"run"}}, e.ownerHeaders(), &lab)
	if len(lab.Entries) != 1 || lab.Entries[0].N != 1 || lab.Entries[0].Title != "code-mode trial" {
		t.Fatalf("trials: %+v", lab.Entries)
	}
	if d := lab.Entries[0].Detail; string(d["finished"]) != "1" || string(d["trials"]) != "1" || string(d["running"]) != "0" || lab.Entries[0].Verb != "trials" {
		t.Fatalf("trial counts: %+v", lab.Entries[0])
	}
	// Leaving the project out leaves its trials out.
	var out contract.HistoryViewReply
	e.opInto(t, "history_view", map[string]any{"section": "lab", "excludeProjectIds": []string{"fleet"}}, e.ownerHeaders(), &out)
	if len(out.Entries) != 0 {
		t.Fatalf("excluded project: %+v", out.Entries)
	}
	var x contract.HistoryViewReply
	e.opInto(t, "history_view", map[string]any{"experimentId": "hs-x"}, e.ownerHeaders(), &x)
	if x.ScopeTitle == nil || *x.ScopeTitle != "code-mode" {
		t.Fatalf("experiment scope title: %v", x.ScopeTitle)
	}

	// Two stuck-run problem questions (cause in data at insert, as problems.go asks): system, one entry of two, out of work.
	for _, id := range []string{"r1", "r2"} {
		exec(`INSERT INTO question (id, kind, project_id, text, data) VALUES ($1, 'operator_decision', 'fleet', 'Execution has shown no activity.', $2)`,
			"hs-p-"+id, `{"cause":"problem:execution:`+id+`:stuck","rule":"stuck"}`)
	}
	var sys, work contract.HistoryViewReply
	e.opInto(t, "history_view", map[string]any{"section": "system", "kinds": []string{"question"}}, e.ownerHeaders(), &sys)
	if len(sys.Entries) != 1 || sys.Entries[0].N != 2 {
		t.Fatalf("problem questions: %+v", sys.Entries)
	}
	e.opInto(t, "history_view", map[string]any{"section": "work", "kinds": []string{"question"}}, e.ownerHeaders(), &work)
	for _, x := range work.Entries {
		if strings.HasPrefix(x.Subject, "question:hs-p-") {
			t.Fatalf("a problem question in work: %+v", x)
		}
	}

	// A bot run resolves its raw bot UUID actor to the bot's current name (OR-38).
	botID := "11111111-2222-3333-4444-555555555555"
	exec(`INSERT INTO bot (id, project_id, director, revision) VALUES ($1, 'fleet', $2, 1)`, botID, testOwnerEmail)
	exec(`INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you) VALUES ($1, 1, 'HAL0', 'Ops', 'hal0', '', '', '', 'UTC', true)`, botID)
	exec(`INSERT INTO execution (id, kind, state, project_id, bot_id, harness, started_at, ended_at, data, observation, config_ref)
	 VALUES ('hs-bot-run', 'agent_run', 'succeeded', 'fleet', $1, 'codex', $2, $2, '{}', 'confirmed', '{}')`, botID, now.Add(11*time.Second))
	var bots contract.HistoryViewReply
	e.opInto(t, "history_view", map[string]any{"section": "work", "botId": botID}, e.ownerHeaders(), &bots)
	if len(bots.Entries) != 1 || bots.Entries[0].Actor == nil || *bots.Entries[0].Actor != "HAL0" {
		t.Fatalf("bot actor resolution: %+v", bots.Entries)
	}
}

// Run titles written before asynchronous naming or before this change resolve at read time.
func TestHistoryRunTitles(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO session (id, project_id, title) VALUES
		('title-late', 'fleet', 'Conversation'), ('title-named', 'fleet', 'A planned run'), ('title-task', 'fleet', 'Conversation')`)
	exec(`INSERT INTO task (id, project_id, title, expected_outcome) VALUES
		('title-from-session', 'fleet', 'Session task', 'An outcome'), ('title-from-execution', 'fleet', 'Execution task', 'An outcome')`)
	exec(`UPDATE session SET task_id = 'title-from-session' WHERE id = 'title-task'`)
	exec(`INSERT INTO execution (id, kind, state, project_id, session_id, task_id, harness, started_at, ended_at, observation)
		VALUES ('title-late', 'agent_run', 'succeeded', 'fleet', 'title-late', NULL, 'codex', now(), now(), 'confirmed'),
		       ('title-named', 'agent_run', 'succeeded', 'fleet', 'title-named', NULL, 'codex', now(), now(), 'confirmed'),
		       ('title-task', 'agent_run', 'succeeded', 'fleet', 'title-task', NULL, 'codex', now(), now(), 'confirmed'),
		       ('title-direct', 'agent_run', 'succeeded', 'fleet', 'title-task', 'title-from-execution', 'codex', now(), now(), 'confirmed'),
		       ('title-orphan', 'agent_run', 'succeeded', 'fleet', NULL, NULL, 'codex', now(), now(), 'confirmed')`)

	var code string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM session WHERE id = 'title-late'`).Scan(&code); err != nil {
		t.Fatal(err)
	}
	view := func() map[string]contract.HistoryEntry {
		t.Helper()
		var out contract.HistoryViewReply
		e.opInto(t, "history_view", doc{"kinds": []string{"run"}}, e.ownerHeaders(), &out)
		entries := map[string]contract.HistoryEntry{}
		for _, entry := range out.Entries {
			entries[entry.Subject] = entry
		}
		return entries
	}
	initial := view()
	if got := initial["execution:title-late"].Title; got != code {
		t.Fatalf("untitled session: got %q, want code %q", got, code)
	}
	task := initial["execution:title-task"]
	if deref(task.TaskId) != "title-from-session" || !strings.HasSuffix(task.Title, " Session task") {
		t.Fatalf("run didn't inherit its session's task: %+v", task)
	}
	direct := initial["execution:title-direct"]
	if deref(direct.TaskId) != "title-from-execution" || !strings.HasSuffix(direct.Title, " Execution task") {
		t.Fatalf("run didn't prefer its own task: %+v", direct)
	}

	exec(`UPDATE session SET title = 'Late title' WHERE id = 'title-late'`)
	exec(`UPDATE session SET title = 'Renamed' WHERE id = 'title-named'`)
	if got := view()["execution:title-late"].Title; got != "Late title" {
		t.Fatalf("session code didn't resolve to the current title: %q", got)
	}
	exec(`UPDATE activity SET title = 'codex run', detail = NULL WHERE subject IN ('execution:title-late', 'execution:title-task')`)
	current := view()
	for subject, want := range map[string]string{
		"execution:title-late": "Late title", "execution:title-task": task.Title,
		"execution:title-named": "A planned run", "execution:title-orphan": "codex run",
	} {
		if got := current[subject].Title; got != want {
			t.Errorf("%s title = %q, want %q", subject, got, want)
		}
	}
}

// The allowlist projects operator-facing changes and keeps diagnostic observations in the audit.
func TestHistorySemanticAudit(t *testing.T) {
	e := openTestCoordinator(t, false)
	cases := []struct{ target, field, kind string }{
		{"definition:pipeline/history", "revision", "settings"},
		{"project:fleet", "only", "settings"},
		{"host:history", "maxConcurrent", "settings"},
		{"bot:history", "identity", "settings"},
		{"bot:history", "avatar", "settings"},
		{"access-grant:history", "state", "access"},
		{"project-app:history", "key", "access"},
		{"project-app:history", "key-taken", ""},
		{"people", "people", "access"},
		{"host:history", "release", "release"},
		{"publishing:owner/repo", "publish_draft", "delivery"},
		{"publishing:owner/repo", "mark_ready", "delivery"},
		{"publishing:owner/repo", "record_code_review", "delivery"},
		{"publishing:owner/repo", "request_merge", "delivery"},
		{"publishing:owner/repo", "cancel_merge_request", "delivery"},
		{"publishing:owner/repo", "status", ""},
		{"publishing:owner/repo", "unknown_action", ""},
		{"publishing-merge:history", "merge_admitted", ""},
		{"problem:history", "stall-pass", ""},
		{"problem:history", "stall-stage", ""},
		{"design-verifier:owner/repo", "pull_request", ""},
		{"account:history", "quotaIdentityFingerprint", ""},
		{"session:history", "archivedAt", ""},
	}
	for _, c := range cases {
		_, err := e.ownerStore.pool.Exec(e.ctx, `INSERT INTO audit_log (id, project_id, target, field, actor)
			VALUES ($1, 'fleet', $2, $3, $4)`, c.target+"/"+c.field, c.target, c.field, testOwnerEmail)
		if err != nil {
			t.Fatal(err)
		}
	}
	var view contract.HistoryViewReply
	e.opInto(t, "history_view", doc{"projectIds": []string{"fleet"}}, e.ownerHeaders(), &view)
	kinds := map[string]contract.HistoryKind{}
	for _, entry := range view.Entries {
		if entry.Verb == "changed" {
			kinds[entry.Subject+"/"+string(entry.Detail["field"])] = entry.Kind
		}
	}
	for _, c := range cases {
		if got := kinds[c.target+"/"+string(jsonBytes(c.field))]; string(got) != c.kind {
			t.Errorf("%s %s: got %q, want %q", c.target, c.field, got, c.kind)
		}
	}
	var audits int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE actor = $1 AND project_id = 'fleet'`, testOwnerEmail).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != len(cases) {
		t.Fatalf("retained %d audit rows, want %d", audits, len(cases))
	}
	e.opInto(t, "history_view", doc{"hostId": "history", "kinds": []string{"release"}}, e.ownerHeaders(), &view)
	if len(view.Entries) != 1 || view.Entries[0].Kind != "release" {
		t.Fatalf("host release filter: %+v", view.Entries)
	}

	// Simulate the prior projection of the same audit rows and a pipeline's old run start.
	err := e.ownerStore.Write(e.ctx, nil, nil, func(q *Request) error {
		if _, err := q.tx.Exec(q.ctx(), `
INSERT INTO activity (kind, verb, outcome, section, subject, actor, project_id, group_key, detail)
SELECT 'settings', 'changed', 'info', 'system', target, actor, project_id, 'legacy:' || id, jsonb_build_object('field', field)
FROM audit_log WHERE actor = $1 AND project_id = 'fleet'`, testOwnerEmail); err != nil {
			return err
		}
		if _, err := q.tx.Exec(q.ctx(), `
INSERT INTO activity (kind, verb, outcome, section, subject, group_key, project_id)
VALUES ('run', 'started', 'running', 'work', 'execution:legacy', 'legacy:pipeline', 'fleet');

INSERT INTO task (id, project_id, title, expected_outcome) VALUES ('legacy-task', 'fleet', 'Prior task', 'An outcome');
INSERT INTO session (id, project_id, task_id, title) VALUES
 ('legacy-first', 'fleet', 'legacy-task', 'First session'), ('legacy-second', 'fleet', 'legacy-task', 'Second session');
INSERT INTO execution (id, kind, state, project_id, session_id) VALUES
 ('legacy-first', 'agent_run', 'failed', 'fleet', 'legacy-first'),
 ('legacy-second', 'agent_run', 'succeeded', 'fleet', 'legacy-second');
INSERT INTO activity (kind, verb, outcome, section, subject, group_key, project_id, session_id, title) VALUES
 ('run', 'failed', 'failed', 'work', 'execution:legacy-first', 'session:legacy-first', 'fleet', 'legacy-first', 'First session'),
 ('run', 'finished', 'ok', 'work', 'execution:legacy-second', 'session:legacy-second', 'fleet', 'legacy-second', 'Second session');`, pgx.QueryExecModeSimpleProtocol); err != nil {
			return err
		}
		ms, err := migrations()
		if err != nil {
			return err
		}
		for _, m := range ms {
			if strings.HasSuffix(m.id, "_history_semantic_kinds") {
				_, err = q.tx.Exec(q.ctx(), m.body, pgx.QueryExecModeSimpleProtocol)
				return err
			}
		}
		t.Fatal("history semantic kinds migration is missing")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		var kind string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(
			(SELECT kind FROM activity WHERE project_id = 'fleet' AND group_key = $1), '')`,
			"legacy:"+c.target+"/"+c.field).Scan(&kind); err != nil {
			t.Fatal(err)
		}
		if kind != c.kind {
			t.Errorf("migrated %s %s: got %q, want %q", c.target, c.field, kind, c.kind)
		}
	}
	var starts int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM activity WHERE group_key = 'legacy:pipeline'`).Scan(&starts); err != nil || starts != 0 {
		t.Fatalf("migration left %d run starts (%v)", starts, err)
	}
	e.opInto(t, "history_view", doc{"taskId": "legacy-task", "kinds": []string{"run"}}, e.ownerHeaders(), &view)
	if len(view.Entries) != 1 || view.Entries[0].N != 2 || view.Entries[0].Outcome != "failed" ||
		!strings.HasSuffix(view.Entries[0].Title, " Prior task") {
		t.Fatalf("migrated turns on one task: %+v", view.Entries)
	}
}

// Pipeline runs are visible only at their first terminal observation.
func TestHistoryPipelineRunEnd(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO execution (id, kind, state, project_id, started_at)
		VALUES ('history-pipeline', 'pipeline_run', 'running', 'fleet', now())`)
	view := func() []contract.HistoryEntry {
		t.Helper()
		var reply contract.HistoryViewReply
		e.opInto(t, "history_view", doc{"kinds": []string{"run"}, "projectIds": []string{"fleet"}}, e.ownerHeaders(), &reply)
		return reply.Entries
	}
	if entries := view(); len(entries) != 0 {
		t.Fatalf("running pipeline in History: %+v", entries)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state = 'succeeded', ended_at = now() WHERE id = 'history-pipeline'`)
	lifecycleSQL(t, e, `UPDATE execution SET ended_at = now() WHERE id = 'history-pipeline'`)
	if entries := view(); len(entries) != 1 || entries[0].N != 1 || entries[0].Verb != "finished" {
		t.Fatalf("terminal pipeline: %+v", entries)
	}
}

// Interleaved turns keep their newest row identity and worst outcome, including at the page boundary.
func TestHistoryFoldsInterleavedTurns(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO task (id, project_id, title, expected_outcome) VALUES ('fold-task', 'fleet', 'Fold turns', 'An outcome')`)
	exec(`INSERT INTO session (id, project_id, task_id, title) VALUES
		('fold-1', 'fleet', 'fold-task', 'First'), ('fold-2', 'fleet', 'fold-task', 'Second'),
		('fold-session', 'fleet', NULL, 'Other work'), ('fold-earlier', 'fleet', NULL, 'Earlier work')`)
	run := func(id, state, sid string) {
		exec(`INSERT INTO execution (id, kind, state, project_id, session_id, started_at, ended_at)
			VALUES ($1, 'agent_run', $2, 'fleet', $3, now(), now())`, id, state, sid)
	}
	run("earlier", "succeeded", "fold-earlier")
	run("older-task", "failed", "fold-1")
	run("older-session", "cancelled", "fold-session")
	run("latest-task", "succeeded", "fold-2")
	run("latest-session", "succeeded", "fold-session")
	var page contract.HistoryViewReply
	e.opInto(t, "history_view", doc{"section": "work", "kinds": []string{"run"}, "limit": 2}, e.ownerHeaders(), &page)
	if len(page.Entries) != 2 || page.NextCursor == nil {
		t.Fatalf("first page: %+v", page)
	}
	session, task := page.Entries[0], page.Entries[1]
	if session.Subject != "execution:latest-session" || session.N != 2 || session.Outcome != "stopped" || session.Verb != "stopped" || session.FirstAt >= session.At {
		t.Fatalf("session fold: %+v", session)
	}
	if task.Subject != "execution:latest-task" || task.N != 2 || task.Outcome != "failed" || task.Verb != "failed" || task.FirstAt >= task.At {
		t.Fatalf("task fold: %+v", task)
	}
	e.opInto(t, "history_view", doc{"section": "work", "kinds": []string{"run"}, "limit": 2, "before": *page.NextCursor}, e.ownerHeaders(), &page)
	if len(page.Entries) != 1 || page.Entries[0].Subject != "execution:earlier" || page.NextCursor != nil {
		t.Fatalf("second page: %+v", page)
	}
}

func TestHistoryExecutionActors(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	const bot = "11111111-2222-3333-4444-555555555555"
	const botRun = "22222222-3333-4444-5555-666666666666"
	const personRun = "33333333-4444-5555-6666-777777777777"
	const missingRun = "44444444-5555-6666-7777-888888888888"
	const unlistedDirectorRun = "55555555-6666-7777-8888-999999999999"
	exec(`INSERT INTO bot (id, project_id, director, revision) VALUES ($1, 'fleet', $2, 1)`, bot, testOwnerEmail)
	exec(`INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you)
		VALUES ($1, 1, 'History bot', 'Ops', 'worker', '', '', '', 'UTC', true)`, bot)
	exec(`INSERT INTO session (id, project_id, bot_id, title) VALUES ('actor-session', 'fleet', $1, 'Conversation')`, bot)
	exec(`INSERT INTO execution (id, kind, state, project_id, session_id, directed_by, started_at, ended_at)
		VALUES ($1, 'agent_run', 'succeeded', 'fleet', 'actor-session', $3, now(), now()),
		       ($2, 'agent_run', 'running', 'fleet', NULL, $3, now(), NULL),
		       ($4, 'agent_run', 'running', 'fleet', NULL, 'unlisted@trial.test', now(), NULL)`, botRun, personRun, testOwnerEmail, unlistedDirectorRun)
	for id, actor := range map[string]string{"bot": botRun, "person": personRun, "missing": missingRun, "unlisted": unlistedDirectorRun} {
		exec(`INSERT INTO audit_log (id, project_id, target, field, actor)
			VALUES ($1, 'fleet', 'definition:pipeline/' || $1, 'revision', 'execution:' || $2)`, id, actor)
	}
	var view contract.HistoryViewReply
	e.opInto(t, "history_view", doc{"kinds": []string{"settings"}}, e.ownerHeaders(), &view)
	actors := map[string]string{}
	for _, entry := range view.Entries {
		actors[strings.TrimPrefix(entry.Subject, "definition:pipeline/")] = deref(entry.Actor)
	}
	owner := e.app.peopleSnapshot().person(testOwnerEmail)
	if owner == nil || owner.Name == "" || actors["person"] != owner.Name || actors["bot"] != "History bot" || actors["missing"] != "Agent" || actors["unlisted"] != "Agent" {
		t.Fatalf("actor resolution: %+v", actors)
	}
	e.opInto(t, "history_view", doc{"sessionId": "actor-session"}, e.ownerHeaders(), &view)
	if len(view.Entries) != 1 || !strings.HasPrefix(view.Entries[0].Title, "C-") ||
		!strings.HasSuffix(view.Entries[0].Title, " · History bot") || deref(view.ScopeTitle) != view.Entries[0].Title {
		t.Fatalf("untitled bot conversation: %+v", view)
	}
}
