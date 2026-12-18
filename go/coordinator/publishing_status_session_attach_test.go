package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestPublishingStatusRestoresReceiptAfterSessionTaskAttach(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, executor, repo = "cs", "c06-attach-host", "gradus/cyprusbz-next"
	e.registerHost(t, executor)

	task, otherTask, session, run, command := newID(), newID(), newID(), newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO task(id, project_id, title, directed_by)
		VALUES ($1, $3, 'Attach target', $4), ($2, $3, 'Direct target', $4)`, task, otherTask, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO session(id, project_id, directed_by) VALUES ($1, $2, $3)`, session, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, session_id, host_id, directed_by)
		VALUES ($1, 'agent_run', 'succeeded', 'confirmed', $2, $3, $4, $5)`, run, project, session, executor, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO command(id, execution_id, host_id, project_id, kind, status, payload)
		VALUES ($1, $2, $3, $4, 'start', 'completed', '{}')`, command, run, executor, project)

	pubMu.Lock()
	savedRecords, savedOutcomes := pubRecords, pubCmdOutcomes
	pubRecords, pubCmdOutcomes = make(map[string]cachedPublishingRecord), make(map[string]publishingCmdOutcome)
	pubMu.Unlock()
	deliveryMu.Lock()
	savedDelivery := deliveryLast
	deliveryLast = deliveryState{source: contract.DeliverySourceNone}
	deliveryMu.Unlock()
	t.Cleanup(func() {
		pubMu.Lock()
		pubRecords, pubCmdOutcomes = savedRecords, savedOutcomes
		pubMu.Unlock()
		deliveryMu.Lock()
		deliveryLast = savedDelivery
		deliveryMu.Unlock()
	})

	receipt := contract.PublishingHostRecord{
		HostId: executor, CommandId: &command, ExecutionId: &run, SourceExecutionId: &run,
		Action: ptr("publish_draft"), RequestId: ptr("c06-attach-before"), ProjectId: ptr(project),
		Provider: "gitlab", Host: "gitlab.ufobe.com", Repo: repo, Number: 301,
		Branch: "fleet/renamed-attach-fixture", HeadSha: strings.Repeat("a", 40), State: "OPEN",
		Result: jsonBytes(doc{"observedAt": time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)}),
	}
	q := &Request{app: e.app, host: &authHost{HostID: executor, Holder: testOwnerEmail}}
	if _, err := publishingRecordRoute(q, &receipt); err != nil {
		t.Fatal(err)
	}

	status := func(taskID string) contract.PublishingStatusReply {
		t.Helper()
		var reply contract.PublishingStatusReply
		e.opInto(t, "publishing_status", doc{"projectId": project, "taskId": taskID}, e.ownerHeaders(), &reply)
		return reply
	}
	requireSingle := func(label, taskID, sourceID string, number int64) {
		t.Helper()
		got := status(taskID)
		if len(got.Items) != 1 || len(got.Records) != 1 || got.Items[0].Number != number ||
			deref(got.Items[0].TaskId) != taskID || deref(got.Records[0].SourceExecutionId) != sourceID {
			t.Fatalf("%s: want one item for task %s from %s, got items=%+v records=%+v", label, taskID, sourceID, got.Items, got.Records)
		}
	}
	if got := status(task); len(got.Items) != 0 || len(got.Records) != 0 {
		t.Fatalf("standalone session already appeared on target task: %+v", got)
	}
	var attached contract.SessionTaskAttachReply
	e.opInto(t, "session_task_attach", doc{"sessionId": session, "taskId": task}, e.ownerHeaders(), &attached)
	if attached.SessionId != session || attached.TaskId != task {
		t.Fatalf("attach readback: %+v", attached)
	}
	var sourceTaskAbsent bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT task_id IS NULL FROM execution WHERE id=$1", run).Scan(&sourceTaskAbsent); err != nil || !sourceTaskAbsent {
		t.Fatalf("attach must leave the original run without a direct task: missing=%t err=%v", sourceTaskAbsent, err)
	}
	requireSingle("warm after attach", task, run, 301)

	pubMu.Lock()
	clear(pubRecords)
	clear(pubCmdOutcomes)
	pubMu.Unlock()

	// A direct task must win over the session's current task. A session in a
	// different project must not give a run access to this task.
	directRun, foreignRun, foreignSession := newID(), newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO session(id, project_id, task_id, directed_by) VALUES ($1, 'foreign-project', $2, $3)`,
		foreignSession, task, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, task_id, session_id, directed_by)
		VALUES ($1, 'agent_run', 'succeeded', 'confirmed', $3, $4, $5, $6),
		       ($2, 'agent_run', 'succeeded', 'confirmed', $3, NULL, $7, $6)`,
		directRun, foreignRun, project, otherTask, session, testOwnerEmail, foreignSession)
	for _, control := range []struct {
		run    string
		number int64
	}{{directRun, 302}, {foreignRun, 303}} {
		rec := receipt
		rec.SourceExecutionId, rec.ExecutionId, rec.Number = &control.run, &control.run, control.number
		rec.CommandId = nil
		lifecycleSQL(t, e, `INSERT INTO audit_log(id, target, field, actor, project_id, value)
			VALUES ($1, $2, 'publish_draft', $3, $4, $5)`, newID(), "publishing:"+repo, testOwnerEmail, project, jsonBytes(rec))
	}

	requireSingle("cold direct task", otherTask, directRun, 302)
	requireSingle("cold after attach", task, run, 301)
	requireSingle("repeated cold read", task, run, 301)

	// The same pre-attach source has no direct task, even when it queues or
	// cancels a different merge request after its session is attached.
	const queueNumber = 304
	branch := "fleet/renamed-attach-queue-fixture"
	at := time.Now().UTC().Add(-time.Minute)
	merge := receipt
	merge.Number, merge.Branch, merge.BaseBranch = queueNumber, branch, ptr("main")
	receive := func(b contract.PublishingHostRecord, action string, since time.Duration, facts doc) {
		t.Helper()
		b.Action = ptr(action)
		facts["observedAt"] = at.Add(since).Format(time.RFC3339Nano)
		b.Result = jsonBytes(facts)
		if _, err := publishingRecordRoute(q, &b); err != nil {
			t.Fatal(err)
		}
	}
	reset := func() {
		pubMu.Lock()
		clear(pubRecords)
		clear(pubCmdOutcomes)
		pubMu.Unlock()
	}
	checkQueue := func(label string, stage contract.DeliveryStage, source string) {
		t.Helper()
		var out contract.PublishingStatusReply
		e.opInto(t, "publishing_status", doc{"projectId": project, "taskId": task, "branch": branch}, e.ownerHeaders(), &out)
		if len(out.Items) != 1 || len(out.Records) != 1 || out.Items[0].Number != queueNumber ||
			out.Items[0].Stage != stage || deref(out.Items[0].TaskId) != task ||
			deref(out.Records[0].SourceExecutionId) != source {
			t.Fatalf("%s: want %s on attached task from source %q, got %+v", label, stage, source, out)
		}
	}
	merge.RequestId, merge.AutoMergeEnabled = ptr(newID()), ptr(true)
	receive(merge, "request_merge", time.Second, doc{})
	reset()
	checkQueue("cold queue after attach", contract.DeliveryStageMqWait, run)

	cancel := merge
	cancel.RequestId, cancel.AutoMergeEnabled = ptr(newID()), nil
	receive(cancel, "cancel_merge_request", 2*time.Second, doc{"cancelled": true})
	reset()
	checkQueue("cold cancellation by attached source", contract.DeliveryStagePrOpen, run)

	merge.RequestId = ptr(newID())
	receive(merge, "request_merge", 3*time.Second, doc{})
	ownerCommand, ownerRequest := newID(), newID()
	var ownerExecution string
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := insertPublishingCommand(q, executor, ownerCommand, contract.PublishingCommandPayload{
			Action: "cancel_merge_request", RequestId: ownerRequest, ProjectId: project,
			Provider: merge.Provider, Host: merge.Host, Repo: repo, Number: ptr(int64(queueNumber)), BaseBranch: "main",
		}); err != nil {
			return err
		}
		c, err := commandGet(q, ownerCommand)
		ownerExecution = c.ExecutionID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	cancel.CommandId, cancel.ExecutionId, cancel.SourceExecutionId = &ownerCommand, &ownerExecution, nil
	cancel.RequestId = &ownerRequest
	receive(cancel, "cancel_merge_request", 4*time.Second, doc{"alreadyInactive": true})
	checkQueue("warm owner cancellation keeps the renamed branch on the attached task", contract.DeliveryStagePrOpen, "")
	key := publishingRecordKey(project, publishingRecordToContract(&cancel, ""))
	pubMu.Lock()
	warm := pubRecords[key]
	pubMu.Unlock()
	if deref(warm.SourceExecutionId) != "" || warm.observedAt.IsZero() {
		t.Fatalf("status changed the cached owner receipt: %+v", warm)
	}
	checkOtherTask := func() {
		t.Helper()
		var out contract.PublishingStatusReply
		e.opInto(t, "publishing_status", doc{"projectId": project, "taskId": otherTask, "branch": branch}, e.ownerHeaders(), &out)
		if len(out.Items) != 0 || len(out.Records) != 0 {
			t.Fatalf("owner cancellation leaked to an unrelated task: %+v", out)
		}
	}
	checkOtherTask()

	// A later committed confirmation may be visible before its cache update.
	// The older warm record still has its own receipt and remains linkable.
	receive(cancel, "cancel_merge_request", 5*time.Second, doc{"alreadyInactive": true})
	pubMu.Lock()
	pubRecords[key] = warm
	pubMu.Unlock()
	checkQueue("warm cancellation with a newer confirmation in PostgreSQL", contract.DeliveryStagePrOpen, "")

	reset()
	checkQueue("cold owner cancellation keeps the attached task binding", contract.DeliveryStagePrOpen, "")
	checkOtherTask()

	// The owner can confirm an already inactive request when the task's
	// latest bound receipt also reports no active merge request.
	inactive := merge
	inactive.RequestId, inactive.AutoMergeEnabled = ptr(newID()), ptr(false)
	receive(inactive, "status", 6*time.Second, doc{})
	receive(cancel, "cancel_merge_request", 7*time.Second, doc{"alreadyInactive": true})
	checkQueue("warm owner cancellation with an already inactive bound receipt", contract.DeliveryStagePrOpen, "")
	checkOtherTask()
	reset()
	checkQueue("cold already inactive bound receipt", contract.DeliveryStagePrOpen, run)
}
