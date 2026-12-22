package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"github.com/jackc/pgx/v5"
)

func TestYoutrackTaskCreateAndAcceptancePostgres(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	const project = "yt-linked"
	first := ytTestIssue(ytTestFirst, ytTestProject, "", nowMs())
	second := ytTestIssue(ytTestMissed, ytTestProject, "", nowMs())
	second.Resolved = ptr(nowMs())
	provider := &ytTestProvider{issues: map[string]youtrackIssue{first.ID: first, second.ID: second}, confirmPosts: true, deferResolve: true}
	oldOpen := youtrackOpen
	youtrackOpen = provider.open
	t.Cleanup(func() { youtrackOpen = oldOpen })
	var created json.RawMessage
	e.opInto(t, "project_create", doc{"requestId": "create-" + project, "id": project,
		"content": doc{"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"}},
			"contextFiles": []doc{{"path": "rules.md", "text": "Fixture."}}}}, e.ownerHeaders(), &created)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return apiConnectionPut(q, apiConnection{ID: "connection:youtrack", Name: "youtrack", Provider: "youtrack", Intake: "all",
			Tools: toolNames("youtrack"), Access: connAccess{Projects: []string{project}}})
	}); err != nil {
		t.Fatal(err)
	}
	bindingID := newID()
	var bound contract.YoutrackProjectConnectReply
	e.opInto(t, "youtrack_project_connect", contract.YoutrackProjectConnectRequest{BindingId: bindingID, ProjectId: project,
		YoutrackProjectId: ytTestProject, IssueIds: []string{first.ID, second.ID}, ReviewerUserId: strPtr(ytTestReviewer),
		ReviewerPerson: testOwnerEmail, WebhookTokenSha256: sha256hex([]byte(ytTestSecret)), ZeroPii: true}, e.ownerHeaders(), &bound)
	binding, err := e.app.youtrackBinding(e.ctx, bindingID)
	if err != nil {
		t.Fatal(err)
	}
	const member = "member@trial.test"
	if _, err := e.ownerStore.pool.Exec(e.ctx,
		"INSERT INTO person_grant (email, object_kind, object_id) VALUES ($1, 'project', $2)", member, project); err != nil {
		t.Fatal(err)
	}
	memberHeaders := e.ownerHeaders()
	memberHeaders["X-Fleet-Person"] = member

	create := func(title string, ref *string) string {
		t.Helper()
		var result contract.TaskDetail
		e.opInto(t, "task_create", contract.TaskCreateRequest{Title: title, ProjectId: strPtr(project), YoutrackIssue: ref}, memberHeaders, &result)
		return result.Id
	}
	titleOnly := create("A title that mentions "+first.Key, nil)
	task := create("A structured link", &first.Key)
	alreadyResolved := create("An immutable link", &second.ID)
	reuse := contract.TaskCreateRequest{
		Title: "Reuse the correlated task", ProjectId: strPtr(project), YoutrackIssue: &first.ID, RequestId: ptr("reuse-issue"),
	}
	var linked contract.TaskCreateReply
	e.opInto(t, "task_create", reuse, memberHeaders, &linked)
	if linked.Id != task || linked.Created == nil || *linked.Created {
		t.Fatalf("linked task reply %+v", linked)
	}
	provider.outage = true
	e.opInto(t, "task_create", reuse, memberHeaders, &linked)
	provider.outage = false
	if linked.Id != task || linked.Created == nil || *linked.Created {
		t.Fatalf("linked replay during outage %+v", linked)
	}

	t.Run("unknown repository selection refused before YouTrack", func(t *testing.T) {
		prior := doc{"projectId": project, "title": "Pinned task replay", "youtrackIssue": first.ID,
			"requestId": "activated-pinned-task-replay", "repositoryId": "beta"}
		canonical, err := canonicalText(jsonBytes(prior))
		if err != nil {
			t.Fatal(err)
		}
		// Model a receipt already committed by a coordinator that supported the field.
		lifecycleSQL(t, e, `INSERT INTO task_create_request(requested_by,request_id,request_sha,task_id) VALUES ($1,$2,$3,$4)`,
			member, []byte("activated-pinned-task-replay"), sha256Text(canonical), task)

		previousOpen := youtrackOpen
		providerOpens := 0
		youtrackOpen = func(context.Context, *App, string) (youtrackCall, func(), error) {
			providerOpens++
			return nil, nil, errors.New("fixture: provider must not be opened")
		}
		t.Cleanup(func() { youtrackOpen = previousOpen })
		for _, request := range []doc{
			{"projectId": project, "title": "Pinned direct create", "requestId": "rollback-direct-beta",
				"repositoryId": "beta", "completionRequirements": doc{"visualImpact": "nonvisual"}},
			{"projectId": project, "title": "Pinned linked create", "requestId": "rollback-linked-beta",
				"repositoryId": "beta", "youtrackIssue": "FLT-999"},
		} {
			code, body := e.callJSON(t, "POST", "/api/ops/task_create", request, memberHeaders)
			message, _ := body["message"].(string)
			// The project has no repositories: the id is refused with the reason before any task or provider call.
			if code != 400 || !strings.Contains(message, "Unknown repository \"beta\"") {
				t.Errorf("unknown selected-repository request returned %d %v", code, body)
			}
		}
		for range 2 {
			var replay contract.TaskCreateReply
			e.opInto(t, "task_create", prior, memberHeaders, &replay)
			if replay.Id != task || replay.Created == nil || *replay.Created {
				t.Errorf("pinned replay did not return the original record: %+v", replay)
			}
		}
		if providerOpens != 0 {
			t.Errorf("opened the provider %d times during refusal or replay", providerOpens)
		}
		var count int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM task WHERE project_id=$1 AND title IN ($2,$3)`,
			project, "Pinned direct create", "Pinned linked create").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Errorf("persisted %d tasks with refused repository selections", count)
		}
	})

	read := func(fn func(*Request) error) {
		t.Helper()
		if err := e.app.store.Read(e.ctx, nil, fn); err != nil {
			t.Fatal(err)
		}
	}
	read(func(q *Request) error {
		var count int
		if err := q.tx.QueryRow(e.ctx, "SELECT count(*) FROM task WHERE project_id=$1", project).Scan(&count); err != nil {
			return err
		}
		if count != 3 {
			t.Fatalf("got %d tasks after duplicate create", count)
		}
		link, err := q.db().YoutrackTaskByID(e.ctx, &task)
		if err != nil {
			return err
		}
		if link.IssueID != first.ID || link.BindingID != bindingID {
			t.Fatalf("unexpected immutable link: %+v", link)
		}
		if _, err = q.db().YoutrackTaskByID(e.ctx, &titleOnly); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("reference in title unexpectedly linked: %v", err)
		}
		work, err := q.db().YoutrackCommentGet(e.ctx, youtrackCommentID(binding, first.ID, "link"))
		if err == nil && work.Kind != "link" {
			t.Fatalf("unexpected link work: %+v", work)
		}
		return err
	})

	rollback := errors.New("intentional rollback")
	accept := func(task string, after error) error {
		return e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			if err := acceptTaskResult(q, task, testOwnerEmail, nil, acceptanceBasis{}); err != nil {
				return err
			}
			return after
		})
	}
	acceptedID := youtrackCommentID(binding, first.ID, "accepted")
	if err := accept(task, rollback); !errors.Is(err, rollback) {
		t.Fatalf("acceptance did not reach rollback: %v", err)
	}
	read(func(q *Request) error {
		if _, err := q.db().YoutrackCommentGet(e.ctx, acceptedID); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("outbox survived rollback: %v", err)
		}
		row, err := q.db().TaskGet(e.ctx, task)
		if err == nil && (row.State != db.TaskStateQueued || row.AcceptedAt != nil) {
			t.Fatalf("acceptance survived rollback: %s", row.State)
		}
		return err
	})
	for _, id := range []string{task, alreadyResolved, titleOnly} {
		if err := accept(id, nil); err != nil {
			t.Fatal(err)
		}
	}
	matchingCode := deref(linked.Code)
	reuse.RequestId = ptr("new-id-for-closed-issue")
	status, body := e.callJSON(t, "POST", "/api/ops/task_create", reuse, memberHeaders)
	if status != 409 || matchingCode == "" || !strings.Contains(body["message"].(string), matchingCode) {
		t.Fatalf("closed link should name %s, got %d %v", matchingCode, status, body)
	}
	clock := time.Now().Add(time.Second)
	kit := newWorkKit(e.app, func() time.Time { return clock }, 17)
	run := func(id string) error {
		work := db.YoutrackCommentWork{}
		read(func(q *Request) (err error) {
			work, err = q.db().YoutrackCommentGet(e.ctx, id)
			return err
		})
		return kit.runOne(e.ctx, youtrackComments, &kitClaim{Key: id, Attempts: int(work.Attempts), Guard: []any{work.Attempts}})
	}
	if err := run(acceptedID); err != nil {
		t.Fatal(err)
	}
	provider.hideComment = true // A known receipt must survive even if activity lookup cannot find the marker.
	if err := run(acceptedID); !errors.Is(err, errYoutrackResolutionUnknown) {
		t.Fatalf("unresolved readback after successful command: %v", err)
	}
	read(func(q *Request) error {
		work, err := q.db().YoutrackCommentGet(e.ctx, acceptedID)
		if err == nil && (work.ConfirmedAt != nil || work.CommentID == nil || work.ProviderCreatedMs == nil) {
			t.Fatalf("expected a stored comment receipt and unconfirmed resolution: %+v", work)
		}
		return err
	})
	provider.deferResolve = false
	if err := run(acceptedID); err != nil {
		t.Fatal(err)
	}
	provider.confirmPosts = false
	provider.hideComment = false
	secondAccepted := youtrackCommentID(binding, second.ID, "accepted")
	if err := run(secondAccepted); !errors.Is(err, errYoutrackCommentUnknown) {
		t.Fatalf("expected lost comment response, got %v", err)
	}
	if err := run(secondAccepted); err != nil {
		t.Fatal(err)
	}
	if err := run(secondAccepted); err != nil {
		t.Fatal(err)
	}
	if provider.resolveCalls != 2 || len(provider.commentTexts) != 2 || provider.issues[first.ID].Resolved == nil {
		t.Fatalf("expected two commands on the open issue and one comment per issue: %d commands, %d comments",
			provider.resolveCalls, len(provider.commentTexts))
	}
	read(func(q *Request) error {
		for i, id := range []string{acceptedID, secondAccepted} {
			work, err := q.db().YoutrackCommentGet(e.ctx, id)
			if err != nil {
				return err
			}
			link, err := q.db().YoutrackTaskGet(e.ctx, db.YoutrackTaskGetParams{Instance: binding.Instance, IssueID: work.IssueID})
			if err != nil || link.IssueResolved == nil || !*link.IssueResolved {
				t.Fatalf("resolution evidence was not retained for %s: %+v (%v)", work.IssueID, link.IssueResolved, err)
			}
			if work.ConfirmedAt == nil || work.CommentID == nil ||
				!strings.HasSuffix(provider.commentTexts[i], youtrackCommentMarker(work)) ||
				!strings.Contains(provider.commentTexts[i], "https://fleet.ufobe.com/tasks/") {
				t.Fatalf("accepted work was not confirmed: %+v", work)
			}
		}
		return nil
	})

	// Reconciliation already reads allowlisted issue metadata. A reopen with no
	// assignment or comment event must supersede the older acceptance receipt.
	first.Updated = max(nowMs(), provider.issues[first.ID].Updated+1)
	provider.issues[first.ID] = first
	if err := e.app.youtrackReconcileBinding(e.ctx, binding, first.Updated+1); err != nil {
		t.Fatal(err)
	}
	read(func(q *Request) error {
		link, err := q.db().YoutrackTaskByID(e.ctx, &task)
		if err == nil && (link.IssueResolved == nil || *link.IssueResolved) {
			t.Fatalf("newer unresolved observation did not supersede acceptance: %+v", link)
		}
		return err
	})

	whole := true
	revision := int64(binding.Revision)
	e.opInto(t, "youtrack_project_connect", contract.YoutrackProjectConnectRequest{BindingId: bindingID, ProjectId: project,
		YoutrackProjectId: ytTestProject, WholeProject: &whole, BaseRevision: &revision, ReviewerUserId: strPtr(ytTestReviewer),
		ReviewerPerson: testOwnerEmail, WebhookTokenSha256: sha256hex([]byte(ytTestSecret)), ZeroPii: true}, e.ownerHeaders(), &bound)
	binding, err = e.app.youtrackBinding(e.ctx, bindingID)
	if err != nil {
		t.Fatal(err)
	}
	cancelled := ytTestIssue(ytTestRemoteOther, ytTestProject, "", binding.CursorMs)
	provider.issues[cancelled.ID] = cancelled
	cancelledTask := create("A cancelled link", &cancelled.ID)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return cancelTask(q, cancelledTask)
	}); err != nil {
		t.Fatal(err)
	}
	type resolution struct {
		done bool
		at   int64
	}
	checkResolution := func(completed, cancelled resolution, staleCount int64) {
		t.Helper()
		read(func(q *Request) error {
			for _, want := range []struct {
				id    string
				state db.TaskState
				resolution
			}{{task, db.TaskStateCompleted, completed}, {cancelledTask, db.TaskStateCancelled, cancelled}} {
				link, err := q.db().YoutrackTaskByID(e.ctx, &want.id)
				if err != nil {
					return err
				}
				if link.IssueResolved == nil || *link.IssueResolved != want.done || link.IssueUpdatedMs != want.at {
					t.Fatalf("%s: got resolution %s at %d, want %t at %d", want.state, jsonBytes(link.IssueResolved), link.IssueUpdatedMs, want.done, want.at)
				}
				row, err := q.db().TaskGet(e.ctx, want.id)
				if err != nil {
					return err
				}
				if row.State != want.state {
					t.Fatalf("resolution observation changed task state to %s, want %s", row.State, want.state)
				}
			}
			count, err := q.db().RulesStaleYoutrack(e.ctx, db.RulesStaleYoutrackParams{
				ProjectID: strPtr(project), ObservedAt: tstz(clock.Add(25 * time.Hour)),
			})
			if err == nil && count != staleCount {
				t.Fatalf("stale resolution indicator counted %d links, want %d", count, staleCount)
			}
			return err
		})
	}
	setState := func(at int64, resolved bool) {
		provider.events = make(map[string][]youtrackActivity)
		for _, id := range []string{first.ID, cancelled.ID} {
			issue := provider.issues[id]
			issue.Updated, issue.Resolved = at, nil
			if resolved {
				issue.Resolved = &at
			}
			provider.issues[id] = issue
			event := youtrackActivity{ID: "state." + id, Type: "CustomFieldActivityItem", At: at, Author: youtrackRef{ID: ytTestOther}}
			event.Target.ID, event.Field.Name = id, "State"
			provider.events[id] = []youtrackActivity{event}
		}
	}
	reconcile := func(through int64) error {
		return youtrackReconcile(e.ctx, e.app, time.UnixMilli(through))
	}
	doneAt := max(binding.CursorMs, first.Updated) + 10
	setState(doneAt, true)
	// The previous implementation could advance past Done without observing it.
	oldCursor := doneAt + youtrackOverlap.Milliseconds() + 1
	if err := e.app.store.Write(e.ctx, nil, []string{"bot:" + binding.BotID}, func(q *Request) error {
		n, err := q.db().YoutrackBindingAdvance(e.ctx, db.YoutrackBindingAdvanceParams{
			ID: binding.ID, Revision: binding.Revision, PreviousMs: binding.CursorMs, CursorMs: oldCursor,
		})
		if err == nil && n != 1 {
			t.Fatal("fixture failed to advance the activity cursor")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := reconcile(oldCursor + 1); err != nil {
		t.Fatal(err)
	}
	done := resolution{true, doneAt}
	checkResolution(done, done, 0)

	reopenAt := oldCursor + 10
	setState(reopenAt, false)
	// A snapshot beyond the scan boundary is retried even when its event is gone.
	beforeReopen := reopenAt - 1
	if err := reconcile(beforeReopen); err != nil {
		t.Fatal(err)
	}
	checkResolution(done, done, 0)
	clear(provider.events)

	// A pause after the provider read fences both observations and cursor progress.
	setTrigger := func(enabled bool) {
		t.Helper()
		if err := e.ownerStore.Write(e.ctx, nil, []string{"bot:" + binding.BotID}, func(q *Request) error {
			_, err := q.tx.Exec(q.ctx(), "UPDATE trigger SET enabled=$2 WHERE id=$1", bindingID, enabled)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkCursor := func(want int64) {
		t.Helper()
		saved, err := e.app.youtrackBinding(e.ctx, bindingID)
		if err != nil || saved.CursorMs != want {
			t.Fatalf("cursor at %d, want %d: %v", saved.CursorMs, want, err)
		}
	}
	normalRead := provider.open
	youtrackOpen = func(ctx context.Context, a *App, project string) (youtrackCall, func(), error) {
		call, release, err := normalRead(ctx, a, project)
		return func(ctx context.Context, tool string, args any) contract.CallLine {
			line := call(ctx, tool, args)
			if tool == "handoff_issue" && args.(map[string]string)["issue"] == cancelled.ID {
				setTrigger(false)
			}
			return line
		}, release, err
	}
	if err := reconcile(reopenAt); err == nil {
		t.Fatal("paused trigger allowed an in-flight scan to commit")
	}
	checkResolution(done, done, 0)
	checkCursor(beforeReopen)
	setTrigger(true)

	// Fail a qualifying activity read and a quiet read while another link has fresh metadata.
	provider.events[second.ID] = []youtrackActivity{
		ytTestAssignment(second.ID, "assign.failed", ytTestReviewer, ytTestBot, reopenAt),
	}
	youtrackOpen = func(ctx context.Context, a *App, project string) (youtrackCall, func(), error) {
		call, release, err := normalRead(ctx, a, project)
		return func(ctx context.Context, tool string, args any) contract.CallLine {
			if tool == "handoff_issue" {
				id := args.(map[string]string)["issue"]
				if id == cancelled.ID || id == second.ID {
					return contract.CallLine{Outcome: contract.CallOutcomeError, Status: 503}
				}
			}
			return call(ctx, tool, args)
		}, release, err
	}
	reopened := resolution{false, reopenAt}
	if err := reconcile(reopenAt); err == nil {
		t.Fatal("failed activity verification was not reported")
	}
	checkResolution(reopened, done, 1)
	checkCursor(beforeReopen)

	// Once activity can complete, a quiet failure no longer holds its cursor.
	clear(provider.events)
	if err := reconcile(reopenAt); err == nil {
		t.Fatal("failed metadata read was not reported")
	}
	checkResolution(reopened, done, 1)
	checkCursor(reopenAt)

	// An absent issue likewise cannot change its stored resolution.
	cancelledReopened := provider.issues[cancelled.ID]
	delete(provider.issues, cancelled.ID)
	youtrackOpen = normalRead
	if err := reconcile(reopenAt + 1); err != nil {
		t.Fatal(err)
	}
	checkResolution(reopened, done, 1)

	provider.issues[cancelled.ID] = cancelledReopened
	if err := reconcile(reopenAt + 2); err != nil {
		t.Fatal(err)
	}
	checkResolution(reopened, reopened, 2)
	read(func(q *Request) error {
		if _, err := q.db().YoutrackCommentGet(e.ctx, youtrackCommentID(binding, cancelled.ID, "accepted")); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("cancelled task has acceptance work: %v", err)
		}
		trigger, err := q.db().TriggerGet(e.ctx, bindingID)
		if err == nil && trigger.Fires != 0 {
			t.Fatalf("resolution-only activity woke the bot %d times", trigger.Fires)
		}
		return err
	})
	if provider.resolveCalls != 2 || len(provider.commentTexts) != 2 {
		t.Fatal("reconciliation or cancellation wrote to the provider")
	}
}
