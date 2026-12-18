package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"fleet/contract"
)

// A run cancelled as superseded before any handout frees its budget slot and its single-run decision, once per
// such run; any attempt that ran or could have reached a host keeps both spent; an automatic admission never takes
// the returned slot (docs/contracts/task-lifecycle.md#run-budget).
func TestTaskRunBudgetReleasesSupersededUnhandedRuns(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pid = "release-proj"
	var proj projectWriteResult
	e.opInto(t, "project_create", json.RawMessage(`{
		"requestId":"release-proj-create","id":"release-proj",
		"content":{"settings":{"id":"release-proj","name":"Release","contextFiles":["rules.md"],
			"roles":{"worker":"coding-worker","reviewer":"pm","pm":"pm"},"taskRunBudget":2},
			"contextFiles":[{"path":"rules.md","text":"Invented fixture."}]}}`), e.ownerHeaders(), &proj)
	var created struct {
		ID string `json:"id"`
	}
	e.opInto(t, "task_create", doc{"requestId": "release-task", "projectId": pid, "title": "Release",
		"expectedOutcome": "Verify released slots."}, e.ownerHeaders(), &created)
	taskID := created.ID
	var ws contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": pid, "taskId": taskID, "requestId": "rel-w1",
		"profileId": "coding-worker", "text": "First."}, e.ownerHeaders(), &ws)
	send := func(id string) (int, map[string]any) {
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE task_id=$1 AND state IN ('preparing','running')`, taskID)
		return e.callJSON(t, "POST", "/api/ops/message_send", doc{"sessionId": ws.SessionId, "requestId": id, "text": "turn"}, e.ownerHeaders())
	}
	if code, body := send("rel-w2"); code >= 400 {
		t.Fatalf("second run = %d %+v", code, body)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE task_id=$1`, taskID)

	counts := func() (plain, withReleased int64) {
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			var err error
			if plain, err = taskRunBudgetCount(q, taskID, false); err != nil {
				return err
			}
			withReleased, err = taskRunBudgetCount(q, taskID, true)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return
	}
	spends := func() (n int) {
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field=$2`,
			"task:"+taskID, singleRunAuditField).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	ask := func(id string) {
		lifecycleSQL(t, e, `INSERT INTO question (id, kind, state, text, project_id, task_id, addressed_to, options, answer, answered_by, answered_at, data)
			VALUES ($1,'operator_decision','answered','Allow one writer turn.',$2,$3,$4,$5::jsonb,$6,$4,now(),'{"escalation":"authority"}')`,
			id, pid, taskID, testOwnerEmail, `["Allow one writer turn","Keep the task paused"]`, singleRunWriterAnswer)
		lifecycleSQL(t, e, `INSERT INTO audit_log (id, at, actor, target, field, value, project_id)
			VALUES ($1, now(), $2, $3, $4, $5::jsonb, $6)`, "owner-answer-"+id, testOwnerEmail, "question:"+id,
			singleRunOwnerAnswerField, jsonBytes(doc{"answer": singleRunWriterAnswer, "taskId": taskID}), pid)
	}
	// shape rewrites a run into a cancelled-before-handout superseded run, then applies one deviation.
	shape := func(id, deviation string) {
		lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', observation='confirmed', started_at=NULL, tombstoned_at=NULL,
			data = (data - 'hostOfflineLost' - 'hostFaultOf' - 'nativeResumeOf') || '{"automaticStop":"superseded","stopDetail":"stopped before dispatch","stopRequested":true}'::jsonb WHERE id=$1`, id)
		lifecycleSQL(t, e, `DELETE FROM execution WHERE id='repl-'||$1`, id)
		lifecycleSQL(t, e, `DELETE FROM command WHERE execution_id=$1`, id)
		lifecycleSQL(t, e, `INSERT INTO command(id, execution_id, kind, status, handed_out) VALUES ($1,$2,'start','stopped',false)`, "cmd-"+id, id)
		if deviation != "" {
			lifecycleSQL(t, e, deviation, id)
		}
	}
	lastRun := func() (id string) {
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT value->>'executionId' FROM audit_log WHERE target=$1 AND field=$2 ORDER BY seq DESC LIMIT 1`,
			"task:"+taskID, singleRunAuditField).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return
	}
	automatic := func(id, source, sender string) error {
		return e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + ws.SessionId}, func(q *Request) error {
			s, err := sessionLocked(q, ws.SessionId)
			if err != nil {
				return err
			}
			_, err = agentEnqueue(q, &s, "Turn.", id, nil, nil, "", &agentProvenance{SentBy: sender, Source: source, Reply: strings.HasPrefix(id, "reply:") && sender == "Fleet"})
			return err
		})
	}
	refused := func(what string, code int, body map[string]any) {
		t.Helper()
		if code != http.StatusConflict || !strings.Contains(astr(body["message"]), "run budget reached") {
			t.Fatalf("%s: %d %+v, want the run budget refusal", what, code, body)
		}
	}

	// Normal count: at the budget an ordinary run is refused.
	if p, w := counts(); p != 2 || w != 2 {
		t.Fatalf("setup counts = %d/%d, want 2/2", p, w)
	}
	code, body := send("rel-w3")
	refused("at budget", code, body)

	// One approval admits one run; its cancellation before handout frees the slot and the approval.
	ask("rel-a")
	code, body = send("rel-w3")
	if code >= 400 || spends() != 1 {
		t.Fatalf("approved run = %d %+v spends=%d", code, body, spends())
	}
	run3 := lastRun()
	if p, _ := counts(); p != 3 {
		t.Fatalf("admitted run not counted: %d", p)
	}
	shape(run3, "")
	if p, w := counts(); p != 2 || w != 3 {
		t.Fatalf("released counts = %d/%d, want 2/3 (automatic still sees the run)", p, w)
	}
	// An automatic turn (delivery verification, recovery, review-execution wake) cannot take the returned slot or
	// the freed decision, whatever its source.
	for _, id := range []string{"verify-delivery:k1", "recover:" + taskID + ":1:1", "wake:" + run3} {
		if err := automatic(id, "wake", "Fleet"); err == nil || !strings.Contains(err.Error(), "run budget reached") || spends() != 1 {
			t.Fatalf("automatic admission %s took the released slot: err=%v spends=%d", id, err, spends())
		}
	}
	// Nor with an unused writer decision: while the live count is under the budget (here one more released run makes
	// it 1 of 2, the automatic count 2 of 2), the slot is the ordinary reply's.
	var early string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM execution WHERE task_id=$1 AND kind='agent_run' AND state='succeeded' ORDER BY id LIMIT 1`, taskID).Scan(&early); err != nil {
		t.Fatal(err)
	}
	shape(early, "")
	ask("rel-f5")
	if p, w := counts(); p != 1 || w != 3 {
		t.Fatalf("F5 counts = %d/%d, want 1/3", p, w)
	}
	for _, id := range []string{"verify-delivery:k2", "recover:" + taskID + ":1:2", "wake:f5"} {
		if err := automatic(id, "wake", "Fleet"); err == nil || !strings.Contains(err.Error(), "run budget reached") || spends() != 1 {
			t.Fatalf("automatic admission %s spent an unused decision on the released slot: err=%v spends=%d", id, err, spends())
		}
	}
	lifecycleSQL(t, e, `DELETE FROM question WHERE id='rel-f5'`)
	lifecycleSQL(t, e, `DELETE FROM command WHERE execution_id=$1`, early)
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', data = data - 'automaticStop' - 'stopDetail' - 'stopRequested' WHERE id=$1`, early)
	if p, w := counts(); p != 2 || w != 3 {
		t.Fatalf("restored counts = %d/%d, want 2/3", p, w)
	}
	// The ordinary writer reply gets it, exactly once, however often the attempt is repeated.
	for i, id := range []string{"rel-w4", "rel-w5", "rel-w6"} {
		code, body = send(id)
		if code >= 400 || spends() != 2+i {
			t.Fatalf("re-admission %d = %d %+v spends=%d", i, code, body, spends())
		}
		code2, body2 := send(id + "-again")
		refused("second admission before release", code2, body2)
		if spends() != 2+i {
			t.Fatalf("a refused attempt spent the decision: %d", spends())
		}
		shape(lastRun(), "")
	}
	// A run that ran keeps the decision spent.
	ranID := lastRun()
	shape(ranID, `UPDATE execution SET started_at=now() WHERE id=$1`)
	n := spends()
	code, body = send("rel-ran")
	refused("run that started", code, body)
	if spends() != n {
		t.Fatalf("spends changed on refusal")
	}

	// Anything that could have reached a host, or is not provable, never frees the decision.
	deviations := map[string]string{
		"host fault copy":  `UPDATE execution SET data = data || '{"hostFaultOf":"earlier"}'::jsonb WHERE id=$1`,
		"native resume":    `UPDATE execution SET data = data || '{"nativeResumeOf":"earlier"}'::jsonb WHERE id=$1`,
		"has replacement":  `INSERT INTO execution(id,kind,state,project_id,task_id,data) VALUES ('repl-'||$1,'agent_run','failed','release-proj',(SELECT task_id FROM execution WHERE id=$1),jsonb_build_object('nativeResumeOf',$1::text))`,
		"handed out":       `UPDATE command SET handed_out=true WHERE execution_id=$1`,
		"unknown handout":  `UPDATE command SET handed_out=NULL WHERE execution_id=$1`,
		"start sent":       `UPDATE command SET status='started' WHERE execution_id=$1`,
		"no command":       `DELETE FROM command WHERE execution_id=$1`,
		"started":          `UPDATE execution SET started_at=now() WHERE id=$1`,
		"unconfirmed":      `UPDATE execution SET observation='unconfirmed' WHERE id=$1`,
		"other stop":       `UPDATE execution SET data = data || '{"automaticStop":"deadline"}'::jsonb WHERE id=$1`,
		"manual stop":      `UPDATE execution SET data = data - 'automaticStop' WHERE id=$1`,
		"host offline":     `UPDATE execution SET data = data || '{"hostOfflineLost":true}'::jsonb WHERE id=$1`,
		"other detail":     `UPDATE execution SET data = data || '{"stopDetail":"host never registered"}'::jsonb WHERE id=$1`,
		"not cancelled":    `UPDATE execution SET state='failed' WHERE id=$1`,
		"second start run": `INSERT INTO command(id, execution_id, kind, status, handed_out) VALUES ('cmd-extra-'||$1,$1,'start','completed',true)`,
	}
	ask("rel-b")
	code, body = send("rel-b1")
	if code >= 400 {
		t.Fatalf("second decision admission = %d %+v", code, body)
	}
	b := lastRun()
	n = spends()
	for name, dev := range deviations {
		shape(b, dev)
		code, body = send("rel-dev-" + strings.ReplaceAll(name, " ", "-"))
		refused(name, code, body)
		if spends() != n {
			t.Fatalf("%s: decision reused (%d spends, want %d)", name, spends(), n)
		}
	}
	// Positive control: the same run, provably unstarted, frees it again.
	shape(b, "")
	if code, body = send("rel-b2"); code >= 400 || spends() != n+1 {
		t.Fatalf("released run did not free the decision: %d %+v spends=%d", code, body, spends())
	}

	// The unplaced shape of T-FLT-1142: no host, no start or script command, only a stop command.
	unplaced := func(id, deviation string) {
		shape(id, `DELETE FROM command WHERE execution_id=$1`)
		lifecycleSQL(t, e, `UPDATE execution SET host_id=NULL WHERE id=$1`, id)
		lifecycleSQL(t, e, `INSERT INTO command(id, execution_id, kind, status) VALUES ($1,$2,'stop','stopped')`, "stop-"+id, id)
		if deviation != "" {
			lifecycleSQL(t, e, deviation, id)
		}
	}
	unplacedDeviations := map[string]string{
		"no command":    `DELETE FROM command WHERE execution_id=$1`,
		"placed":        `UPDATE execution SET host_id='host-1' WHERE id=$1`,
		"stop handed":   `UPDATE command SET handed_out=true WHERE execution_id=$1`,
		"stop started":  `UPDATE command SET status='started' WHERE execution_id=$1`,
		"stop failed":   `UPDATE command SET status='failed' WHERE execution_id=$1`,
		"late start":    `INSERT INTO command(id, execution_id, kind, status, handed_out) VALUES ('late-'||$1,$1,'start','started',true)`,
		"other command": `INSERT INTO command(id, execution_id, kind, status) VALUES ('other-'||$1,$1,'poll','pending')`,
		"started":       `UPDATE execution SET started_at=now() WHERE id=$1`,
	}
	u := lastRun()
	n = spends()
	for name, dev := range unplacedDeviations {
		unplaced(u, dev)
		code, body = send("rel-unp-" + strings.ReplaceAll(name, " ", "-"))
		refused("unplaced "+name, code, body)
		if spends() != n {
			t.Fatalf("unplaced %s: decision reused", name)
		}
	}
	unplaced(u, "")
	if p, w := counts(); p != 3 || w <= p {
		t.Fatalf("unplaced counts = %d/%d, want 3 and a larger automatic count", p, w)
	}
	for _, id := range []string{"recover:" + taskID + ":1:1", "wake:" + u} {
		if err := automatic(id, "wake", "Fleet"); err == nil || !strings.Contains(err.Error(), "run budget reached") || spends() != n {
			t.Fatalf("automatic %s took the unplaced run's grant: err=%v spends=%d", id, err, spends())
		}
	}
	// Provenance, not the id, decides: a person's message with a caller-chosen `wake:` id is an ordinary reply,
	// and a folded turn that carries an owner-decision reply stays one.
	if err := automatic("wake:chosen-by-a-person", "", testOwnerEmail); err != nil || spends() != n+1 {
		t.Fatalf("ordinary message with a wake-looking id: err=%v spends=%d, want %d", err, spends(), n+1)
	}
	unplaced(lastRun(), "")
	n = spends()
	// The ordinary reply (source wake, request reply:<question>) gets it, exactly once.
	if err := automatic("reply:q-ordinary", "wake", "Fleet"); err != nil || spends() != n+1 {
		t.Fatalf("ordinary reply: err=%v spends=%d, want %d", err, spends(), n+1)
	}
	if err := automatic("reply:q-ordinary-2", "wake", "Fleet"); err == nil || spends() != n+1 {
		t.Fatalf("second reply admitted: err=%v spends=%d", err, spends())
	}
	unplaced(lastRun(), "")

	// A manual cancellation (no automaticStop) stays counted.
	before, _ := counts()
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,started_at,data) VALUES ('rel-manual','agent_run','cancelled',$1,$2,now(),'{"stopRequested":true}')`, pid, taskID)
	if after, _ := counts(); after != before+1 {
		t.Fatalf("manually cancelled run not counted: %d -> %d", before, after)
	}

	// Role drift: a freed writer decision never admits a review run.
	shape(lastRun(), "")
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		rs := agentSession{ID: "rel-rev", CreatedAt: nowMs(), ProjectID: pid, ReviewTaskID: taskID, Access: "read", Branch: ptr(false),
			Role: "reviewer", DirectedBy: testOwnerEmail, AgentConfig: jsonBytes(doc{"id": "claude-reviewer", "harness": "claude"})}
		if err := sessionPut(q, &rs); err != nil {
			return err
		}
		_, err := agentEnqueue(q, &rs, "Review.", "rel-rev-req", nil, nil, "", nil)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "run budget reached") {
		t.Fatalf("freed writer decision admitted a review run: %v", err)
	}

	// A tombstoned run is ambiguous history: it never frees the decision.
	n = spends()
	tomb := lastRun()
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		if err := q.db().TxShowDeleted(q.ctx(), "on"); err != nil {
			return err
		}
		_, err := q.tx.Exec(q.ctx(), `UPDATE execution SET tombstoned_at=now() WHERE id=$1`, tomb)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	code, body = send("rel-tomb")
	refused("tombstoned run", code, body)
	if spends() != n {
		t.Fatalf("tombstoned run freed the decision")
	}

	// Reconciliation: the released slot closes the stop's Problem and the earlier audit stays.
	if err := auditTaskRunBudgets(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	var reached int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='run-budget'`, "task:"+taskID).Scan(&reached); err != nil || reached != 1 {
		t.Fatalf("earlier run-budget audit changed: %d %v", reached, err)
	}
}

// The indexable lineage predicate retains JSON containment semantics, including non-string values.
func TestTaskRunBudgetLineagePredicateMatchesContainment(t *testing.T) {
	e := openTestCoordinator(t, false)
	var bad int
	err := e.ownerStore.pool.QueryRow(e.ctx, `WITH samples(data, id) AS (VALUES
 ('{}'::jsonb, '1'::text), ('{"hostFaultOf":"1"}'::jsonb, '1'),
 ('{"hostFaultOf":1}'::jsonb, '1'), ('{"hostFaultOf":null}'::jsonb, '1'),
 ('{"nativeResumeOf":"1"}'::jsonb, '1'), ('{"nativeResumeOf":1}'::jsonb, '1'),
 ('{"hostFaultOf":["1"]}'::jsonb, '1'))
 SELECT count(*) FROM samples WHERE
 (data @> jsonb_build_object('hostFaultOf', id) OR data @> jsonb_build_object('nativeResumeOf', id))
 IS DISTINCT FROM
 ((data ? 'hostFaultOf' AND data->>'hostFaultOf'=id AND data @> jsonb_build_object('hostFaultOf',id)) OR
  (data ? 'nativeResumeOf' AND data->>'nativeResumeOf'=id AND data @> jsonb_build_object('nativeResumeOf',id)))`).Scan(&bad)
	if err != nil || bad != 0 {
		t.Fatalf("lineage predicate: %d mismatches, %v", bad, err)
	}
}
