package main

import (
	"errors"
	"testing"
	"time"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// Managed result acceptance must still recognize older publication receipts
// without widening the exact PR or project identity.
func TestTaskDeliveryPublisherRetainsLegacyIdentity(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, otherProject = "fleet", "other"
	const target = "publishing:TaskQOrg/Fleet"
	const branch = "fleet/publisher-identity-fixture"
	const head = "0123456789012345678901234567890123456789"
	taskID, firstRun, otherRun := newID(), newID(), newID()
	firstAt := time.Date(2025, 4, 8, 10, 0, 0, 0, time.UTC)
	lifecycleSQL(t, e, `INSERT INTO task(id,title,state,project_id)
		VALUES($1,'Synthetic installed delivery','paused',$2)`, taskID, project)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,task_id,project_id,state,observation)
		VALUES($1,'agent_run',$3,$4,'succeeded','confirmed'),($2,'agent_run',$3,$4,'succeeded','confirmed')`,
		firstRun, otherRun, taskID, project)

	receipt := func(receiptProject, field string, at time.Time, value doc) {
		t.Helper()
		value["host"], value["branch"], value["headSha"] = "GitHub.com", branch, head
		lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,actor,project_id,at,value)
			VALUES($1,$2,$3,'fixture',$4,$5,$6::jsonb)`, newID(), target, field, receiptProject, at, jsonBytes(value))
	}
	receipt(project, "publish_draft", firstAt, doc{"executionId": firstRun, "number": 42})
	receipt(project, "publish_draft", firstAt.Add(3*time.Hour), doc{"sourceExecutionId": otherRun, "number": 42})
	receipt(project, "republish_draft", firstAt.Add(time.Hour), doc{"sourceExecutionId": "", "executionId": firstRun, "number": "42"})
	receipt(project, "publish_draft", firstAt, doc{"sourceExecutionId": otherRun, "number": "0042"})
	receipt(otherProject, "publish_draft", firstAt, doc{"sourceExecutionId": otherRun, "number": 42})

	for _, tc := range []struct {
		name, number, wantRun string
	}{
		{"latest receipt selects publisher, first receipt supplies timestamp", "42", firstRun},
		{"legacy leading zeros are exact text", "0042", otherRun},
		{"different number has no receipt", "042", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			arg := db.TaskDeliveryPublisherParams{ProjectID: project, TaskID: taskID, Repo: "taskqorg/fleet",
				Host: "github.com", Branch: branch, HeadSha: head, Number: tc.number}
			// The application role's wildcard scope can see the foreign receipt.
			// The query itself must still enforce its requested project.
			var got db.TaskDeliveryPublisherRow
			err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
				got, err = q.db().TaskDeliveryPublisher(q.ctx(), arg)
				return err
			})
			if tc.wantRun == "" {
				if !errors.Is(err, pgx.ErrNoRows) {
					t.Fatalf("publisher %+v, err %v, want no receipt", got, err)
				}
				return
			}
			if err != nil || got.ExecutionID != tc.wantRun || !got.PublishedAt.Valid || !got.PublishedAt.Time.Equal(firstAt) {
				t.Fatalf("publisher %+v, err %v, want %s first published at %s", got, err, tc.wantRun, firstAt)
			}
		})
	}
}
