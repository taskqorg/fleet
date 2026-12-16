package main

import (
	"encoding/json"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

const t918Outcome = `- The intended people-management agent manages groups and project memberships with audit, through the outside MCP dispatcher.
- Seed Gradus and Alina after release, verify the roster and transfer the CS grant from Simon to Gradus.
Landing: wait`

func TestRequirementTexts(t *testing.T) {
	got := requirementTexts(t918Outcome)
	if len(got) != 2 || requirementID(got[0]) == requirementID(got[1]) {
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
	clean := reqFixture(t, e, t918Outcome, `{}`)
	reqWrite(t, e, func(q *Request) error { return acceptTaskResult(q, clean, testOwnerEmail, nil, acceptanceBasis{}) })
	for _, r := range reqRows(t, e, clean) {
		if r.Disposition != reqSatisfied || len(r.Evidence) == 0 || r.Assignee != nil {
			t.Fatalf("clean acceptance row: %+v", r)
		}
	}
	gap := reqFixture(t, e, t918Outcome, `{}`)
	reqWrite(t, e, func(q *Request) error {
		return acceptTaskResult(q, gap, deliveryActor, nil, acceptanceBasis{policy: "installed delivery with a recorded verification gap", gap: true})
	})
	for _, r := range reqRows(t, e, gap) {
		requireOpenTracked(t, r)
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
		_, err = reconcileTaskRequirements(q, task, requirementClosure{Trigger: "replan", NextText: "- A narrower first item only.\n- " + keep[1]})
		return err
	})
	rows := reqRows(t, e, id)
	if len(rows) != 3 || rows[requirementID(keep[0])].Disposition != reqOpen {
		t.Fatalf("replan dropped or lost a row: %v", rows)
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
		if p[id].Disposition != reqTransferred || p[id].Successor == nil || *p[id].Successor != succ || s[id].Origin == nil || s[id].Origin.TaskId != pred {
			t.Fatalf("transfer not linked: %+v / %+v", p[id], s[id])
		}
	}
	reqWrite(t, e, func(q *Request) error {
		next, err := taskLoad(q, succ)
		if err != nil {
			return err
		}
		_, err = reconcileTaskRequirements(q, next, requirementClosure{Trigger: "settle", Settle: map[string][]string{seed: {"readback: roster verified"}}})
		return err
	})
	p, s = reqRows(t, e, pred), reqRows(t, e, succ)
	if p[seed].Disposition != reqSatisfied || len(p[seed].Evidence) == 0 || s[seed].Disposition != reqSatisfied {
		t.Fatalf("seed not settled: %+v / %+v", p[seed], s[seed])
	}
	if p[agent].Disposition != reqTransferred || s[agent].Disposition != reqOpen {
		t.Fatalf("settle leaked to the other requirement: %+v / %+v", p[agent], s[agent])
	}
}

var _ = db.Task{}
