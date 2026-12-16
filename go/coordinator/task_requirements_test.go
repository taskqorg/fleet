package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

const t918Outcome = `- The intended people-management agent manages groups and project memberships with audit, through the outside MCP dispatcher.
- Seed Gradus and Alina after release, verify the roster and transfer the CS grant from Simon to Gradus.
Landing: wait`

func TestRequirementTexts(t *testing.T) {
	got := requirementTexts(t918Outcome)
	for _, in := range []string{"- Landing: wait\n\n  Verify the installed target.", "- A.\n\n  Second paragraph of A.\n\nLanding: wait", "- A.\n- Landing: wait", "1. B.\n2. Stop condition: done\n   wrapped", "* C.\n* Time box: 90 minutes"} {
		if got := requirementTexts(in); len(got) > 1 || len(got) == 1 && (strings.Contains(got[0], "Landing") || strings.Contains(got[0], "Verify")) {
			t.Fatalf("control line in %q: %q", in, got)
		}
	}
	if len(got) != 2 || requirementID(got[0]) == requirementID(got[1]) || strings.Contains(got[1], "Landing") {
		t.Fatalf("list items: %q", got)
	}
	if got := requirementTexts("First paragraph\nstill first.\n\nSecond.\n\nStop condition: x"); len(got) != 2 || got[0] != "First paragraph still first." {
		t.Fatalf("paragraphs: %q", got)
	}
}

func reqFixture(t *testing.T, e *testCoordEnv, outcome, requirements string) string {
	t.Helper()
	id := newID()
	lifecycleSQL(t, e, "INSERT INTO task(id,title,state,directed_by,expected_outcome,completion_requirements) VALUES($1,$1,'in_progress',$2,$3,$4::jsonb)",
		id, testOwnerEmail, outcome, requirements)
	return id
}

func reqRows(t *testing.T, e *testCoordEnv, id string) map[string]contract.TaskRequirement {
	t.Helper()
	var raw []byte
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT requirement_rows FROM task WHERE id=$1`, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var rows []contract.TaskRequirement
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("rows %q: %v", raw, err)
	}
	out := map[string]contract.TaskRequirement{}
	for _, r := range rows {
		out[r.Id] = r
	}
	return out
}

func reqWrite(t *testing.T, e *testCoordEnv, f func(q *Request) error) {
	t.Helper()
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, f); err != nil {
		t.Fatal(err)
	}
}

func requireOpenTracked(t *testing.T, r contract.TaskRequirement) {
	t.Helper()
	if r.Disposition != reqOpen && r.Disposition != reqTransferred || r.Assignee == nil || *r.Assignee == "" || r.Readback == nil || *r.Readback == "" || r.SourceDecision == "" {
		t.Fatalf("not an open tracked row: %+v", r)
	}
}

// T-FLT-918: manual acceptance with an unproven live check keeps both requirements open, terminal cleanup included.
func TestRequirementRowsStayOpenAfterUnprovenAcceptance(t *testing.T) {
	e := openTestCoordinator(t, false)
	id := reqFixture(t, e, t918Outcome, `{"liveCheck":"Site agents read returns 200 for the intended caller"}`)
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,rule,text,data) VALUES($1||'-p','cause:'||$1,'task-recovery','','Recovery',jsonb_build_object('taskId',$1::text))`, id)
	reqWrite(t, e, func(q *Request) error { return acceptTaskResult(q, id, testOwnerEmail, nil, acceptanceBasis{}) })
	rows := reqRows(t, e, id)
	if len(rows) != 2 {
		t.Fatalf("rows: %v", rows)
	}
	for _, r := range rows {
		requireOpenTracked(t, r)
	}
	if s := terminalLinkStates(t, e, id+"-p")[id+"-p"]; s != "closed" {
		t.Fatalf("cleanup did not run: %s", s)
	}
}

func TestRequirementRowsProvenAcceptanceAndGap(t *testing.T) {
	e := openTestCoordinator(t, false)
	proof := acceptanceBasis{delivery: &deliveryMergedPR{Repo: "taskqorg/fleet", Number: 1, Stage: "installed"}}
	// An acceptance settles only the rows it names; automatic acceptance names none.
	one := reqFixture(t, e, t918Outcome, `{}`)
	reqWrite(t, e, func(q *Request) error {
		task, err := taskLoad(q, one)
		if err != nil {
			return err
		}
		_, err = reconcileTaskRequirements(q, task, requirementClosure{Trigger: "accepted", Settle: map[string][]contract.TaskRequirementEvidence{requirementID(requirementTexts(t918Outcome)[0]): {{Ref: "accepted by owner, naming this requirement"}, {Ref: "delivery proof"}}}})
		return err
	})
	for id, r := range reqRows(t, e, one) {
		named := id == requirementID(requirementTexts(t918Outcome)[0])
		if named && (r.Disposition != reqSatisfied || len(r.Evidence) != 2 || r.Evidence[0].CheckedAt == "" || r.Assignee != nil) {
			t.Fatalf("named row: %+v", r)
		}
		if !named {
			requireOpenTracked(t, r)
		}
	}
	// Automatic acceptance proves the result, not each row; both stay open.
	two := reqFixture(t, e, t918Outcome, `{}`)
	reqWrite(t, e, func(q *Request) error { return acceptTaskResult(q, two, testOwnerEmail, nil, proof) })
	for _, r := range reqRows(t, e, two) {
		requireOpenTracked(t, r)
	}
	gap := reqFixture(t, e, t918Outcome, `{}`)
	reqWrite(t, e, func(q *Request) error {
		return acceptTaskResult(q, gap, deliveryActor, nil, acceptanceBasis{policy: "installed delivery with a recorded verification gap", gap: true,
			gapDetail: "fixture missing for the intended caller", observed: []contract.TaskRequirementEvidence{{Ref: "live check k1: fixture missing", CheckedAt: "2026-12-16T09:00:00Z"}}})
	})
	for _, r := range reqRows(t, e, gap) {
		requireOpenTracked(t, r)
		if r.Note == nil || !strings.Contains(*r.Note, "fixture missing") || len(r.Evidence) != 1 {
			t.Fatalf("gap not kept on the row: %+v", r)
		}
	}
}

func TestRequirementRowsSurviveReplan(t *testing.T) {
	e := openTestCoordinator(t, false)
	id := reqFixture(t, e, t918Outcome, `{}`)
	keep := requirementTexts(t918Outcome)
	reqWrite(t, e, func(q *Request) error {
		task, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		_, err = reconcileTaskRequirements(q, task, requirementClosure{Trigger: "replan", Source: "review replan P1", NextText: "- A narrower first item only.\n- " + keep[1]})
		return err
	})
	rows := reqRows(t, e, id)
	if len(rows) != 3 || rows[requirementID(keep[0])].Disposition != reqOpen {
		t.Fatalf("replan dropped or lost a row: %v", rows)
	}
	for _, r := range rows {
		requireOpenTracked(t, r)
	}
	if rows[requirementID("A narrower first item only.")].SourceDecision != "review replan P1" {
		t.Fatalf("new row not sourced to the replan: %+v", rows)
	}
}

// Replacement: transfer tracks the successor; proof settles only its own row; the cancel cleanup leaves rows alone.
func TestRequirementRowsTransferAndSettle(t *testing.T) {
	e := openTestCoordinator(t, false)
	pred := reqFixture(t, e, t918Outcome, `{}`)
	succ := reqFixture(t, e, "- Nothing else.", `{}`)
	texts := requirementTexts(t918Outcome)
	agent, seed := requirementID(texts[0]), requirementID(texts[1])
	reqWrite(t, e, func(q *Request) error {
		if _, err := taskTransition(q, pred, "cancel", ""); err != nil {
			return err
		}
		task, err := taskLoad(q, pred)
		if err != nil {
			return err
		}
		next, err := taskLoad(q, succ)
		if err != nil {
			return err
		}
		_, err = reconcileTaskRequirements(q, task, requirementClosure{Trigger: "transfer", Successor: &next})
		return err
	})
	p, s := reqRows(t, e, pred), reqRows(t, e, succ)
	for _, id := range []string{agent, seed} {
		requireOpenTracked(t, p[id])
		if p[id].Disposition != reqTransferred || p[id].Successor == nil || *p[id].Successor != succ || len(s[id].Origins) != 1 || s[id].Origins[0].TaskId != pred {
			t.Fatalf("transfer not linked: %+v / %+v", p[id], s[id])
		}
	}
	reqWrite(t, e, func(q *Request) error {
		next, err := taskLoad(q, succ)
		if err != nil {
			return err
		}
		if err := settleAttestedRequirements(q, next, &contract.TaskLiveCheckAttachRequest{Outcome: "affirmative", Complete: true,
			Observed: "roster verified", RequirementIds: []string{seed}}, "att1", false); err != nil {
			t.Fatalf("an uncounted check must be retained, not refused: %v", err)
		}
		if rows := taskRequirementRowsOf(next); len(rows) > 0 && rows[0].Disposition == reqSatisfied {
			t.Fatal("an uncounted check settled rows")
		}
		return settleAttestedRequirements(q, next, &contract.TaskLiveCheckAttachRequest{Outcome: "affirmative", Complete: true,
			Observed: "roster verified", CheckedAt: " 2026-12-16T10:00:00Z ", RequirementIds: []string{seed, "stale-id"}}, "att1", true)
	})
	p, s = reqRows(t, e, pred), reqRows(t, e, succ)
	if len(p[seed].Evidence) != 1 || p[seed].Evidence[0].CheckedAt != " 2026-12-16T10:00:00Z " || p[seed].Evidence[0].Ref == "" {
		t.Fatalf("predecessor evidence lost its reference or time: %+v", p[seed].Evidence)
	}
	if p[seed].Disposition != reqSatisfied || len(p[seed].Evidence) == 0 || s[seed].Disposition != reqSatisfied {
		t.Fatalf("seed not settled: %+v / %+v", p[seed], s[seed])
	}
	if p[agent].Disposition != reqTransferred || s[agent].Disposition != reqOpen {
		t.Fatalf("settle leaked to the other requirement: %+v / %+v", p[agent], s[agent])
	}
}

// Two predecessors with the same requirement transfer into one successor: both keep their return link.
func TestRequirementRowsDuplicateTransfers(t *testing.T) {
	e := openTestCoordinator(t, false)
	a, b := reqFixture(t, e, "- Shared requirement.", `{}`), reqFixture(t, e, "- Shared requirement.", `{}`)
	succ := reqFixture(t, e, "- Own work.", `{}`)
	id := requirementID("Shared requirement.")
	reqWrite(t, e, func(q *Request) error {
		for _, p := range []string{a, b} {
			task, err := taskLoad(q, p)
			if err != nil {
				return err
			}
			next, err := taskLoad(q, succ)
			if err != nil {
				return err
			}
			if _, err := reconcileTaskRequirements(q, task, requirementClosure{Trigger: "transfer", Successor: &next}); err != nil {
				return err
			}
		}
		next, err := taskLoad(q, succ)
		if err != nil {
			return err
		}
		return settleAttestedRequirements(q, next, &contract.TaskLiveCheckAttachRequest{Outcome: "affirmative", Complete: true, Observed: "done", RequirementIds: []string{id}}, "att2", true)
	})
	if n := len(reqRows(t, e, succ)[id].Origins); n != 2 {
		t.Fatalf("origins: %d", n)
	}
	for _, p := range []string{a, b} {
		if r := reqRows(t, e, p)[id]; r.Disposition != reqSatisfied {
			t.Fatalf("predecessor %s not settled: %+v", p, r)
		}
	}
}

var _ = db.Task{}

// F3: rows recorded before an edit keep the requirement the edit removed, through the replan.
func TestRequirementRowsRecordedBeforeEdit(t *testing.T) {
	e := openTestCoordinator(t, false)
	id := reqFixture(t, e, "- A.\n- B.", `{}`)
	reqWrite(t, e, func(q *Request) error { return recordTaskRequirements(q, id) })
	lifecycleSQL(t, e, "UPDATE task SET expected_outcome='- A.\n- C.' WHERE id=$1", id)
	reqWrite(t, e, func(q *Request) error { return recordTaskRequirements(q, id) }) // the edit path records the new text too
	if rows := reqRows(t, e, id); len(rows) != 3 {
		t.Fatalf("edit did not record C: %v", rows)
	}
	lifecycleSQL(t, e, "UPDATE task SET expected_outcome='- A.' WHERE id=$1", id)
	reqWrite(t, e, func(q *Request) error {
		task, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		_, err = reconcileTaskRequirements(q, task, requirementClosure{Trigger: "replan"})
		return err
	})
	if rows := reqRows(t, e, id); len(rows) != 3 || rows[requirementID("B.")].Disposition != reqOpen {
		t.Fatalf("B lost: %v", rows)
	}
}

// A predecessor transferred after the successor's proof is still linked as an origin.
func TestRequirementRowsOriginAfterProof(t *testing.T) {
	e := openTestCoordinator(t, false)
	a, succ := reqFixture(t, e, "- Shared requirement.", `{}`), reqFixture(t, e, "- Shared requirement.", `{}`)
	id := requirementID("Shared requirement.")
	reqWrite(t, e, func(q *Request) error {
		next, err := taskLoad(q, succ)
		if err != nil {
			return err
		}
		if _, err := reconcileTaskRequirements(q, next, requirementClosure{Trigger: "settle", Settle: map[string][]contract.TaskRequirementEvidence{id: {{Ref: "proof", CheckedAt: "2026-12-16T08:00:00Z"}}}}); err != nil {
			return err
		}
		task, err := taskLoad(q, a)
		if err != nil {
			return err
		}
		_, err = reconcileTaskRequirements(q, task, requirementClosure{Trigger: "transfer", Successor: &next})
		return err
	})
	if len(reqRows(t, e, succ)[id].Origins) != 1 || reqRows(t, e, a)[id].Disposition != reqSatisfied {
		t.Fatalf("origin lost: %+v / %+v", reqRows(t, e, succ)[id], reqRows(t, e, a)[id])
	}
}

func TestRequirementTextsIndentedProse(t *testing.T) {
	if got := requirementTexts("Verify the roster.\n\n  Verify the grant."); len(got) != 2 {
		t.Fatalf("separate paragraphs merged: %q", got)
	}
	if got := requirementTexts("- Verify.\n\n  More on it.\n- Other."); len(got) != 2 || !strings.Contains(got[0], "More on it") {
		t.Fatalf("list continuation: %q", got)
	}
}

// reqFailedRun is a reporting execution that finished at `ended`; its payload carries no finishedAt and its update time
// differs, so only the retained ended_at can name when it finished.
func reqFailedRun(t *testing.T, e *testCoordEnv, task string, ended time.Time) string {
	t.Helper()
	run := newID()
	lifecycleSQL(t, e, `INSERT INTO execution(id,task_id,kind,state,observation,started_at,ended_at,updated_at,data)
		VALUES($1,$2,'agent_run','succeeded','confirmed',$3,$4,$5,$6::jsonb)`, run, task, ended.Add(-time.Minute), ended, ended.Add(time.Hour),
		jsonBytes(doc{"report": doc{"outcome": "succeeded", "summary": "Delivered; live check failed"}}))
	return run
}

func requireGapEvidence(t *testing.T, rows map[string]contract.TaskRequirement, run, note string, ended time.Time) {
	t.Helper()
	if len(rows) == 0 {
		t.Fatal("no rows")
	}
	for _, r := range rows {
		requireOpenTracked(t, r)
		if r.Note == nil || !strings.Contains(*r.Note, note) {
			t.Fatalf("gap reason not kept: %+v", r)
		}
		ok := false
		for _, ev := range r.Evidence {
			ok = ok || strings.Contains(ev.Ref, run) && ev.CheckedAt == timeText(ended.UTC())
		}
		if !ok {
			t.Fatalf("observed check without its execution and finish time %s: %+v", timeText(ended.UTC()), r.Evidence)
		}
	}
}

// F1 + F7: accepting a legacy failed-check offer through question_answer keeps the gap and the failed check, with the
// reporting execution's retained finish time, on every row.
func TestRequirementRowsLegacyFailedCheckAcceptance(t *testing.T) {
	e := openTestCoordinator(t, false)
	id := reqFixture(t, e, "- Verify the roster.\n- Transfer the grant.", `{}`)
	ended := time.Date(2026, 12, 16, 9, 30, 0, 0, time.UTC)
	run := reqFailedRun(t, e, id, ended)
	reqWrite(t, e, func(q *Request) error { return recordTaskRequirements(q, id) })
	question := newID()
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,execution_id,text,state,data) VALUES($1,'acceptance',$2,$3,'Accept with the failed check: roster missing','open',$4::jsonb)`,
		question, id, run, jsonBytes(doc{"failedCheckExecutionId": run}))
	if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{"questionId": question, "answer": "accepted"}, e.ownerHeaders()); code != 200 {
		t.Fatalf("question_answer = %d %v", code, body)
	}
	requireGapEvidence(t, reqRows(t, e, id), run, "roster missing", ended)
}

// F7: task_accept on a failed-check offer and complete_with_gap both record the execution's ended_at, never its
// payload or update time.
func TestRequirementRowsGapFinishTime(t *testing.T) {
	e := openTestCoordinator(t, false)
	id := reqFixture(t, e, "- A.", `{}`)
	ended := time.Date(2026, 12, 16, 9, 30, 0, 0, time.UTC)
	run := reqFailedRun(t, e, id, ended)
	var basis acceptanceBasis
	var observed []contract.TaskRequirementEvidence
	reqWrite(t, e, func(q *Request) error {
		basis.failedCheck(q, run, "roster missing")
		observed = gapObserved(q, deliveredGap{key: "k1", runID: run, detail: "roster missing"})
		return nil
	})
	want := timeText(ended)
	if !basis.gap || len(basis.observed) != 1 || basis.observed[0].CheckedAt != want || !strings.Contains(basis.observed[0].Ref, run) {
		t.Fatalf("task_accept failed-check evidence: %+v", basis)
	}
	if len(observed) != 1 || observed[0].CheckedAt != want || !strings.Contains(observed[0].Ref, run) {
		t.Fatalf("complete_with_gap evidence: %+v", observed)
	}
}

// A gap close of a stored report keeps the observed check, naming its execution and finish time, like every gap close.
func TestRequirementRowsStoredReportGap(t *testing.T) {
	e := openTestCoordinator(t, false)
	id := reqFixture(t, e, t918Outcome, `{}`)
	ended := time.Date(2026, 12, 16, 9, 30, 0, 0, time.UTC)
	run := reqFailedRun(t, e, id, ended)
	reqWrite(t, e, func(q *Request) error {
		task, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		return completeDeliveredWithGap(q, task, deliveredGap{kind: gapStoredOriginal, key: "k1", runID: run, detail: "roster missing"})
	})
	requireGapEvidence(t, reqRows(t, e, id), run, "roster missing", ended)
}

// reqOffered is a task with two requirements and a delivered result awaiting a person's acceptance. Its rows are
// recorded unless preMigration: a task created before requirement rows has none until something reconciles it.
func reqOffered(t *testing.T, e *testCoordEnv, preMigration bool) (string, string) {
	t.Helper()
	id := reqFixture(t, e, "- Verify the roster.\n- Transfer the grant.", `{"acceptance":"human"}`)
	lifecycleSQL(t, e, `INSERT INTO execution(id,task_id,kind,state,observation,started_at,ended_at,data)
		VALUES($1,$2,'agent_run','succeeded','confirmed',now()-interval '2 minutes',now()-interval '1 minute',$3::jsonb)`,
		newID(), id, jsonBytes(doc{"report": doc{"outcome": "succeeded", "summary": "Roster verified"}}))
	if !preMigration {
		reqWrite(t, e, func(q *Request) error { return recordTaskRequirements(q, id) })
	}
	var detail contract.TaskDetail
	e.opInto(t, "task_request_acceptance", doc{"taskId": id}, e.ownerHeaders(), &detail)
	if detail.DeliveredResult == nil {
		t.Fatalf("no delivered result offer: state=%s", detail.State)
	}
	if preMigration && len(detail.Requirements) != 0 {
		t.Fatalf("fixture is not pre-migration: %+v", detail.Requirements)
	}
	return id, detail.DeliveredResult.ResultId
}

// task_accept settles only the rows the person names, through settleDeliveredResult and reconcileAcceptedRequirements,
// also on a task created before requirement rows existed.
func TestRequirementRowsTaskAcceptNamesRows(t *testing.T) {
	e := openTestCoordinator(t, false)
	named, other := requirementID("Verify the roster."), requirementID("Transfer the grant.")
	for _, pre := range []bool{false, true} {
		id, result := reqOffered(t, e, pre)
		var detail contract.TaskDetail
		e.opInto(t, "task_accept", doc{"taskId": id, "resultId": result, "requirementIds": []string{named}}, e.ownerHeaders(), &detail)
		if detail.State != contract.TaskStateCompleted {
			t.Fatalf("pre-migration=%t: state %s", pre, detail.State)
		}
		rows := reqRows(t, e, id)
		if len(rows) != 2 || rows[named].Disposition != reqSatisfied || len(rows[named].Evidence) == 0 || !strings.Contains(rows[named].Evidence[0].Ref, testOwnerEmail) {
			t.Fatalf("pre-migration=%t: named row not settled: %+v", pre, rows)
		}
		requireOpenTracked(t, rows[other])
	}
	// An unknown id is still refused, after the rows are recorded.
	id, result := reqOffered(t, e, true)
	if code, body := e.callJSON(t, "POST", "/api/ops/task_accept", doc{"taskId": id, "resultId": result, "requirementIds": []string{"nope"}}, e.ownerHeaders()); code != 400 {
		t.Fatalf("unknown row = %d %v", code, body)
	}
}

// A live check attached to a task created before requirement rows settles the row it names.
func TestRequirementRowsAttachPreMigration(t *testing.T) {
	e := openTestCoordinator(t, false)
	id := reqFixture(t, e, "- Verify the roster.\n- Transfer the grant.", `{}`)
	named := requirementID("Verify the roster.")
	reqWrite(t, e, func(q *Request) error {
		task, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		return settleAttestedRequirements(q, task, &contract.TaskLiveCheckAttachRequest{Outcome: "affirmative", Complete: true,
			Observed: "roster verified", CheckedAt: "2026-12-16T10:00:00Z", RequirementIds: []string{named}}, "att3", true)
	})
	rows := reqRows(t, e, id)
	if len(rows) != 2 || rows[named].Disposition != reqSatisfied || rows[named].Evidence[0].CheckedAt != "2026-12-16T10:00:00Z" {
		t.Fatalf("pre-migration attach: %+v", rows)
	}
	requireOpenTracked(t, rows[requirementID("Transfer the grant.")])
}
