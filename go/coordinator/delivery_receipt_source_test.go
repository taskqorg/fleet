package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestDeliveryCompletionReceiptSourceKey(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, otherProject = "receipt-project", "receipt-other-project"
	const task, otherTask = "receipt-task", "receipt-other-task"
	head := strings.Repeat("a", 40)
	lifecycleSQL(t, e, "INSERT INTO task(id,project_id,title) VALUES ($1,$2,'Receipt'),($3,$4,'Other receipt')", task, project, otherTask, otherProject)
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,task_id)
		VALUES ('receipt-session',$1,$2),('receipt-other-session',$1,$2),('receipt-cross-project-session',$3,$4)`,
		project, task, otherProject, otherTask)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,session_id)
		VALUES ('receipt-caller','agent_run','failed','confirmed',$1,$2,'receipt-session'),
			('receipt-source','agent_run','succeeded','confirmed',$1,$2,'receipt-session'),
			('receipt-other-source','agent_run','succeeded','confirmed',$1,$2,'receipt-other-session'),
			('receipt-cross-project-source','agent_run','succeeded','confirmed',$3,$4,'receipt-cross-project-session')`,
		project, task, otherProject, otherTask)
	add := func(id, target, field, projectID, source, title, failure string, result doc) {
		t.Helper()
		record := doc{
			"sourceExecutionId": source, "repo": "invented/repo", "host": "github.com", "number": "legacy-number",
			"headSha": head, "state": "OPEN", "title": title, "error": failure, "result": result,
		}
		lifecycleSQL(t, e, "INSERT INTO audit_log(id,target,field,actor,project_id,value) VALUES ($1,$2,$3,'fixture',$4,$5)",
			id, target, field, projectID, jsonBytes(record))
	}
	const target = "publishing:invented/repo"
	add("receipt-proof", target, "status", project, "receipt-source", "earlier exact receipt", "",
		doc{"mergeStateStatus": "BEHIND", "statusCheckRollup": []string{"required"}})
	add("receipt-current", target, "publish_draft", project, "receipt-caller", "current", "", doc{"current": true})
	add("receipt-other", target, "publish_draft", project, "receipt-other-source", "other session", "", doc{})
	add("receipt-other-project", target, "publish_draft", otherProject, "receipt-source", "wrong project", "", doc{})
	add("receipt-other-target", "other:invented/repo", "publish_draft", project, "receipt-source", "wrong target", "", doc{})
	add("receipt-other-action", target, "merge_refused", project, "receipt-source", "wrong action", "", doc{})

	// Older partial expression indexes skip failed receipts. The new index can
	// cover these historical inputs without storing the original string as a key.
	var longID strings.Builder
	for n := range 64 {
		fmt.Fprintf(&longID, "%x", sha256.Sum256([]byte(fmt.Sprint(n))))
	}
	add("receipt-long", target, "publish_draft", project, longID.String(), "failed receipt", "fixture refusal", doc{})

	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		var role string
		var enforced bool
		var keyLength int
		if err := q.tx.QueryRow(q.ctx(), `SELECT current_user, row_security_active('audit_log'),
			octet_length(publishing_receipt_source_key) FROM audit_log WHERE id='receipt-long'`).Scan(&role, &enforced, &keyLength); err != nil {
			return err
		}
		if role != "fleet_app" || !enforced || keyLength != 32 {
			t.Fatalf("receipt index key size or authority: %d, role %s, RLS %t", keyLength, role, enforced)
		}
		got, err := q.db().DeliveryCompletionReceipt(q.ctx(), "receipt-caller")
		if err != nil {
			return err
		}
		var receipt struct {
			Title  string
			Result struct {
				Current           bool
				MergeStateStatus  string
				StatusCheckRollup []string
			}
		}
		if err := json.Unmarshal(got.Value, &receipt); err != nil {
			return err
		}
		if receipt.Title != "current" || !receipt.Result.Current || receipt.Result.MergeStateStatus != "BEHIND" ||
			len(receipt.Result.StatusCheckRollup) != 1 || receipt.Result.StatusCheckRollup[0] != "required" {
			t.Fatalf("did not combine current receipt and matching prior evidence: %s", got.Value)
		}
		for _, noReceipt := range []string{"receipt-cross-project-source", "receipt-missing-caller"} {
			if _, err := q.db().DeliveryCompletionReceipt(q.ctx(), noReceipt); !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("receipt for %q: expected no rows, got %v", noReceipt, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
