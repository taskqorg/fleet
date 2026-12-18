package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestPublishingStatusRestartRetainsLinkedOnlyStatus(t *testing.T) {
	e := openTestCoordinator(t, false)
	const executor, project, provider, host, repo, number = "c06-restart-host", "cs", "gitlab", "gitlab.ufobe.com", "gradus/cyprusbz-next", 289
	e.registerHost(t, executor)
	task, sid, run, cmd := newID(), newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run, "running")
	for _, row := range []struct{ table, id string }{{"task", task}, {"session", sid}, {"execution", run}} {
		lifecycleSQL(t, e, "UPDATE "+row.table+" SET project_id=$2 WHERE id=$1", row.id, project)
	}
	lifecycleSQL(t, e, "UPDATE execution SET host_id=$2 WHERE id=$1", run, executor)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,project_id,kind,status,payload)
		VALUES($1,$2,$3,$4,'start','completed','{}')`, cmd, run, executor, project)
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
	oldAt := time.Now().UTC().Add(-3 * time.Minute).Truncate(time.Millisecond)
	mergeAt := oldAt.Add(time.Minute).Format(time.RFC3339Nano)
	readAt := oldAt.Add(2 * time.Minute)
	branch, oldHead, mergedHead := "fleet/"+sid, strings.Repeat("a", 40), strings.Repeat("b", 40)
	receipt := contract.PublishingHostRecord{
		HostId: executor, CommandId: &cmd, ExecutionId: &run, Action: ptr("publish_draft"), RequestId: ptr("c06-restart"),
		ProjectId: ptr(project), SourceExecutionId: &run, Provider: provider, Host: host, Repo: repo, Number: number, Branch: branch, HeadSha: oldHead, State: "OPEN",
		Result: jsonBytes(doc{"number": number, "observedAt": oldAt.Format(time.RFC3339Nano)}),
	}
	q := &Request{app: e.app, host: &authHost{HostID: executor, Holder: testOwnerEmail}}
	if _, err := publishingRecordRoute(q, &receipt); err != nil {
		t.Fatal(err)
	}

	key := (deliveryBlocker{Provider: provider, Host: host, Repo: repo}).repositoryKey()
	const linkedKey = project + "|289"
	refreshed := readAt.Format(time.RFC3339Nano)
	pass := deliveryState{source: contract.DeliverySourceKey, refreshedAt: &refreshed, repos: map[string]*deliveryRepo{
		key: {projects: []string{project}, ci: deliveryEvidence{ReadProject: "another-project", LinkedHeads: map[string]linkedHead{
			linkedKey: {Head: mergedHead, State: "merged", MergedAt: mergeAt, StartedAt: readAt.Add(-time.Second), ReadAt: readAt},
		}}},
	}}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return deliverySave(q, pass) }); err != nil {
		t.Fatal(err)
	}
	deliveryMu.Lock()
	deliveryLast = pass
	deliveryMu.Unlock()

	status := func(project, task string) contract.PublishingStatusReply {
		var out contract.PublishingStatusReply
		e.opInto(t, "publishing_status", doc{"projectId": project, "taskId": task}, e.ownerHeaders(), &out)
		return out
	}
	assertStatus := func(phase string, out contract.PublishingStatusReply) {
		t.Helper()
		if len(out.Items) != 1 || len(out.Records) != 1 {
			t.Fatalf("%s: want one display item and original record, got items=%d records=%d", phase, len(out.Items), len(out.Records))
		}
		it, rec := out.Items[0], out.Records[0]
		if it.Stage != contract.DeliveryStageMerged || deref(it.HeadSha) != mergedHead || deref(it.Merged) != mergeAt ||
			it.Since != mergeAt || deref(it.TaskId) != task || deref(rec.HeadSha) != oldHead {
			t.Fatalf("%s: unexpected item=%+v record=%+v", phase, it, rec)
		}
	}
	assertStatus("warm", status(project, task))
	t.Log("warm: task-scoped publishing_status returned merged head, provider merge time and original open receipt")

	// Acknowledged host receipt and installed provider pass survive in PostgreSQL. A new process has empty caches.
	deliveryMu.Lock()
	deliveryLast = deliveryState{source: contract.DeliverySourceNone}
	deliveryMu.Unlock()
	pubMu.Lock()
	pubRecords = make(map[string]cachedPublishingRecord)
	clear(pubCmdOutcomes)
	pubMu.Unlock()
	deliveryRestore(e.ctx, e.app)
	deliveryMu.Lock()
	repoAfter := deliveryLast.repos[key]
	deliveryMu.Unlock()
	if repoAfter == nil || repoAfter.ci.LinkedHeads[linkedKey].Head != mergedHead {
		t.Fatal("restart fixture failed to restore its provider evidence")
	}
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log
		WHERE project_id=$1 AND target=$2 AND field='publish_draft' AND value->>'commandId'=$3 AND value->>'headSha'=$4`,
		project, "publishing:"+repo, cmd, oldHead).Scan(&count); err != nil || count != 1 {
		t.Fatalf("restart lost persisted receipt: count=%d err=%v", count, err)
	}
	t.Log("cold: same scoped linked provider head and one original publish receipt independently confirmed in storage")
	assertStatus("cold (without host replay)", status(project, task))

	// The same persisted receipt still supplies a fallback if all provider evidence is missing.
	deliveryMu.Lock()
	deliveryLast = deliveryState{source: contract.DeliverySourceNone}
	deliveryMu.Unlock()
	fallback := status(project, task)
	if len(fallback.Items) != 1 || len(fallback.Records) != 1 || deref(fallback.Items[0].HeadSha) != oldHead ||
		fallback.Items[0].Stage != contract.DeliveryStagePrOpen || fallback.Items[0].Merged != nil {
		t.Fatalf("expected receipt-only fallback, got %+v", fallback)
	}

	otherTask, otherSID, otherRun := newID(), newID(), newID()
	lifecycleTask(t, e, otherTask, otherSID, otherRun, "running")
	for _, row := range []struct{ table, id string }{{"task", otherTask}, {"session", otherSID}, {"execution", otherRun}} {
		lifecycleSQL(t, e, "UPDATE "+row.table+" SET project_id=$2 WHERE id=$1", row.id, project)
	}
	assertEmpty := func(label string, out contract.PublishingStatusReply) {
		t.Helper()
		if len(out.Items) > 0 || len(out.Records) > 0 {
			t.Fatalf("%s: unexpectedly found status: %+v", label, out)
		}
	}
	assertEmpty("other task in same project", status(project, otherTask))
	const otherProject = "c06-restart-other"
	e.opInto(t, "project_create", doc{"id": otherProject, "requestId": otherProject, "content": doc{
		"settings": doc{"id": otherProject, "name": otherProject, "contextFiles": []string{"rules.md"},
			"repos": []doc{{"remote": "https://" + host + "/" + repo}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Fixture."}},
	}}, e.ownerHeaders(), &doc{})
	assertEmpty("same task through another project", status(otherProject, task))
	assertEmpty("unscoped project listing", status(project, ""))
	pubMu.Lock()
	recordCount, outcomeCount := len(pubRecords), len(pubCmdOutcomes)
	pubMu.Unlock()
	if recordCount != 0 || outcomeCount != 0 {
		t.Fatalf("publishing_status populated publishing caches: records=%d outcomes=%d", recordCount, outcomeCount)
	}

	// Replay can durably fence the old raw head when a newer provider read already exists.
	// The originally admitted record can still link this verified merge for display.
	deliveryMu.Lock()
	deliveryLast = pass
	deliveryMu.Unlock()
	if _, err := publishingRecordRoute(q, &receipt); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log
		WHERE project_id=$1 AND target=$2 AND field='publish_draft_superseded' AND value->>'commandId'=$3`,
		project, "publishing:"+repo, cmd).Scan(&count); err != nil || count != 1 {
		t.Fatalf("fixture did not fence the explicitly replayed raw head: count=%d err=%v", count, err)
	}
	assertStatus("confirmed linked merge after the old receipt is fenced", status(project, task))
	deliveryMu.Lock()
	deliveryLast = deliveryState{source: contract.DeliverySourceNone}
	deliveryMu.Unlock()
	assertEmpty("fenced receipt without provider evidence", status(project, task))

	// A durable close must take precedence over the earlier receipt even if the
	// previous provider pass is still present.
	closeReceipt := receipt
	closeReceipt.Action, closeReceipt.State = ptr("close_pr"), "CLOSED"
	closeReceipt.Result = jsonBytes(doc{"number": number, "observedAt": readAt.Add(time.Second).Format(time.RFC3339Nano)})
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return audit(q, "publishing:"+repo, "close_pr", nil, &closeReceipt, auditExtra{ProjectID: closeReceipt.ProjectId})
	}); err != nil {
		t.Fatal(err)
	}
	deliveryMu.Lock()
	deliveryLast = pass
	deliveryMu.Unlock()
	assertEmpty("durable close with older provider evidence", status(project, task))
}

func TestPublishingStatusRestartOrdersMergeCancellation(t *testing.T) {
	e := openTestCoordinator(t, false)
	const executor, project = "c06-cancel-host", "cs"
	const provider, host, repo, number = "gitlab", "gitlab.ufobe.com", "gradus/cyprusbz-next", 344
	e.registerHost(t, executor)
	type binding struct{ task, session, run, command, project string }
	newBinding := func(project string) binding {
		b := binding{newID(), newID(), newID(), newID(), project}
		lifecycleTask(t, e, b.task, b.session, b.run, "running")
		lifecycleSQL(t, e, "UPDATE task SET project_id=$2 WHERE id=$1", b.task, b.project)
		lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", b.session, b.project)
		lifecycleSQL(t, e, "UPDATE execution SET project_id=$2, host_id=$3 WHERE id=$1", b.run, b.project, executor)
		lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,project_id,kind,status,payload)
			VALUES($1,$2,$3,$4,'start','completed','{}')`, b.command, b.run, executor, b.project)
		return b
	}
	own, otherTask, otherProject := newBinding(project), newBinding(project), newBinding("fleet")
	branch, h1, h2 := "fleet/"+own.session, strings.Repeat("a", 40), strings.Repeat("b", 40)
	old := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	setC06PublishingFixtures(t, cachedPublishingRecord{})
	deliveryMu.Lock()
	deliveryLast = deliveryState{source: contract.DeliverySourceNone}
	deliveryMu.Unlock()
	reset := func() {
		pubMu.Lock()
		pubRecords = make(map[string]cachedPublishingRecord)
		pubMu.Unlock()
	}
	reset()
	q := &Request{app: e.app, host: &authHost{HostID: executor, Holder: testOwnerEmail}}
	record := func(b binding, action, head string, offset time.Duration, result doc, auto *bool) {
		t.Helper()
		if result == nil {
			result = doc{}
		}
		if offset >= 0 {
			result["observedAt"] = old.Add(offset).Format(time.RFC3339Nano)
		}
		receipt := contract.PublishingHostRecord{
			HostId: executor, CommandId: &b.command, ExecutionId: &b.run, SourceExecutionId: &b.run,
			ProjectId: &b.project, Action: &action, RequestId: ptr(newID()), Provider: provider, Host: host,
			Repo: repo, Number: number, Branch: branch, HeadSha: head, BaseBranch: ptr("main"),
			State: "OPEN", AutoMergeEnabled: auto, Result: jsonBytes(result),
		}
		if _, err := publishingRecordRoute(q, &receipt); err != nil {
			t.Fatal(err)
		}
	}
	check := func(phase string, expectedHead string, stage contract.DeliveryStage, auto bool) {
		t.Helper()
		var out contract.PublishingStatusReply
		e.opInto(t, "publishing_status", doc{"projectId": project, "taskId": own.task}, e.ownerHeaders(), &out)
		if len(out.Items) != 1 || len(out.Records) != 1 {
			t.Fatalf("%s: expected one display row and receipt, got items=%d records=%d", phase, len(out.Items), len(out.Records))
		}
		item, rec := out.Items[0], out.Records[0]
		if item.Stage != stage || deref(item.HeadSha) != expectedHead || deref(item.TaskId) != own.task ||
			rec.AutoMergeEnabled == nil || *rec.AutoMergeEnabled != auto {
			t.Fatalf("%s: stage=%s head=%s auto=%v", phase, item.Stage, deref(item.HeadSha), isTrue(rec.AutoMergeEnabled))
		}
	}

	record(own, "request_merge", h1, time.Second, nil, ptr(true))
	record(otherTask, "cancel_merge_request", h1, 2*time.Second, doc{"cancelled": true}, nil)
	record(otherProject, "cancel_merge_request", h1, 3*time.Second, doc{"cancelled": true}, nil)
	record(own, "cancel_merge_request", h2, 4*time.Second, doc{"cancelled": true}, nil)
	reset()
	check("other project, task or head cannot cancel the queued head", h1, contract.DeliveryStageMqWait, true)

	record(own, "cancel_merge_request", h1, 5*time.Second, doc{"cancelled": true}, nil)
	check("warm legacy cancelled", h1, contract.DeliveryStagePrOpen, false)
	reset()
	check("cold legacy cancelled", h1, contract.DeliveryStagePrOpen, false)

	record(own, "request_merge", h1, 7*time.Second, nil, ptr(true))
	record(own, "cancel_merge_request", h1, 6*time.Second, doc{"alreadyInactive": true}, nil)
	record(own, "cancel_merge_request", h1, -1, doc{"cancelled": true}, nil)
	reset()
	check("new queue request wins over a delayed or untimed cancellation", h1, contract.DeliveryStageMqWait, true)

	record(own, "cancel_merge_request", h1, 8*time.Second, doc{"alreadyInactive": true}, nil)
	reset()
	check("cold legacy alreadyInactive", h1, contract.DeliveryStagePrOpen, false)

	record(own, "request_merge", h2, 9*time.Second, nil, ptr(true))
	record(own, "cancel_merge_request", h1, 10*time.Second, nil, ptr(false))
	reset()
	check("old-head cancellation leaves new head queued", h2, contract.DeliveryStageMqWait, true)

	record(own, "cancel_merge_request", h2, 11*time.Second, nil, ptr(false))
	reset()
	check("cold current-format cancellation", h2, contract.DeliveryStagePrOpen, false)

	record(own, "request_merge", h2, 12*time.Second, nil, ptr(true))
	const action = "cancel_merge_request"
	ownerCommand, ownerRequest := newID(), newID()
	var ownerExecution string
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		// The operator may target the merge request by number with no source execution.
		if err := insertPublishingCommand(q, executor, ownerCommand, contract.PublishingCommandPayload{
			Action: action, RequestId: ownerRequest, ProjectId: project, Provider: provider, Host: host,
			Repo: repo, Number: ptr(int64(number)), BaseBranch: "main",
		}); err != nil {
			return err
		}
		c, err := commandGet(q, ownerCommand)
		ownerExecution = c.ExecutionID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ownerReceipt := contract.PublishingHostRecord{
		HostId: executor, CommandId: &ownerCommand, ExecutionId: &ownerExecution, Action: ptr(action),
		RequestId: &ownerRequest, ProjectId: ptr(project), Provider: provider, Host: host, Repo: repo,
		Number: number, Branch: branch, HeadSha: h2, State: "OPEN", BaseBranch: ptr("main"),
		Result: jsonBytes(doc{"alreadyInactive": true, "observedAt": old.Add(13 * time.Second).Format(time.RFC3339Nano)}),
	}
	if _, err := publishingRecordRoute(q, &ownerReceipt); err != nil {
		t.Fatal(err)
	}
	check("owner cancellation still links through the warm branch", h2, contract.DeliveryStagePrOpen, false)
	reset()
	check("cold owner cancellation without source execution", h2, contract.DeliveryStagePrOpen, false)
}
