package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
)

func TestPublishingColdLinkedObservationEmitsProjectDeliveryEvent(t *testing.T) {
	for _, fault := range []string{"none", "cold-history-read", "marker-write", "marker-write-reverted", "warm-only"} {
		t.Run(fault, func(t *testing.T) {
			testPublishingColdLinkedObservation(t, fault)
		})
	}
}

func testPublishingColdLinkedObservation(t *testing.T, fault string) {
	e := openTestCoordinator(t, false)
	githubMu.Lock()
	savedForgeCache := githubCache
	githubCache = map[string]githubCached{}
	githubMu.Unlock()
	t.Cleanup(func() {
		githubMu.Lock()
		githubCache = savedForgeCache
		githubMu.Unlock()
	})
	const host, repo, number = "gitlab.example", "invented/cold-sse", 917
	projects := []string{"c06-cold-sse-a", "c06-cold-sse-b"}
	remote, branch := "https://"+host+"/"+repo, "fixture/cold-sse-renamed"
	oldHead, nextHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	receiptAt := time.Now().UTC().Add(-time.Hour)
	beforeRead := receiptAt.Add(time.Minute)
	scopedURL := fmt.Sprintf("%s/-/merge_requests/%d", remote, number)
	headers := e.ownerHeaders()
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	t.Setenv("FLEET_GATEWAY_DIR", t.TempDir())

	tasks := map[string]string{}
	var directRun string
	for _, project := range projects {
		e.opInto(t, "connections_create", doc{"name": project, "provider": "gitlab"}, headers, &doc{})
		e.opInto(t, "connections_set_access", doc{"connection": project, "access": doc{"projects": []string{project}}}, headers, &doc{})
		e.opInto(t, "connections_key_add", doc{"connection": project, "value": "synthetic-token-" + project}, headers, &doc{})
		e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
			"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
				"repos": []doc{{"remote": remote + ".git", "forge": "gitlab", "connection": project}}},
			"contextFiles": []doc{{"path": "rules.md", "text": "Synthetic shared repository."}},
		}}, headers, &doc{})

		task, sid, run := newID(), newID(), newID()
		tasks[project] = task
		lifecycleTask(t, e, task, sid, run, "succeeded")
		lifecycleSQL(t, e, `UPDATE task SET project_id=$2, state='waiting', wait_reason='question', result_destination=$3 WHERE id=$1`,
			task, project, scopedURL)
		lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
		lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", run, project)
		if project == projects[1] {
			lifecycleSQL(t, e, "UPDATE execution SET task_id=NULL WHERE id=$1", run)
			lifecycleSQL(t, e, "UPDATE session SET task_id=NULL WHERE id=$1", sid)
		}
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,session_id,execution_id,text,state,addressed_to,data)
			VALUES($1,'operator_decision',$2,$3,$4,$5,'Synthetic technical blocker','open','bot:fixture-pm','{"blocker":"technical"}')`,
			newID(), project, task, sid, run)

		receipt := contract.PublishingHostRecord{
			Action: ptr("publish_draft"), ProjectId: ptr(project), SourceExecutionId: &run,
			Provider: "gitlab", Host: host, Repo: repo, Number: number,
			Branch: branch, HeadSha: oldHead, State: "OPEN", Url: scopedURL,
			Result: jsonBytes(doc{"observedAt": receiptAt.Format(time.RFC3339Nano)}),
		}
		lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,actor,project_id,value)
			VALUES($1,$2,'publish_draft',$3,$4,$5)`, newID(), "publishing:"+repo, testOwnerEmail, project, jsonBytes(receipt))
		if project == projects[0] {
			directRun = run
		} else {
			var attached contract.SessionTaskAttachReply
			e.opInto(t, "session_task_attach", doc{"sessionId": sid, "taskId": task}, headers, &attached)
			if attached.SessionId != sid || attached.TaskId != task {
				t.Fatalf("session attach readback: %+v", attached)
			}
			// Another project's execution cannot bind a receipt for this project.
			receipt.SourceExecutionId = &directRun
			lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,actor,project_id,value)
				VALUES($1,$2,'publish_draft',$3,$4,$5)`, newID(), "publishing:"+repo, testOwnerEmail, project, jsonBytes(receipt))
		}
	}
	warm := map[string]cachedPublishingRecord{}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		keys := []coldLinkedPublishingIdentity{
			{ProjectID: projects[0], ForgeHost: host, Repo: repo, Number: number},
			{ProjectID: projects[1], ForgeHost: host, Repo: repo, Number: number},
		}
		seeds, err := q.db().ColdLinkedPublishingReceiptSeeds(q.ctx(), jsonBytes(keys))
		if err != nil {
			return err
		}
		if len(seeds) != len(projects) {
			return fmt.Errorf("want exactly the direct and session-attached seeds, got %d", len(seeds))
		}
		seen := map[string]bool{}
		for _, row := range seeds {
			entry, ok := decodeRetainedPublishingEntry(row.Value, row.Field, row.At, row.TimeUnknown, row.Superseded)
			if !ok || tasks[entry.ProjectId] != row.TaskID || seen[entry.ProjectId] {
				return fmt.Errorf("unexpected seed project=%s task=%s", entry.ProjectId, row.TaskID)
			}
			seen[entry.ProjectId] = true
			if fault == "warm-only" {
				warm[publishingRecordKey(entry.ProjectId, entry.PublishingRecord)] = entry.cachedPublishingRecord
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var moved atomic.Bool
	moved.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-Fleet-Call-Id", newID())
		w.Header().Set("Content-Type", "application/json")
		switch tool := path.Base(req.URL.Path); tool {
		case "delivery_mr":
			head := oldHead
			if path.Base(path.Dir(req.URL.Path)) == projects[1] && moved.Load() {
				head = nextHead
			}
			_, _ = w.Write(jsonBytes(glMR{IID: number, State: "opened", SHA: head, WebURL: scopedURL, SourceBranch: branch}))
		case "mrs_merged":
			// Retain an observation for an unrelated old merge outside the UI list.
			_, _ = w.Write(jsonBytes([]glMR{{IID: number + 1, State: "merged", SHA: oldHead,
				SourceBranch: "fixture/other-change", MergedAt: ptr(receiptAt.Add(-48 * time.Hour).Format(time.RFC3339))}}))
		case "mrs_open", "pipelines_running", "pipelines_pending", "pipelines_failed", "releases":
			_, _ = w.Write([]byte("[]"))
		default:
			t.Errorf("unexpected fixture gateway operation: %s", tool)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	t.Setenv("FLEET_GATEWAY_URL", server.URL)

	repoKey := "gitlab:" + host + "/" + repo
	previous := deliveryState{source: contract.DeliverySourceKey, refreshedAt: ptr(beforeRead.Format(time.RFC3339)), repos: map[string]*deliveryRepo{
		repoKey: {projects: projects, items: []contract.DeliveryItem{}, ci: deliveryEvidence{
			ReadProject: projects[0], LinkedHeads: map[string]linkedHead{
				fmt.Sprintf("%s|%d", projects[0], number): {State: "opened", Head: oldHead, StartedAt: beforeRead, ReadAt: beforeRead.Add(time.Second)},
				fmt.Sprintf("%s|%d", projects[1], number): {State: "opened", Head: oldHead, StartedAt: beforeRead, ReadAt: beforeRead.Add(time.Second)},
			},
		}},
	}}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return deliverySave(q, previous) }); err != nil {
		t.Fatal(err)
	}

	deliveryMu.Lock()
	savedDelivery, savedKeyless, savedBaseline := deliveryLast, deliveryKeylessAt, deliveryPendingNotification
	deliveryLast, deliveryKeylessAt = deliveryState{source: contract.DeliverySourceNone}, time.Now()
	deliveryPendingNotification = nil
	deliveryMu.Unlock()
	pubMu.Lock()
	savedRecords, savedOutcomes := pubRecords, pubCmdOutcomes
	pubRecords, pubCmdOutcomes = warm, map[string]publishingCmdOutcome{}
	pubMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast, deliveryKeylessAt, deliveryPendingNotification = savedDelivery, savedKeyless, savedBaseline
		deliveryMu.Unlock()
		pubMu.Lock()
		pubRecords, pubCmdOutcomes = savedRecords, savedOutcomes
		pubMu.Unlock()
	})
	deliveryRestore(e.ctx, e.app)

	checkTaskHead := func(project, want string) {
		t.Helper()
		var status contract.PublishingStatusReply
		e.opInto(t, "publishing_status", doc{"projectId": project, "taskId": tasks[project]}, headers, &status)
		if len(status.Items) != 1 || deref(status.Items[0].HeadSha) != want || len(status.Records) != 1 ||
			deref(status.Records[0].HeadSha) != oldHead {
			t.Fatalf("%s: want one item at %s and its unchanged receipt; got items=%+v records=%+v", project, want, status.Items, status.Records)
		}
	}
	eventCounts := func() (int, int) {
		t.Helper()
		var a, b int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			count(*) FILTER (WHERE project_id=$1 AND id='delivery-state:'||$1),
			count(*) FILTER (WHERE project_id=$2 AND id='delivery-state:'||$2)
			FROM change WHERE kind='delivery' AND project_id IN ($1,$2)`, projects[0], projects[1]).Scan(&a, &b); err != nil {
			t.Fatal(err)
		}
		return a, b
	}
	checkTaskHead(projects[0], oldHead)
	checkTaskHead(projects[1], oldHead)
	beforeA, beforeB := eventCounts()
	markerFailure := strings.HasPrefix(fault, "marker-write")
	failedNotification := fault == "cold-history-read" || markerFailure
	wantFinalHead := nextHead
	var problemID string
	if failedNotification {
		// The provider supplies a definitive merge for this independent MR.
		blocker := deliveryBlocker{Provider: "gitlab", Host: host, Repo: repo, Branch: branch,
			Number: number + 1, Head: oldHead, Task: tasks[projects[0]], Operation: "ci_logs", Reason: "diagnostics_unavailable"}
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			p, err := raiseDeliveryBlocker(q, projects[0], "", blocker)
			problemID = p.ID
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	switch fault {
	case "cold-history-read":
		// A malformed retained retirement fails the optional cold history query for B.
		lifecycleSQL(t, e, `INSERT INTO forge_retirement(id,project_id,request_id,provider,forge_host,repo,repo_id,
			provider_repository_id,request_number,source_ref,base_ref,branch_prefix,expected_head_sha,directed_by,state,closed_at,closed_by)
			VALUES('sse-fault',$1,'sse-fault','gitlab',$2,$3,$3,$4,$4,$5,'main','fixture/',$6,$7,'done','invalid-time',$7)`,
			projects[1], host, repo, number, branch, oldHead, testOwnerEmail)
	case "marker-write", "marker-write-reverted":
		lifecycleSQL(t, e, `CREATE FUNCTION fail_cold_sse_marker() RETURNS trigger AS $$
			BEGIN RAISE EXCEPTION 'synthetic delivery marker failure'; END $$ LANGUAGE plpgsql;
			CREATE TRIGGER fail_cold_sse_marker BEFORE INSERT OR UPDATE ON delivery_state
			FOR EACH ROW WHEN (NEW.project_id='c06-cold-sse-b') EXECUTE FUNCTION fail_cold_sse_marker()`)
	}
	if err := deliveryPass(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	if failedNotification {
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			problem, err := q.db().ProblemGet(q.ctx(), problemID)
			if err != nil {
				return err
			}
			if problem.State != "closed" {
				return fmt.Errorf("independent delivery Problem kept state %q after the pass", problem.State)
			}
			snapshot, err := savedDeliverySnapshot(q)
			if err != nil {
				return err
			}
			if snapshot.NotificationBaseline == nil {
				return fmt.Errorf("durable snapshot omitted the unresolved notification comparison")
			}
			if markerFailure && !snapshot.NotificationProjects[projects[1]] {
				return fmt.Errorf("durable snapshot omitted a confirmed notification whose marker failed")
			}
			got := snapshot.Repos[repoKey].CI.LinkedHeads[fmt.Sprintf("%s|%d", projects[1], number)].Head
			if got != nextHead {
				return fmt.Errorf("durable snapshot did not advance during notification failure: got %q, want %q", got, nextHead)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if a, b := eventCounts(); a != beforeA || b != beforeB {
			t.Fatalf("notification failure advanced a marker: A=%d B=%d", a-beforeA, b-beforeB)
		}
		switch fault {
		case "cold-history-read":
			lifecycleSQL(t, e, "DELETE FROM forge_retirement WHERE id='sse-fault'")
		case "marker-write", "marker-write-reverted":
			lifecycleSQL(t, e, "DROP TRIGGER fail_cold_sse_marker ON delivery_state")
		}
		checkTaskHead(projects[1], nextHead)
		if fault == "marker-write-reverted" {
			moved.Store(false)
			wantFinalHead = oldHead
		}
		// Restart after the main snapshot has advanced but before the event is delivered.
		githubMu.Lock()
		clear(githubCache)
		githubMu.Unlock()
		deliveryMu.Lock()
		deliveryLast = deliveryState{source: contract.DeliverySourceNone}
		deliveryPendingNotification = nil
		deliveryMu.Unlock()
		deliveryRestore(e.ctx, e.app)
		if err := deliveryPass(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			snapshot, err := savedDeliverySnapshot(q)
			if err == nil && (snapshot.NotificationBaseline != nil || len(snapshot.NotificationProjects) != 0) {
				return fmt.Errorf("durable notification baseline was not cleared after marker delivery")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	deliveryMu.Lock()
	provider := deliveryLast.repos[repoKey]
	deliveryMu.Unlock()
	if provider == nil || provider.problem != "" || len(provider.items) != 0 {
		t.Fatalf("fixture must only change the linked status: %+v", provider)
	}
	checkTaskHead(projects[0], oldHead)
	checkTaskHead(projects[1], wantFinalHead)

	afterA, afterB := eventCounts()
	if afterA != beforeA || afterB != beforeB+1 {
		t.Errorf("linked-only cold change must emit exactly one delivery-state event for project B; deltas A=%d B=%d", afterA-beforeA, afterB-beforeB)
	}
	// Make a second accidental write observable even if both passes otherwise
	// write the same second-resolution refreshedAt value.
	lifecycleSQL(t, e, `UPDATE delivery_state SET refreshed_at='2000-01-01T00:00:00Z'
		WHERE project_id IN ($1,$2) AND id IN ('delivery-state:'||$1,'delivery-state:'||$2)`, projects[0], projects[1])
	afterA, afterB = eventCounts()
	if err := deliveryPass(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	repeatA, repeatB := eventCounts()
	if repeatA != afterA || repeatB != afterB {
		t.Errorf("equivalent linked observations emitted extra events: A=%d B=%d", repeatA-afterA, repeatB-afterB)
	}
	pubMu.Lock()
	warmRecords := len(pubRecords)
	pubMu.Unlock()
	if fault == "warm-only" {
		if warmRecords != len(projects) {
			t.Fatal("fixture must keep both cached records throughout the warm provider passes")
		}
	} else if warmRecords != 0 {
		t.Fatal("fixture must remain cold throughout the provider passes")
	}
}

func TestColdLinkedPublishingCutoffAndProject(t *testing.T) {
	const project, other, host, repo, number = "scope-a", "scope-b", "gitlab.example", "group/project", 917
	oldStart := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	newStart := oldStart.Add(time.Minute)
	oldHead, nextHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	mergedAt := oldStart.Add(-time.Second).Format(time.RFC3339)
	pair := func(head string, since time.Time) deliveryState {
		return deliveryState{repos: map[string]*deliveryRepo{"gitlab:" + host + "/" + repo: {
			projects: []string{project, other},
			ci: deliveryEvidence{ReadProject: other, LinkedHeads: map[string]linkedHead{
				"scope-a|917": {Head: head, State: "merged", MergedAt: mergedAt, StartedAt: since, ReadAt: since.Add(time.Second)},
			}},
		}}}
	}

	before := pair(oldHead, oldStart)
	if keys := coldLinkedPublishingIdentities(before, pair(oldHead, oldStart), nil, nil); len(keys) != 0 {
		t.Fatalf("an identical read must require no audit lookup: %+v", keys)
	}
	later := pair(oldHead, newStart)
	keys := coldLinkedPublishingIdentities(before, later, nil, nil)
	if len(keys) != 1 || keys[0].ProjectID != project || keys[0].Number != number || !keys[0].AfterAt.Equal(oldStart) {
		t.Fatalf("equivalent evidence can cross a receipt time only from the old start: %+v", keys)
	}
	rec := contract.PublishingRecord{ProjectId: project, Provider: contract.PublishingProviderGitlab, Host: host, Repo: repo, Number: number, HeadSha: &oldHead}
	if publishingStatusObservationChanged(before, later, cachedPublishingRecord{PublishingRecord: rec, observedAt: oldStart.Add(-time.Second)}) {
		t.Fatal("equivalent observations both later than the receipt must not emit")
	}
	if !publishingStatusObservationChanged(before, later, cachedPublishingRecord{PublishingRecord: rec, observedAt: oldStart}) {
		t.Fatal("a later eligible observation must invalidate the receipt whose prior evidence overlapped")
	}
	moved := pair(nextHead, newStart)
	keys = coldLinkedPublishingIdentities(before, moved, nil, nil)
	if len(keys) != 1 || keys[0].ProjectID != project || !keys[0].AfterAt.IsZero() {
		t.Fatalf("an exact head change should include older receipts in the linked project: %+v", keys)
	}
	if keys := coldLinkedPublishingIdentities(before, moved, map[string]bool{project: true}, nil); len(keys) != 0 {
		t.Fatalf("an already marked project must require no cold audit lookup: %+v", keys)
	}
	if keys := coldLinkedPublishingIdentities(before, moved, nil, map[string]bool{publishingRecordKey(project, rec): true}); len(keys) != 0 {
		t.Fatalf("a request already evaluated using its warm receipt must require no cold audit lookup: %+v", keys)
	}
}

func TestColdLinkedPublishingEventHonorsDurableHistory(t *testing.T) {
	for _, tc := range []struct {
		name, action, beforeState, providerHead, beforeHead, afterHead string
		number, events                                                 int
	}{
		{name: "cancel-between-same-valued-reads", action: "cancel_merge_request", beforeState: "opened",
			providerHead: strings.Repeat("b", 40), beforeHead: strings.Repeat("a", 40), afterHead: strings.Repeat("b", 40), number: 918, events: 1},
		{name: "reopened-after-durable-close", action: "close_pr", beforeState: "closed",
			providerHead: strings.Repeat("a", 40), number: 919},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			const project, host, repo, branch = "cs", "gitlab.ufobe.com", "gradus/cyprusbz-next", "fixture/history"
			task, session, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, session, run, "succeeded")
			for _, row := range []struct{ table, id string }{{"task", task}, {"session", session}, {"execution", run}} {
				lifecycleSQL(t, e, "UPDATE "+row.table+" SET project_id=$2 WHERE id=$1", row.id, project)
			}
			p0 := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
			t1, t2, t3 := p0.Add(2*time.Minute), p0.Add(3*time.Minute), p0.Add(4*time.Minute)
			url := fmt.Sprintf("https://%s/%s/-/merge_requests/%d", host, repo, tc.number)
			record := func(action, state string, auto bool, at time.Time) {
				t.Helper()
				body := contract.PublishingHostRecord{
					Action: &action, ProjectId: ptr(project), SourceExecutionId: &run,
					Provider: "gitlab", Host: host, Repo: repo, Number: int64(tc.number), Url: url,
					Branch: branch, BaseBranch: ptr("main"), HeadSha: strings.Repeat("a", 40), State: state, AutoMergeEnabled: &auto,
					Result: jsonBytes(doc{"observedAt": at.Format(time.RFC3339Nano)}),
				}
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,at,target,field,actor,project_id,value)
				    VALUES($1,$2,$3,$4,$5,$6,$7)`, newID(), at.Add(time.Second), "publishing:"+repo, action, testOwnerEmail, project, jsonBytes(body))
			}
			record("request_merge", "OPEN", true, p0)
			fenceState := "OPEN"
			if tc.action == "close_pr" {
				fenceState = "CLOSED"
			}
			record(tc.action, fenceState, false, t2)

			repoKey := "gitlab:" + host + "/" + repo
			linkedKey := fmt.Sprintf("%s|%d", project, tc.number)
			snapshot := func(state string, startedAt time.Time) deliveryState {
				return deliveryState{source: contract.DeliverySourceKey, refreshedAt: ptr(startedAt.Format(time.RFC3339)), repos: map[string]*deliveryRepo{
					repoKey: {projects: []string{project}, items: []contract.DeliveryItem{}, ci: deliveryEvidence{
						LinkedHeads: map[string]linkedHead{linkedKey: {
							Head: tc.providerHead, State: state, StartedAt: startedAt, ReadAt: startedAt.Add(time.Second),
						}},
					}},
				}}
			}
			pubMu.Lock()
			savedRecords := pubRecords
			pubRecords = map[string]cachedPublishingRecord{}
			pubMu.Unlock()
			deliveryMu.Lock()
			savedDelivery := deliveryLast
			deliveryLast = snapshot(tc.beforeState, t1)
			deliveryMu.Unlock()
			t.Cleanup(func() {
				deliveryMu.Lock()
				deliveryLast = savedDelivery
				deliveryMu.Unlock()
				pubMu.Lock()
				pubRecords = savedRecords
				pubMu.Unlock()
			})
			assertRead := func(want string) {
				t.Helper()
				var status contract.PublishingStatusReply
				e.opInto(t, "publishing_status", doc{"projectId": project, "taskId": task}, e.ownerHeaders(), &status)
				if want == "" && (len(status.Items) != 0 || len(status.Records) != 0) ||
					want != "" && (len(status.Items) != 1 || deref(status.Items[0].HeadSha) != want) {
					t.Fatalf("want task status head %q; got items=%+v records=%+v", want, status.Items, status.Records)
				}
			}
			count := func() int {
				t.Helper()
				var n int
				if err := e.ownerStore.pool.QueryRow(e.ctx,
					`SELECT count(*) FROM change WHERE kind='delivery' AND project_id=$1 AND id='delivery-state:'||$1`, project).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			assertRead(tc.beforeHead)
			before := count()
			after := snapshot("opened", t3)
			if err := publishDeliveryProjection(e.ctx, e.app, &after); err != nil {
				t.Fatal(err)
			}
			assertRead(tc.afterHead)
			if delta := count() - before; delta != tc.events {
				t.Errorf("want %d project delivery events, got %d", tc.events, delta)
			}
			before = count()
			repeated := snapshot("opened", t3.Add(time.Minute))
			if err := publishDeliveryProjection(e.ctx, e.app, &repeated); err != nil {
				t.Fatal(err)
			}
			if delta := count() - before; delta != 0 {
				t.Errorf("repeated evidence emitted %d project delivery events", delta)
			}
		})
	}
}
