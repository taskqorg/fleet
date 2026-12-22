package main

import (
	"strings"
	"testing"
	"time"
)

const blockerProject = "hello-world"

func taskBlockerFixture(t *testing.T, e *testCoordEnv, project, bot, director string, at time.Time) (task, session, run, question string) {
	t.Helper()
	task, session, run, question = newID(), newID(), newID(), newID()
	lifecycleTask(t, e, task, session, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,directed_by=$3,state='waiting',wait_reason='question' WHERE id=$1`, task, project, director)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, session, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, run, project)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,session_id,execution_id,asked_by,asked_at,text,addressed_to,data)
		VALUES ($1,'operator_decision',$2,$3,$4,$5,'execution:'||$5,$6,'Invented CI blocker',$7,'{"blocker":"technical"}')`,
		question, project, task, session, run, at, "bot:"+bot)
	return task, session, run, question
}

func TestTaskBlockerDeliveryEvidence(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second)
	stamp := at.Format(time.RFC3339)
	pr := deliveryMergedPR{Number: 42, Branch: "fleet/invented", HeadSHA: strings.Repeat("a", 40)}
	for _, tc := range []struct {
		name, want string
		update     func(*deliveryMergedPR, *deliveryEvidence)
	}{
		{"closed", "the change request closed", func(p *deliveryMergedPR, _ *deliveryEvidence) { p.Stage, p.ClosedAt = "closed", stamp }},
		{"exact pipeline success", "the required pipeline passed", func(p *deliveryMergedPR, e *deliveryEvidence) {
			e.Changes[p.Number] = deliveryRevision{Head: p.HeadSHA, Branch: p.Branch, Pipeline: &glMRPipeline{SHA: p.HeadSHA, Status: "success", UpdatedAt: stamp}}
		}},
		{"pipeline for another head", "", func(p *deliveryMergedPR, e *deliveryEvidence) {
			e.Changes[p.Number] = deliveryRevision{Head: p.HeadSHA, Branch: p.Branch, Pipeline: &glMRPipeline{SHA: "old head", Status: "success", UpdatedAt: stamp}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, evidence := pr, deliveryEvidence{Changes: map[int64]deliveryRevision{}}
			tc.update(&p, &evidence)
			got, observed := taskBlockerDeliveryFact(p, evidence)
			if got != tc.want || tc.want != "" && !observed.Equal(at) {
				t.Fatalf("delivery fact = %q at %s, want %q", got, observed, tc.want)
			}
		})
	}
}

// Model rows written by earlier versions without weakening the running guard.
func legacyTechnicalRoute(t *testing.T, e *testCoordEnv, sql string, args ...any) {
	t.Helper()
	tx, err := e.ownerStore.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.ctx)
	if _, err = tx.Exec(e.ctx, "ALTER TABLE question DISABLE TRIGGER assign_question_class"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(e.ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(e.ctx, "SET CONSTRAINTS ALL IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(e.ctx, "ALTER TABLE question ENABLE TRIGGER assign_question_class"); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
}
