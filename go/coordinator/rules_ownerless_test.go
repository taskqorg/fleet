package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// Owner rule, 2026-12-13: a Problem without an owner bot for over an hour raises an alert through the rules.
// P-2720 (stall at the owner stage) and P-2808 (review replan) waited on their own routes with no owner bot.
func TestProblemOwnerlessRule(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := time.Now().UTC()
	code := func(id string) string {
		t.Helper()
		var seq int64
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT seq FROM problem WHERE id=$1`, id).Scan(&seq); err != nil {
			t.Fatal(err)
		}
		return problemCode(seq)
	}
	find := func() *contract.Finding {
		t.Helper()
		findings, _, err := stateRules(e.ctx, e.app, map[string]bool{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range findings {
			if findings[i].Rule == problemOwnerlessRule {
				return &findings[i]
			}
		}
		return nil
	}
	fresh := seedUnownedProblem(t, e, "task-recovery", "hello-world", `{}`, now.Add(-59*time.Minute))
	if f := find(); f != nil {
		t.Fatalf("a Problem ownerless for under an hour was reported: %+v", f)
	}
	stalled := seedUnownedProblem(t, e, "task-recovery", "hello-world", `{}`, now.Add(-3*time.Hour))
	replan := seedUnownedProblem(t, e, "review-convergence", "hello-world", `{}`, now.Add(-2*time.Hour))
	lifecycleSQL(t, e, `UPDATE problem SET stall_stage='owner', phase='escalated' WHERE id=$1`, stalled)
	// Not counted: an owned Problem, a closed one, the exempt sources and the finding's own Problem.
	owned := seedUnownedProblem(t, e, "direct", "hello-world", `{}`, now.Add(-2*time.Hour))
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ('ownerless-bot','hello-world',$1,1)`, testOwnerEmail)
	lifecycleSQL(t, e, `UPDATE problem SET owner_bot_id='ownerless-bot' WHERE id=$1`, owned)
	closed := seedUnownedProblem(t, e, "direct", "hello-world", `{}`, now.Add(-2*time.Hour))
	lifecycleSQL(t, e, `UPDATE problem SET state='closed', closed_at=now(), close_reason='fixed' WHERE id=$1`, closed)
	for _, source := range []string{"reader-watch", "watchdog", "breaker"} {
		seedUnownedProblem(t, e, source, "hello-world", `{}`, now.Add(-2*time.Hour))
	}
	own := seedUnownedProblem(t, e, "rules", "hello-world", `{}`, now.Add(-2*time.Hour))
	lifecycleSQL(t, e, `UPDATE problem SET cause=$2 WHERE id=$1`, own, problemOwnerlessCause)

	f := find()
	want := []string{code(stalled), code(replan)}
	if f == nil || f.Cause != problemOwnerlessCause || f.Value != 2 || !slices.Equal(f.Exemplars, want) {
		t.Fatalf("ownerless finding = %+v, want %v oldest first", f, want)
	}
	if f.Text == nil || !strings.Contains(*f.Text, "2 open Problems have had no owner bot for over 1h0m0s: "+strings.Join(want, ", ")) {
		t.Fatalf("ownerless text = %v", f.Text)
	}
	if ruleProblemSeverity(f.Rule, contract.HostDiskCapacity{}) != contract.ProblemSeverityNormal {
		t.Fatal("the ownerless alert is a normal Problem")
	}
	// Each gets an owner bot or closes: the finding clears, and the sync closes its Problem.
	lifecycleSQL(t, e, `UPDATE problem SET owner_bot_id='ownerless-bot' WHERE id=ANY($1)`, []string{stalled, replan})
	if f := find(); f != nil {
		t.Fatalf("finding after every Problem got an owner: %+v", f)
	}
	_ = fresh
}

func TestOwnerlessFindingText(t *testing.T) {
	one, ok := ownerlessFinding([]int64{7})
	if !ok || *one.Text != "1 open Problem has had no owner bot for over 1h0m0s: P-7. Read each with problem_get and give it an actor." {
		t.Fatalf("one = %v %v", ok, one.Text)
	}
	seqs := make([]int64, 23)
	for i := range seqs {
		seqs[i] = int64(i + 1)
	}
	many, _ := ownerlessFinding(seqs)
	if len(many.Exemplars) != 23 || !strings.Contains(*many.Text, "P-20 and 3 more.") || strings.Contains(*many.Text, "P-21") {
		t.Fatalf("many = %s", *many.Text)
	}
	if _, ok := ownerlessFinding(nil); ok {
		t.Fatal("no ownerless Problem, no finding")
	}
}
