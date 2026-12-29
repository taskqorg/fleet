package projectpublisher

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

var fleetRepository = repository{RepoID, Repo}

// Own test O6: publishing never overwrites, deletes or merges a commit that it was not given.
func TestPublishing(t *testing.T) {
	t.Run("close", closeDeletesOnlyItsBranch)
	t.Run("lease and merge head", leaseAndMergeHead)
	t.Run("review before ready", readyNeedsReviewOfHead)
	t.Run("provider fault", faultIsNotRefusal)
	t.Run("rerun follows the workflow of main", rerunFollowsTheWorkflowOfMain)
	t.Run("a repository serves its own project", repositoryServesItsOwnProject)
	t.Run("release start", releaseStartsOnce)
}

// Fleet's release starts on main, once: not without a change, and not while a run of the App already waits.
func releaseStartsOnce(t *testing.T) {
	run := func(actor, status, title string) string {
		return fmt.Sprintf(`{"id":7,"html_url":"https://github.com/invented/7","status":%q,"head_branch":"main","display_title":%q,"actor":{"login":%q}}`, status, title, actor)
	}
	for _, c := range []struct {
		name, ahead, runs, right, state string
		answer, started                 int
		fails                           string
	}{
		{"main is the newest release", "0", "", "write", "nothing", 200, 0, ""},
		{"nothing waits", "3", "", "write", "started", 200, 1, ""},
		{"releases are paused", "3", "", "write", "paused", 200, 1, ""},
		{"a run of the App waits", "3", run("invented-person", "queued", "") + "," + run(Actor, "pending", ""), "write", "waiting", 200, 0, ""},
		{"a paused run of the App waits", "3", run(Actor, "pending", ReleasePausedTitle), "write", "paused", 200, 0, ""},
		{"a run of the App has begun", "3", run(Actor, "in_progress", ""), "write", "started", 200, 1, ""},
		{"GitHub does not answer", "3", "", "write", "", 502, 1, ReleaseUnconfirmed + ": publisher-provider-http-502"},
		{"GitHub refuses", "3", "", "write", "", 403, 1, "publisher-provider-http-403"},
		{"no count", "null", "", "write", "", 200, 0, "publisher-provider-reply-invalid"},
		{"no right", "3", "", "read", "", 200, 0, "publisher_actions_write_missing"},
	} {
		started := 0
		now := time.Now()
		g := github{token: token{repo: fleetRepository, value: "invented", verified: now, expires: now.Add(time.Hour), permissions: map[string]string{"actions": c.right}}}
		g.installation = &installation{cached: g.token, do: func(r *http.Request) (*http.Response, error) {
			code, body := 200, ""
			switch r.Method + " " + r.URL.Path {
			case "GET /repos/" + Repo + "/releases/latest":
				body = `{"tag_name":"v1.2.3"}`
			case "GET /repos/" + Repo + "/compare/v1.2.3...main":
				body = `{"ahead_by":` + c.ahead + `}`
			case "GET /repos/" + Repo + "/actions/workflows/release.yml/runs":
				body = `{"workflow_runs":[` + c.runs + `]}`
			case "POST /repos/" + Repo + "/actions/workflows/release.yml/dispatches":
				sent, _ := io.ReadAll(r.Body)
				if string(sent) != `{"ref":"main","return_run_details":true}` {
					t.Errorf("%s: sent %s", c.name, sent)
				}
				started, code, body = started+1, c.answer, `{"workflow_run_id":9,"html_url":"https://github.com/invented/9"}`
			case "GET /repos/" + Repo + "/actions/runs/9":
				body = `{"display_title":"Merge pull request #1"}`
				if c.state == "paused" {
					body = `{"display_title":"` + ReleasePausedTitle + `"}`
				}
			default:
				t.Errorf("%s: unexpected %s %s", c.name, r.Method, r.URL.Path)
			}
			return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
		}}
		out, err := g.startRelease(t.Context())
		want := any(nil)
		if c.runs != "" && c.started == 0 {
			want = int64(7)
		} else if c.started == 1 {
			want = int64(9)
		}
		if started != c.started || (err == nil) != (c.fails == "") || err != nil && err.Error() != c.fails || err == nil && (out["state"] != c.state || out["runId"] != want || out["release"] != "v1.2.3") {
			t.Errorf("%s: %v, %v, %d started", c.name, out, err, started)
		}
	}
	// The run of the App reads the pause itself; the publisher knows it by the title.
	workflow, err := os.ReadFile("../../.github/workflows/release.yml")
	const pause = "endsWith(github.actor, '[bot]') && vars.FLEET_RELEASE_PAUSE"
	if err != nil || strings.Count(string(workflow), pause) != 2 || !strings.HasSuffix(Actor, "[bot]") || !strings.Contains(string(workflow), "'"+ReleasePausedTitle+"'") {
		t.Errorf("release.yml does not name a paused run of the App: %v", err)
	}
}

// Fleet's App publishes a repository for one project alone. Another project that names it in its settings gets nothing.
func repositoryServesItsOwnProject(t *testing.T) {
	ref := func(provider, host, slug string) contract.RepoRef {
		return contract.RepoRef{Provider: provider, Host: host, Slug: slug}
	}
	for _, c := range []struct {
		project          string
		ref              contract.RepoRef
		required, serves bool
	}{
		{"fleet", ref("github", Host, Repo), true, true},
		{"fleet", ref("github", Host, strings.ToUpper(Repo)), true, true},
		{"other", ref("github", Host, Repo), true, false},
		{"", ref("github", Host, Repo), true, false},
		{"fleet-canary", ref("github", Host, Owner+"/fleet-canary"), true, true},
		{"fleet", ref("github", Host, Owner+"/fleet-canary"), true, false},
		{"fin", ref("github", Host, Owner+"/fin"), true, true},
		{"fleet-canary", ref("github", Host, Owner+"/fin"), true, false},
		{"other", ref("github", Host, Owner+"/other"), false, false},
		{"", ref("github", Host, Owner+"/other"), false, false},
		{"fleet", ref("gitlab", "gitlab.example.test", Repo), false, false},
	} {
		if Required(c.ref) != c.required || Serves(c.project, c.ref) != c.serves {
			t.Errorf("project %q, %v: required %t, serves %t", c.project, c.ref, Required(c.ref), Serves(c.project, c.ref))
		}
	}
	if fleet, other := OperationRepo(ref("github", Host, "TaskqOrg/Fleet")), OperationRepo(ref("github", Host, Owner+"/other")); fleet != "" || other != Owner+"/other" {
		t.Errorf("an operation names Fleet's repository %q and another one %q", fleet, other)
	}
	other := ref("github", Host, Owner+"/other")
	served[other.Slug] = "other"
	defer delete(served, other.Slug)
	if operationKind("/readiness?merge=main&repo=taskqorg%2Fother") != "readiness.merge" || operationKind("/readiness?push=dry-run&repo=taskqorg%2Fother") != "readiness.push" {
		t.Error("a probe of another repository loses its name in telemetry")
	}
	if !Serves("other", other) || Serves("fleet", other) || Own(other) || !Own(ref("github", Host, Repo)) {
		t.Error("a second repository belongs to its own project and inherits no rule of Fleet's own repository")
	}
}

// A review is recorded only for the current head of the PR, and only a passing review by the publisher makes it ready.
func readyNeedsReviewOfHead(t *testing.T) {
	const branch = "fleet/invented-session"
	head := strings.Repeat("a", 40)
	repository := fmt.Sprintf(`{"id":%d,"full_name":%q}`, RepoID, Repo)
	now := time.Now()
	statuses, writes := "null", []string{}
	lag, drop, broken := 0, false, false // reads that miss the written status; a write that never shows; reads that fail
	status := func(state, kind, login string) string {
		return fmt.Sprintf(`{"state":%q,"description":"Pass","targetUrl":"https://fleet.invalid/results/a","createdAt":"2026-12-25T11:10:17Z","creator":{"__typename":%q,"login":%q}}`, state, kind, login)
	}
	passed := status("SUCCESS", "Bot", Slug)
	g := github{token: token{repo: fleetRepository, value: "invented", verified: now, expires: now.Add(time.Hour)}}
	g.installation = &installation{cached: g.token, do: func(r *http.Request) (*http.Response, error) {
		body := "{}"
		switch r.Method + " " + r.URL.Path {
		case "GET " + "/repos/" + Repo + "/pulls/42":
			body = fmt.Sprintf(`{"node_id":"PR_fixture","number":42,"html_url":"https://github.com/%s/pull/42","draft":true,"state":"open","user":{"login":%q},"head":{"sha":%q,"ref":%q,"repo":%s},"base":{"ref":"main","repo":%s}}`,
				Repo, Actor, head, branch, repository, repository)
		case "POST " + "/repos/" + Repo + "/statuses/" + head:
			writes = append(writes, "review")
			if !drop {
				statuses = passed
			}
		case "POST /graphql":
			query, _ := io.ReadAll(r.Body)
			body = fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"id":"PR_fixture","headRefOid":%q,"state":"OPEN","isDraft":true}}}}`, head)
			if strings.Contains(string(query), "markPullRequestReadyForReview") {
				writes, body = append(writes, "ready"), `{"data":{}}`
			}
			if strings.Contains(string(query), `context(name:\"code-review\")`) {
				latest := statuses
				if lag > 0 {
					lag, latest = lag-1, "null"
				}
				if broken {
					return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader("{}"))}, nil
				}
				body = fmt.Sprintf(`{"data":{"repository":{"object":{"oid":%q,"status":{"context":%s}}}}}`, head, latest)
			}
		default:
			writes = append(writes, r.Method+" "+r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	}}
	ready := Operation{Action: "mark_ready", Branch: branch, Number: 42, Base: "main", ReleaseNow: true}
	review := Operation{Action: "record_code_review", Branch: branch, Number: 42, Base: "main", Head: strings.Repeat("b", 40), Description: "Pass", TargetURL: "https://fleet.invalid/results/a"}
	for name, reviews := range map[string]string{
		"no review":               "null",
		"failed review":           status("FAILURE", "Bot", Slug),
		"review by someone else":  status("SUCCESS", "User", "invented-person"),
		"a user named as the bot": status("SUCCESS", "User", Slug),
	} {
		statuses = reviews
		if _, err := g.publication(t.Context(), ready); err == nil || !strings.Contains(err.Error(), "independent Pass") {
			t.Errorf("%s: marked ready: %v", name, err)
		}
	}
	if _, err := g.publication(t.Context(), review); err == nil || len(writes) != 0 {
		t.Fatalf("a review of another commit was recorded: %v, writes %v", err, writes)
	}
	review.Head = head
	// A status that never shows is not recorded, and the refusal says what was read.
	statuses, drop = "null", true
	short, cancel := context.WithTimeout(t.Context(), readbackPoll/2)
	defer cancel()
	if _, err := g.publication(short, review); err == nil || err.Error() != "publisher-code-review-readback-unconfirmed: status absent" {
		t.Fatalf("a missing status was recorded: %v", err)
	}
	broken = true
	if _, err := g.publication(t.Context(), review); err == nil || err.Error() != "publisher-code-review-readback-unconfirmed: publisher-provider-http-502" {
		t.Fatalf("a failed read after the write lost its step: %v", err)
	}
	broken, writes = false, nil
	unnamed := review
	unnamed.TargetURL = ""
	if _, err := g.publication(t.Context(), unnamed); err == nil || len(writes) != 0 {
		t.Fatalf("a review without its artifact was written: %v, writes %v", err, writes)
	}
	// The same request again: the first read misses the status and a later one shows it.
	drop, lag, writes = false, 1, nil
	for _, op := range []Operation{review, ready} {
		if _, err := g.publication(t.Context(), op); err != nil {
			t.Fatalf("%s: %v", op.Action, err)
		}
	}
	if fmt.Sprint(writes) != "[review ready POST /repos/"+Repo+"/issues/42/labels]" {
		t.Fatalf("writes %v", writes)
	}
}

// A rebase is pushed once and only over the head that the caller saw; every merge request carries the exact head.
func leaseAndMergeHead(t *testing.T) {
	const branch = "fleet/invented-session"
	before, after := strings.Repeat("a", 40), strings.Repeat("b", 40)
	head := before
	repository := fmt.Sprintf(`{"id":%d,"full_name":%q}`, RepoID, Repo)
	const bodyMarkdown = "Owner selection (invented)\r\n\r\nPrior comparison and a human edit.\n"
	author, headRepo, draft, queueEntry := Actor, repository, true, "null"
	live, edits := bodyMarkdown, 0
	now := time.Now()
	g := github{token: token{repo: fleetRepository, value: "invented", verified: now, expires: now.Add(time.Hour)}}
	g.installation = &installation{cached: g.token, do: func(r *http.Request) (*http.Response, error) {
		body := "[]"
		switch r.Method + " " + r.URL.Path {
		case "GET " + "/repos/" + Repo + "/pulls/42", "GET " + "/repos/" + Repo + "/pulls":
			body = fmt.Sprintf(`{"node_id":"PR_fixture","number":42,"html_url":"https://github.com/%s/pull/42","body":%q,"draft":%t,"state":"open","user":{"login":%q},"head":{"sha":%q,"ref":%q,"repo":%s},"base":{"ref":"main","repo":%s}}`,
				Repo, live, draft, author, head, branch, headRepo, repository)
			if r.URL.Path == "/repos/"+Repo+"/pulls" {
				body = "[" + body + "]"
			}
		case "PATCH " + "/repos/" + Repo + "/pulls/42":
			var sent struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
				t.Fatal(err)
			}
			live, edits, body = sent.Body, edits+1, "{}"
		case "GET " + "/repos/" + Repo + "/git/ref/heads/" + branch:
			body = fmt.Sprintf(`{"ref":"refs/heads/%s","object":{"sha":%q,"type":"commit"}}`, branch, head)
		case "POST /graphql":
			query, _ := io.ReadAll(r.Body)
			if !strings.HasPrefix(string(query), `{"query":"query(`) {
				t.Fatalf("unexpected GraphQL write: %s", query)
			}
			body = fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"id":"PR_fixture","headRefOid":%q,"state":"OPEN","isDraft":%t,"isMergeQueueEnabled":true,"mergeStateStatus":"CLEAN","mergeQueueEntry":%s}}}}`, head, draft, queueEntry)
		default:
			t.Fatalf("unexpected GitHub operation: %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	}}
	pushes := 0
	push := func(context.Context) error { pushes++; head = after; return nil }
	op := Operation{Action: RepublishDraft, Branch: branch, Number: 42, Base: "main", Head: after, Lease: strings.Repeat("c", 40), DraftOnly: true}
	if _, err := g.republish(t.Context(), op, push); err == nil || !strings.Contains(err.Error(), "stale remote lease") || pushes != 0 {
		t.Fatalf("a stale lease reached Git: %v, pushes %d", err, pushes)
	}
	op.Lease = before
	if out, err := g.republish(t.Context(), op, push); err != nil || out["headSha"] != after || pushes != 1 {
		t.Fatalf("rebase: %v, %v, pushes %d", out, err, pushes)
	}
	op.RecoverDraftReceipt = true
	if _, err := g.republish(t.Context(), op, push); err != nil || pushes != 1 {
		t.Fatalf("a completed rebase was pushed again: %v, pushes %d", err, pushes)
	}
	// Reuse exposes the existing Markdown only on an explicit read of its exact draft head.
	reuse := Operation{Action: "publish_draft", Branch: branch, Base: "main", Head: after, Body: "invented replacement"}
	if out, err := g.publication(t.Context(), reuse); err != nil || out["existing"] != true || out["draftBody"] != nil {
		t.Fatalf("unexpected reuse result: %v, %v", out, err)
	}
	read := Operation{Action: "status", Branch: branch, Base: "main", Head: after}
	if out, err := g.publication(t.Context(), read); err != nil || out["draftBody"] != bodyMarkdown {
		t.Fatalf("draft body readback lost the existing content: %v, %v", out, err)
	}
	// One passage of the live description changes and a person's text around it stays; a refusal writes nothing.
	for _, c := range []struct{ old, author, entry, want string }{
		{"Prior comparison", "invented-person", "null", "that Fleet wrote"},
		{"Prior comparison", Actor, `{"id":"invented-queue","state":"QUEUED"}`, "before its merge is requested"},
		{"an", Actor, "null", "exactly once"},
		{"Prior comparison", Actor, "null", ""},
		{"Prior comparison", Actor, "null", ""}, // the same request again, after a lost answer: no second write
		{"comparison", Actor, "null", ""},       // the old passage is only inside the new text
	} {
		author, queueEntry = c.author, c.entry
		edit := Operation{Action: EditBody, Branch: branch, Base: "main", Head: after, Replaces: c.old, Body: "Corrected comparison"}
		if _, err := g.publication(t.Context(), edit); (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("replacing %q: %v, want %q", c.old, err, c.want)
		}
	}
	if got, err := ReplacePassage("Passed locally and in CI.", "Passed locally and in CI", "in CI"); err != nil || got != "in CI." {
		t.Errorf("a shortened passage reads %q, %v", got, err)
	}
	if live != strings.Replace(bodyMarkdown, "Prior", "Corrected", 1) || edits != 1 {
		t.Errorf("after %d edits the description is %q", edits, live)
	}
	for _, c := range []struct {
		head, author, entry string
		draft               bool
	}{
		{"", Actor, "null", true},
		{before, Actor, "null", true},
		{after, "invented-person", "null", true},
		{after, Actor, "null", false},
		{after, Actor, `{"id":"invented-queue","state":"QUEUED"}`, true},
	} {
		read.Head, author, queueEntry, draft = c.head, c.author, c.entry, c.draft
		if out, err := g.publication(t.Context(), read); err != nil || out["draftBody"] != nil {
			t.Errorf("unexpected body for %#v: %v, %v", c, out, err)
		}
	}
	read.Head, author, queueEntry, draft, headRepo = after, Actor, "null", true, `{"id":42,"full_name":"invented/fleet"}`
	if _, err := g.publication(t.Context(), read); err == nil {
		t.Error("status accepted a PR from a fork")
	}
	for _, state := range []string{"CLEAN", "BLOCKED"} {
		for _, queue := range []bool{true, false} {
			query, args := GitHubMergeMutation("PR_fixture", after, "squash", state, queue)
			if args["head"] != after || !strings.Contains(query, "expectedHeadOid:$head") {
				data, _ := json.Marshal(args)
				t.Errorf("%s, queue %v: the merge lost its exact head: %s %s", state, queue, query, data)
			}
		}
	}
}
