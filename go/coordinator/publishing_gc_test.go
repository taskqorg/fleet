package main

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
)

// The post-snapshot selection must prove scope and desired state before putting work into the retirement queue.
func TestPublishingGCSelection(t *testing.T) {
	env := openTestCoordinator(t, false)
	const project = "fleet"
	ref := contract.RepoRef{Provider: "github", Host: projectpublisher.Host, Slug: projectpublisher.Repo}
	var p projectWriteResult
	env.opInto(t, "project_create", doc{"requestId": "publishing-gc", "id": project, "content": doc{
		"settings": doc{"id": project, "name": "Fleet", "contextFiles": []string{"rules.md"},
			"execution": doc{"forge": true}, "repos": []doc{{"id": "main", "remote": "https://github.com/" + ref.Slug}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented publishing GC fixture."}},
	}}, env.ownerHeaders(), &p)
	var cancelled, completed, current contract.TaskDetail
	for _, task := range []*contract.TaskDetail{&cancelled, &completed, &current} {
		env.opInto(t, "task_create", doc{"title": "Invented publishing GC task", "projectId": project, "completionRequirements": doc{"visualImpact": "nonvisual"}}, env.ownerHeaders(), task)
	}

	now := time.Now().UTC()
	old := now.Add(-4 * 24 * time.Hour)
	scan := &deliveryRepo{projects: []string{project}}
	state := deliveryState{repos: map[string]*deliveryRepo{ref.Slug: scan}}
	seed := func(q *Request, task, prefix string, number int64) (publishingGCObservation, error) {
		session := newID()
		if err := sessionPut(q, &agentSession{ID: session, ProjectID: project, TaskID: task, Access: "write", Branch: ptr(true),
			HostID: projectpublisher.Executor, DirectedBy: testOwnerEmail}); err != nil {
			return publishingGCObservation{}, err
		}
		source := newID()
		if err := executionWrite(q, &agentExecution{ID: source, SessionID: session, ProjectID: project, TaskID: task,
			HostID: ptr(projectpublisher.Executor), State: "succeeded", CreatedAt: old.UnixMilli()}); err != nil {
			return publishingGCObservation{}, err
		}
		o := publishingGCObservation{
			ref: ref, url: publishingGCURL(ref, number), number: number, branch: prefix + "/" + session, base: "main",
			head: strings.Repeat("a", 40), open: true, sameRepo: true, draft: true, created: old, updated: old,
		}
		if task == "" {
			err := audit(q, "publishing:"+ref.Slug, "publish_draft", nil, doc{
				"state": "OPEN", "provider": ref.Provider, "host": ref.Host, "number": number,
				"sourceExecutionId": source, "branch": o.branch, "headSha": o.head,
			}, auditExtra{ProjectID: ptr(project)})
			if number == 12 {
				o.head = strings.Repeat("b", 40) // a commit added outside Fleet after its publication
			}
			return o, err
		}
		return o, nil
	}
	err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		for _, change := range []struct {
			id    string
			state db.TaskState
		}{{cancelled.Id, db.TaskStateCancelled}, {completed.Id, db.TaskStateCompleted}} {
			row, err := q.db().TaskGet(q.ctx(), change.id)
			if err != nil {
				return err
			}
			if _, err := q.db().TaskSetState(q.ctx(), db.TaskSetStateParams{ID: change.id, FromState: row.State, State: change.state}); err != nil {
				return err
			}
		}
		_, err := q.db().TaskDeliveryProofPut(q.ctx(), db.TaskDeliveryProofPutParams{
			TaskID: completed.Id, ProjectID: ptr(project), VerificationKey: "invented-proof",
			Proof: jsonBytes(deliveryMergedPR{Number: 99, URL: publishingGCURL(ref, 99),
				MergedAt: old.Format(time.RFC3339), Stage: "merged"}),
		})
		if err != nil {
			return err
		}
		for _, entry := range []struct {
			task, prefix string
			number       int64
		}{
			{cancelled.Id, "fleet", 1}, {completed.Id, "fleet", 2}, {"", "fleet", 3},
			{cancelled.Id, "automation", 4}, {cancelled.Id, "claude", 5}, {cancelled.Id, "rewrite", 6},
			{current.Id, "fleet", 7}, {cancelled.Id, "fleet-other", 8}, {completed.Id, "fleet", 99},
			{"", "fleet", 12},
		} {
			o, err := seed(q, entry.task, entry.prefix, entry.number)
			if err != nil {
				return err
			}
			scan.gcOpen = append(scan.gcOpen, o)
		}
		cancelledPR := scan.gcOpen[0]
		merged, fork := cancelledPR, cancelledPR
		merged.number, merged.open = 10, false
		fork.number, fork.sameRepo = 11, false
		scan.gcOpen = append(scan.gcOpen, merged, fork)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var candidates []publishingGCCandidate
	err = env.app.store.Read(env.ctx, nil, func(q *Request) error {
		var err error
		candidates, err = publishingGCCandidates(q, state, now)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range candidates {
		got = append(got, c.reason)
	}
	if want := []string{gcCancelled, gcSuperseded, gcStaleDraft, gcStaleDraft}; !slices.Equal(got, want) {
		t.Fatalf("GC candidates %v, want %v", got, want)
	}

	read := func(_ context.Context, _ *App, _ string, _ string, ref contract.RepoRef, number int64, tool string, _ int) ([]byte, error) {
		at := slices.IndexFunc(scan.gcOpen, func(o publishingGCObservation) bool { return o.number == number })
		if at < 0 || (number != 3 && number != 12) {
			t.Fatalf("unexpected forge read for request %d", number)
		}
		o := scan.gcOpen[at]
		commits := []doc{{"sha": strings.Repeat("a", 40)}}
		if number == 12 {
			commits = append(commits, doc{"sha": o.head})
		}
		switch tool {
		case "publishing_gc_commits":
			return jsonBytes(commits), nil
		case "publishing_gc_request":
			return jsonBytes(doc{
				"number": number, "html_url": o.url, "state": "open", "draft": true, "commits": len(commits),
				"created_at": old, "updated_at": old,
				"head": doc{"sha": o.head, "ref": o.branch, "repo": doc{"full_name": ref.Slug}},
				"base": doc{"ref": o.base, "repo": doc{"full_name": ref.Slug}},
			}), nil
		default:
			t.Fatalf("unexpected forge tool %s", tool)
			return nil, nil
		}
	}
	// Repeating the same observation must keep one item per eligible request and exclude independently added commits.
	for range 2 {
		if err := enqueuePublishingGC(env.ctx, env.app, state, now, read); err != nil {
			t.Fatal(err)
		}
	}
	err = env.app.store.Read(env.ctx, nil, func(q *Request) error {
		rows, err := q.db().PublishingGCDue(q.ctx(), db.PublishingGCDueParams{DueAt: now.Add(time.Minute), Lim: 20})
		if err != nil {
			return err
		}
		var got []int64
		for _, r := range rows {
			got = append(got, r.Number)
		}
		slices.Sort(got)
		if !slices.Equal(got, []int64{1, 2, 3}) {
			t.Fatalf("unexpected queued requests %v", got)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPublishingGCStaleDraftActivity(t *testing.T) {
	now := time.Now().UTC()
	old := now.Add(-gcDraftAge - time.Hour)
	ready := publishingGCObservation{branch: "fleet/invented", draft: true, created: old, updated: old}
	if !ready.staleDraft(now) {
		t.Fatal("old inactive Fleet draft should qualify for commit verification")
	}
	for _, tc := range []struct {
		name   string
		change func(*publishingGCObservation)
	}{
		{"recent creation", func(o *publishingGCObservation) { o.created = now }},
		{"recent activity", func(o *publishingGCObservation) { o.updated = now }},
		{"unknown activity", func(o *publishingGCObservation) { o.updated = time.Time{} }},
		{"active checks", func(o *publishingGCObservation) { o.active = true }},
		{"ready for review", func(o *publishingGCObservation) { o.draft = false }},
		{"custom prefix unowned", func(o *publishingGCObservation) { o.branch = "other/invented" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := ready
			tc.change(&o)
			if o.staleDraft(now) {
				t.Fatal("draft must be excluded")
			}
		})
	}
}

// Replacement proof must be a distinct, unambiguous merge in the same provider repository.
func TestPublishingGCSupersededProof(t *testing.T) {
	const req = "https://github.com/o/r/pull/10"
	task := func(m deliveryMergedPR) publishingGCTask {
		return publishingGCTask{id: "t", state: string(db.TaskStateCompleted), merged: m}
	}
	merged := deliveryMergedPR{Number: 11, URL: "https://github.com/o/r/pull/11", MergedAt: "2026-01-01T00:00:00Z"}
	if got := task(merged).reason(req); got != gcSuperseded {
		t.Fatalf("matching merge: %q", got)
	}
	for name, m := range map[string]deliveryMergedPR{
		"same request": {Number: 10, URL: req, MergedAt: merged.MergedAt},
		"other repo":   {Number: 11, URL: "https://github.com/x/y/pull/11", MergedAt: merged.MergedAt},
		"ambiguous":    {Number: 11, URL: merged.URL, MergedAt: merged.MergedAt, Stage: "ambiguous"},
		"not merged":   {Number: 11, URL: merged.URL},
	} {
		if got := task(m).reason(req); got != "" {
			t.Errorf("%s: reason %q", name, got)
		}
	}
	gl := task(deliveryMergedPR{Number: 5, URL: "https://gitlab.com/acme/pull/two/-/merge_requests/5", MergedAt: merged.MergedAt})
	if got := gl.reason("https://gitlab.com/acme/pull/one/-/merge_requests/5"); got != "" {
		t.Errorf("GitLab repositories containing /pull/ must not collide: %q", got)
	}
	comment := "Closed automatically by Fleet: " + gcSuperseded + " (T-1)"
	if !legacySupersededDelete(publishingGCRequestPrefix+"x", comment, false) ||
		legacySupersededDelete(publishingGCRequestPrefix+"x", comment, true) ||
		legacySupersededDelete(publishingGCRequestPrefix+"x", "Closed automatically by Fleet: "+gcCancelled, false) ||
		legacySupersededDelete("operator", comment, false) {
		t.Error("only a non-keep superseded GC command is fenced")
	}
	row := db.ForgeRetirement{RequestID: publishingGCRequestPrefix + "x", ClosingComment: ptr("Closed automatically by Fleet: " + gcSuperseded + " (T-1)")}
	if !retirementKeepsRef(row) {
		t.Error("superseded GC retirement must keep its ref, including one recorded before the change")
	}
	row.ClosingComment = ptr("Closed automatically by Fleet: " + gcCancelled)
	if retirementKeepsRef(row) {
		t.Error("unrelated GC reasons keep their existing deletion")
	}
	if retirementKeepsRef(db.ForgeRetirement{RequestID: "operator", ClosingComment: row.ClosingComment}) {
		t.Error("explicit operator close keeps its existing behavior")
	}
}
