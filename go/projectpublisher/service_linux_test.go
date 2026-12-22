package projectpublisher

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestTaskPublishingHandoff(t *testing.T) {
	p := &publisher{tickets: make(map[string]pushTicket)}
	const task = "invented-task"
	op := Operation{Action: "publish_draft", Branch: "fleet/invented-writer", TaskID: task}
	redeeming, waiting := p.issue(op), p.issue(op)
	other := p.issue(Operation{Action: "publish_draft", Branch: "fleet/other-writer", TaskID: "invented-other-task"})
	if _, ok := p.consume(redeeming); !ok {
		t.Fatal("publishing ticket could not start its push")
	}
	if err := p.fenceTaskPushes(task); err == nil {
		t.Fatal("moved publishing while the prior writer was pushing")
	}
	p.finishTaskPush(task)
	if err := p.fenceTaskPushes(task); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.consume(waiting); ok {
		t.Fatal("the superseded writer redeemed its unused ticket")
	}
	if _, ok := p.consume(other); !ok {
		t.Fatal("the handoff affected another task's ticket")
	}
	p.finishTaskPush("invented-other-task")
}

// The operator service admits only scoped operations. Its provider path verifies repository scope,
// refreshes its installation identity, and fences delivery against the pull request's exact head.
func TestPublishingAppAPI(t *testing.T) {
	prevPoll := readbackPoll
	readbackPoll = 10 * time.Millisecond // the readbacks below poll a fake provider: no second between reads
	t.Cleanup(func() { readbackPoll = prevPoll })
	key, err := testAppKey()
	if err != nil {
		t.Fatal(err)
	}
	const branch = "fleet/invented-session"
	worktree, remote := t.TempDir(), t.TempDir()
	runGit := func(dir string, args ...string) string {
		t.Helper()
		out, err := git(context.Background(), dir, nil, "", append([]string{"-c", "protocol.file.allow=always"}, args...)...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(worktree, "fixture"), []byte(value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		runGit(worktree, "add", "fixture")
		runGit(worktree, "commit", "-m", value)
	}
	runGit(remote, "init", "--bare", "--template=", "--object-format=sha1")
	runGit(worktree, "init", "--initial-branch=main", "--template=", "--object-format=sha1")
	runGit(worktree, "config", "user.name", "Invented")
	runGit(worktree, "config", "user.email", "invented@example.test")
	commit("base")
	runGit(worktree, "switch", "-c", branch)
	commit("worker")
	head := runGit(worktree, "rev-parse", "HEAD")
	ref := "refs/heads/" + branch
	runGit(worktree, "push", remote, "HEAD:"+ref)
	runGit(worktree, "switch", "main")
	commit("upstream")
	baseHead := runGit(worktree, "rev-parse", "HEAD")
	runGit(worktree, "switch", branch)
	if _, err := git(context.Background(), worktree, nil, "", "rebase", "main"); err == nil {
		t.Fatal("fixture must conflict during the rebase")
	}
	if err := os.WriteFile(filepath.Join(worktree, "fixture"), []byte("upstream and worker\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit(worktree, "add", "fixture")
	runGit(worktree, "-c", "core.editor=true", "rebase", "--continue")
	rebased := runGit(worktree, "rev-parse", "HEAD")
	const other = "other-fleet-test-peer"
	started, proceed := make(chan struct{}), make(chan struct{})
	firstProbe := true
	var mints int
	var operational string
	var author, description, target string
	var readPull func(string) string
	var listedHead string
	var ready, queued bool
	var statusWrites, draftWrites int
	var branchExists bool
	permissionsJSON := baselineFixture
	repositoryJSON := fmt.Sprintf(`{"id":%d,"full_name":%q}`, RepoID, Repo)

	var p *publisher
	installation := &installation{app: 123, id: 456, key: key, do: func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || (r.URL.Host != "api.github.com" && r.URL.Host != "github.com") {
			t.Fatalf("unexpected provider origin %s", r.URL)
		}
		bearer := r.Header.Get("Authorization")
		reply := func(body string) *http.Response {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /app":
			if firstProbe {
				firstProbe = false
				close(started)
				select {
				case <-proceed:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}
			if strings.Count(bearer, ".") != 2 {
				t.Fatal("App lookup did not use a signed JWT")
			}
			return reply(`{"id":123,"slug":"` + Slug + `","owner":{"login":"taskqorg"}}`), nil
		case "GET /apps/" + Slug:
			if bearer != "" || r.Header.Get("Cookie") != "" {
				t.Fatal("visibility lookup leaked authorization")
			}
			v := reply(privateFixture)
			v.Header = http.Header{"Content-Type": []string{"text/html"}}
			return v, nil
		case "GET " + repoPath + "/installation":
			return reply(fmt.Sprintf(`{"id":456,"app_id":123,"app_slug":%q,"repository_selection":"selected","permissions":%s}`, Slug, permissionsJSON)), nil
		case "POST /app/installations/456/access_tokens":
			mints++
			var input struct {
				RepositoryIDs []int64 `json:"repository_ids"`
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Fatal(err)
			}
			value := fmt.Sprintf("invented-installation-token-%d", mints)
			issuedScope := baselineFixture
			if len(input.RepositoryIDs) > 0 {
				if len(input.RepositoryIDs) != 1 || input.RepositoryIDs[0] != RepoID {
					t.Fatal("operational token requires exact repo ID")
				}
				operational = value
				issuedScope = permissionsJSON
			}
			return reply(fmt.Sprintf(`{"token":%q,"expires_at":%q,"permissions":%s}`,
				value, time.Now().UTC().Add(time.Hour).Format(time.RFC3339), issuedScope)), nil
		case "GET /installation/repositories":
			if bearer == "Bearer "+operational {
				t.Fatal("expected proof of the complete installation scope")
			}
			return reply(`{"total_count":1,"repositories":[` + repositoryJSON + `]}`), nil
		case "DELETE /installation/token":
			return reply("{}"), nil
		}
		if bearer != "Bearer "+operational || operational == "" {
			t.Fatal("operation did not use the repo-scoped installation token")
		}
		pr := func() string {
			return fmt.Sprintf(`{"node_id":"PR_fixture","number":42,"html_url":"https://github.com/%s/pull/42","title":"fixture","draft":%t,"state":"open","user":{"login":%q},"head":{"sha":%q,"ref":%q,"repo":%s},"base":{"ref":"main","repo":%s}}`,
				Repo, !ready, author, head, branch, repositoryJSON, repositoryJSON)
		}
		switch r.Method + " " + r.URL.Path {
		case "GET " + repoPath + "/git/ref/heads/main":
			return reply(fmt.Sprintf(`{"ref":"refs/heads/main","object":{"sha":%q,"type":"commit"}}`, baseHead)), nil
		case "GET " + repoPath + "/git/ref/heads/" + branch:
			if !branchExists {
				missing := reply("{}")
				missing.StatusCode = http.StatusNotFound
				return missing, nil
			}
			return reply(fmt.Sprintf(`{"ref":%q,"object":{"sha":%q,"type":"commit"}}`, "refs/heads/"+branch, head)), nil
		case "GET " + repoPath + "/pulls/42":
			if readPull != nil {
				return reply(readPull(pr())), nil
			}
			return reply(pr()), nil
		case "GET " + repoPath + "/pulls":
			if r.URL.Query().Get("head") != "taskqorg:"+branch {
				t.Fatal("pull request lookup escaped its branch")
			}
			if author == "" {
				return reply("[]"), nil
			}
			if listedHead != "" {
				return reply("[" + strings.Replace(pr(), head, listedHead, 1) + "]"), nil
			}
			return reply("[" + pr() + "]"), nil
		case "POST " + repoPath + "/pulls":
			draftWrites++
			author = Actor
			lost := reply("{}")
			lost.StatusCode = http.StatusBadGateway
			return lost, nil
		case "POST " + repoPath + "/statuses/" + head:
			var input struct {
				Description string `json:"description"`
				Target      string `json:"target_url"`
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Fatal(err)
			}
			description, target = input.Description, input.Target
			statusWrites++
			return reply("{}"), nil
		case "GET " + repoPath + "/commits/" + head + "/statuses":
			if statusWrites == 0 {
				return reply("[]"), nil
			}
			return reply(fmt.Sprintf(`[{"context":"code-review","state":"success","description":%q,"target_url":%q,"creator":{"login":%q}}]`,
				description, target, Actor)), nil
		case "POST /graphql":
			var req struct {
				Query     string
				Variables map[string]any
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatal(err)
			}
			switch {
			case strings.Contains(req.Query, "markPullRequestReadyForReview"):
				if p.recoveryMu.TryLock() {
					p.recoveryMu.Unlock()
					t.Fatal("mark ready can race a leased draft push")
				}
				ready = true
				return reply(`{"data":{"markPullRequestReadyForReview":{"pullRequest":{"id":"PR_fixture"}}}}`), nil
			case strings.Contains(req.Query, "dequeuePullRequest"):
				if req.Variables["id"] != "PR_fixture" || !queued {
					t.Fatal("dequeue requires the pull request ID from the scoped lookup")
				}
				queued = false
				return reply(`{"data":{"dequeuePullRequest":{"mergeQueueEntry":{"id":"queue-fixture"}}}}`), nil
			case strings.Contains(req.Query, "enqueuePullRequest"):
				if req.Variables["id"] != "PR_fixture" || req.Variables["head"] != head || !ready {
					t.Fatal("merge queue request lost the exact head or PR grant")
				}
				queued = true
				return reply(`{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"id":"queue-fixture"}}}}`), nil
			}
			entry := "null"
			if queued {
				entry = `{"id":"queue-fixture","state":"QUEUED","position":1}`
			}
			return reply(fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"id":"PR_fixture","headRefOid":%q,"state":"OPEN","isDraft":%t,"isMergeQueueEnabled":true,"mergeStateStatus":"CLEAN","mergeQueueEntry":%s}}}}`, head, !ready, entry)), nil
		default:
			t.Fatalf("unexpected provider operation %s %s", r.Method, r.URL.Path)
			return nil, nil
		}
	}}
	p = &publisher{installation: installation, coordinator: 1, executor: 2, tickets: map[string]pushTicket{}}
	serve := func(uid uint32, path string, op Operation) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(op)
		method := http.MethodPost
		if path == "/readiness" {
			method = http.MethodGet
		}
		req := httptest.NewRequest(method, path, strings.NewReader(string(body)))
		w := httptest.NewRecorder()
		p.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), peerKey{}, uid)))
		if strings.Contains(w.Body.String(), "invented-installation-token") {
			t.Fatal("installation token appeared in an IPC reply")
		}
		return w
	}

	probeCtx, cancelProbe := context.WithCancel(context.Background())
	cancelled := make(chan error, 1)
	go func() { _, err := installation.access(probeCtx); cancelled <- err }()
	<-started
	cancelProbe()
	if err := <-cancelled; err == nil || err.Error() != "publisher-installation-verification-pending" {
		t.Fatalf("cancelled probe did not leave shared refresh pending: %v", err)
	}
	close(proceed)

	op := Operation{Action: "publish_draft", Branch: branch, Base: "main", Head: head, Title: "fixture"}
	if w := serve(2, "/operation", op); w.Code != http.StatusForbidden {
		t.Fatal("executor peer could grant publication")
	}
	if w := serve(3, "/readiness", op); w.Code != http.StatusForbidden {
		t.Fatalf("%s could read the installation", other)
	}
	var ticket Reply
	if err := json.Unmarshal(serve(1, "/operation", op).Body.Bytes(), &ticket); err != nil || ticket.Ticket == "" {
		t.Fatalf("draft got no scoped ticket: %v", err)
	}
	checkReadiness := func(wantScope string) {
		t.Helper()
		w := serve(2, "/readiness", op)
		var got Readiness
		var want map[string]string
		if err := json.Unmarshal([]byte(wantScope), &want); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || !got.Ready ||
			got.VerifiedAt == nil || !maps.Equal(got.Permissions, want) {
			t.Fatalf("readiness did not report the verified scope: %s, err=%v", w.Body, err)
		}
	}
	checkReadiness(baselineFixture)
	approved, ok := p.consume(ticket.Ticket)
	if !ok || approved != op {
		t.Fatal("draft ticket lost its operation binding")
	}
	if _, ok := p.consume(ticket.Ticket); ok {
		t.Fatal("draft ticket could be used twice")
	}
	op.Action = "status"
	w := serve(1, "/operation", op)
	if !strings.Contains(w.Body.String(), `"state":"UNPUBLISHED"`) {
		t.Fatalf("unexpected unpublished status %s", w.Body)
	}
	repo := github{installation: installation, token: p.installation.cached}
	draftCtx, cancelDraft := context.WithTimeout(context.Background(), draftReadbackTime)
	defer cancelDraft()
	created, err := repo.draft(draftCtx, approved, func(pushCtx context.Context) error {
		if !errors.Is(pushCtx.Err(), context.DeadlineExceeded) || draftCtx.Err() != nil {
			t.Fatalf("Git timeout did not preserve a live readback context: git=%v draft=%v", pushCtx.Err(), draftCtx.Err())
		}
		branchExists = true
		return pushUnconfirmed
	})
	if err != nil || !branchExists || created["number"] != int64(42) || draftWrites != 1 {
		t.Fatalf("draft creation receipt was not reconciled: %v %v (writes %d)", created, err, draftWrites)
	}
	// The provider already has the branch and draft. This readback needs no Git transport.
	w = httptest.NewRecorder()
	p.run(w, httptest.NewRequest(http.MethodPost, "/push", nil), approved, nil)
	if !strings.Contains(w.Body.String(), `"pullRequestAuthor":"`+Actor+`"`) ||
		!strings.Contains(w.Body.String(), `"existing":true`) || draftWrites != 1 {
		t.Fatalf("draft readback failed or duplicated publication: %s (writes %d)", w.Body, draftWrites)
	}
	op.Action = "mark_ready"
	if w := serve(1, "/operation", op); ready || !strings.Contains(w.Body.String(), "record an independent Pass") {
		t.Fatalf("draft became ready without an independent review: %s", w.Body)
	}
	ready = true // Fixture for the existing reviewed-rebase route on ready pull requests.
	recovery := Operation{Action: RepublishDraft, Branch: branch, Number: 42, Base: "main", Head: rebased, Lease: head}
	var pushCalls int
	gitPush := func(context.Context) error {
		pushCalls++
		runGit(worktree, "push", "--force-with-lease="+ref+":"+recovery.Lease, remote, recovery.Head+":"+ref)
		head = runGit(remote, "rev-parse", ref)
		return nil
	}
	stale := recovery
	stale.Lease = strings.Repeat("c", 40)
	if _, err := repo.republish(context.Background(), stale, gitPush); err == nil || !strings.Contains(err.Error(), "stale remote lease") || pushCalls != 0 {
		t.Fatalf("stale lease reached Git: %v, calls=%d", err, pushCalls)
	}
	fresh := recovery
	fresh.Branch = "fleet/invented-fresh-workspace-for-same-task"
	if _, err := repo.republish(context.Background(), fresh, gitPush); err == nil || !strings.Contains(err.Error(), "binding-mismatch") || pushCalls != 0 {
		t.Fatalf("fresh workspace reached Git: %v, calls=%d", err, pushCalls)
	}
	queued = true
	if _, err := repo.republish(context.Background(), recovery, gitPush); err == nil || !strings.Contains(err.Error(), "active merge request") || pushCalls != 0 {
		t.Fatalf("queued PR reached Git: %v, calls=%d", err, pushCalls)
	}
	op.Action = "cancel_merge_request"
	if w := serve(1, "/operation", op); queued || !strings.Contains(w.Body.String(), `"cancelled":true`) {
		t.Fatalf("worker could not cancel merge before recovery: %s", w.Body)
	}
	if _, err := repo.republish(context.Background(), recovery, func(context.Context) error { return pushUnconfirmed }); !strings.Contains(fmt.Sprint(err), "read status before retrying") || head != recovery.Lease {
		t.Fatalf("a Git lease race was reported as published: %v, head=%s", err, head)
	}
	draftRebase := recovery
	draftRebase.DraftOnly = true
	if _, err := repo.republish(context.Background(), draftRebase, gitPush); err == nil ||
		!strings.Contains(err.Error(), "requires a draft PR") || pushCalls != 0 {
		t.Fatalf("ready PR reached Git without review: %v, calls=%d", err, pushCalls)
	}
	ready = false
	// A valid candidate built before main advanced must fail before the Git network write.
	staleBase := draftRebase
	staleBase.Head, staleBase.Lease = draftRebase.Lease, runGit(worktree, "rev-parse", draftRebase.Lease+"^")
	pack, err := git(t.Context(), worktree, strings.NewReader(staleBase.Head+"\n"), "", "pack-objects", "--stdout", "--revs")
	if err != nil {
		t.Fatal(err)
	}
	if err := push(t.Context(), staleBase, bytes.NewReader(pack), repo); err == nil || !strings.Contains(err.Error(), "does not contain current main") {
		t.Fatalf("stale base passed the draft rebase push check: %v", err)
	}
	var pullReads int
	readPull = func(body string) string {
		pullReads++
		if pullReads == 2 {
			return strings.Replace(body, recovery.Head, recovery.Lease, 1)
		}
		return body
	}
	result, err := repo.republish(context.Background(), draftRebase, func(ctx context.Context) error {
		if err := gitPush(ctx); err != nil {
			return err
		}
		return pushUnconfirmed
	})
	readPull = nil
	if err != nil || result["headSha"] != recovery.Head || result["number"] != int64(42) || result["existing"] != true || result["isDraft"] != true || result["draftRebase"] != true || statusWrites != 0 || pushCalls != 1 {
		t.Fatalf("existing PR failed to republish: %v, %v, calls=%d", result, err, pushCalls)
	}
	assertReadback := func(result map[string]any, reason string) {
		t.Helper()
		readback, _ := result["publicationReadback"].(map[string]any)
		refusal, _ := readback["initialRefusal"].(map[string]any)
		if readback["branchHeadSha"] != recovery.Head || readback["pullRequestId"] != "PR_fixture" ||
			refusal["headSha"] != recovery.Lease || refusal["error"] != reason {
			t.Fatalf("receipt did not retain the initial refusal and exact branch proof: %v", result)
		}
	}
	assertReadback(result, pushUnconfirmed.Error())
	draftRebase.RecoverDraftReceipt = true
	reconciled, err := repo.republish(context.Background(), draftRebase, gitPush)
	if err != nil || pushCalls != 1 || reconciled["draftRebase"] != true {
		t.Fatalf("readback of a completed draft rebase tried to push again: %v, %v, calls=%d", reconciled, err, pushCalls)
	}
	assertReadback(reconciled, "earlier managed draft rebase receipt requires readback")

	update := approved
	update.Head = recovery.Head
	listedHead = recovery.Lease // The Git ref is already exact, but the PR list still lags.
	for _, tc := range []struct {
		name, from, to string
	}{
		{name: "exact"},
		{name: "different PR number", from: `"number":42`, to: `"number":43`},
		{name: "different provider identity", from: `"PR_fixture"`, to: `"PR_other"`},
		{name: "different branch", from: branch, to: "fleet/unrelated"},
		{name: "third head", from: recovery.Head, to: strings.Repeat("d", 40)},
		{name: "closed", from: `"state":"open"`, to: `"state":"closed"`},
		{name: "branch moved", from: "branch ref"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() { readPull, head = nil, recovery.Head }()
			reads := 0
			readPull = func(body string) string {
				reads++
				if reads == 1 {
					return strings.Replace(body, recovery.Head, recovery.Lease, 1)
				}
				if tc.name == "branch moved" {
					head = strings.Repeat("d", 40)
				}
				return strings.Replace(body, tc.from, tc.to, 1)
			}
			got, err := repo.draft(context.Background(), update, func(context.Context) error {
				t.Fatal("readback attempted a second push")
				return nil
			})
			if tc.name == "exact" {
				if err != nil || got["number"] != int64(42) || got["headSha"] != recovery.Head {
					t.Fatalf("exact draft update did not settle: %v, %v", got, err)
				}
				assertReadback(got, publicationHeadUnconfirmed.Error())
			} else if err == nil || got != nil {
				t.Fatalf("unrelated readback settled publication: %v, %v", got, err)
			}
			if reads != 2 || draftWrites != 1 {
				t.Fatalf("unexpected provider reads or writes: PR reads=%d, creates=%d", reads, draftWrites)
			}
		})
	}
	listedHead = ""
	op.Action, op.Head, op.Description, op.TargetURL = "record_code_review", recovery.Lease, "medium, 0 findings fixed", "https://example.test/review"
	if w := serve(1, "/operation", op); statusWrites != 0 || !strings.Contains(w.Body.String(), "reviewed head") {
		t.Fatal("mismatched head permitted status write")
	}
	op.Head = head
	if w := serve(1, "/operation", op); statusWrites != 1 || !strings.Contains(w.Body.String(), `"readbackVerified":true`) {
		t.Fatalf("review status not read back: %s", w.Body)
	}
	op.Action = "mark_ready"
	if w := serve(1, "/operation", op); !ready || !strings.Contains(w.Body.String(), `"isDraft":false`) {
		t.Fatalf("rebased draft could not be marked ready after review: %s", w.Body)
	}
	op.Action, op.MergeMethod = "request_merge", "squash"
	if w := serve(1, "/operation", op); !queued || !strings.Contains(w.Body.String(), `"autoMergeEnabled":true`) {
		t.Fatalf("merge queue request unconfirmed: %s", w.Body)
	}
	old := operational
	permissionsJSON = workflowFixture
	p.installation.cached.verified = time.Now().Add(-11 * time.Minute)
	op.Action = "status"
	if w := serve(1, "/operation", op); operational == old || mints != 4 || !strings.Contains(w.Body.String(), `"state":"QUEUED"`) {
		t.Fatalf("status after forced rotation: %s", w.Body)
	}
	checkReadiness(workflowFixture)
	permissionsJSON = baselineFixture
	p.installation.invalidate(operational)
	checkReadiness(baselineFixture)
	recoveryTicket := p.issue(draftRebase)
	unrelated := recovery
	unrelated.Number, unrelated.Branch = 43, "fleet/invented-unrelated"
	otherTicket := p.issue(unrelated)
	op.Action, op.Number, op.Branch, op.Head = FenceRecovery, 42, "", ""
	if w := serve(1, "/operation", op); !strings.Contains(w.Body.String(), `"fenced":true`) || !queued {
		t.Fatalf("coordinator fence must revoke tickets before the provider cancellation dispatch: %s", w.Body)
	}
	if _, ok := p.consume(recoveryTicket); ok {
		t.Fatal("recovery ticket survived the pre-dispatch veto fence")
	}
	if _, ok := p.consume(otherTicket); !ok {
		t.Fatal("veto invalidated an unrelated PR's recovery ticket")
	}
	op.Action = "cancel_merge_request"
	if w := serve(1, "/operation", op); queued || !strings.Contains(w.Body.String(), `"cancelled":true`) {
		t.Fatalf("operator cancellation failed: %s", w.Body)
	}
	permissionsJSON = strings.TrimSuffix(workflowFixture, "}") + `,"actions":"read"}`
	p.installation.invalidate(operational)
	w = serve(2, "/readiness", op)
	var refused Readiness
	if err := json.Unmarshal(w.Body.Bytes(), &refused); err != nil || refused.Ready ||
		refused.Reason != "publisher-installation-binding-unverified" || refused.Permissions != nil || refused.VerifiedAt != nil {
		t.Fatalf("unexpected grant did not clear readiness: %s, err=%v", w.Body, err)
	}
}

// Credential mode is evaluated only after the exact read-only systemd directory is verified.
func TestPublisherCredentialMode(t *testing.T) {
	t.Setenv("CREDENTIALS_DIRECTORY", t.TempDir())
	if _, err := readCredential(); err == nil || err.Error() != "publisher systemd credential directory invalid" {
		t.Fatal("a caller-selected PEM directory was accepted")
	}
	const service = 61100
	for _, tc := range []struct {
		mode         uint32
		owner, group uint32
		links        uint64
		want         bool
	}{
		{unix.S_IFREG | 0440, 0, 0, 1, true},
		{unix.S_IFREG | 0400, service, service, 1, true},
		{unix.S_IFREG | 0440, 0, service, 1, false},
		{unix.S_IFREG | 0444, 0, 0, 1, false},
		{unix.S_IFREG | 0640, 0, 0, 1, false},
		{unix.S_IFREG | 0440, 0, 0, 2, false},
		{unix.S_IFLNK | 0440, 0, 0, 1, false},
	} {
		st := unix.Stat_t{Mode: tc.mode, Uid: tc.owner, Gid: tc.group}
		st.Nlink = 1
		if tc.links == 2 {
			st.Nlink = 2
		}
		if got := validCredentialMode(st, service); got != tc.want {
			t.Errorf("mode %o uid %d gid %d links %d = %t", tc.mode, tc.owner, tc.group, tc.links, got)
		}
	}
}

// The receiver sees an object stream. Candidate configuration and transport settings need not be trusted.
func TestPublisherExactHeadObjectImport(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	run := func(stdin io.Reader, args ...string) []byte {
		t.Helper()
		b, err := git(ctx, dir, stdin, "", args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return b
	}
	run(nil, "init", "--template=", "--object-format=sha1", ".")
	run(nil, "-c", "user.name=Invented", "-c", "user.email=invented@example.test", "commit", "--allow-empty", "-m", "fixture")
	head := strings.TrimSpace(string(run(nil, "rev-parse", "HEAD")))
	pack := run(strings.NewReader(head+"\n"), "pack-objects", "--stdout", "--revs")
	if err := importPublishingObjects(ctx, t.TempDir(), bytes.NewReader(pack), head, nil); err != nil {
		t.Fatalf("authorized pack failed: %v", err)
	}
	if err := importPublishingObjects(ctx, t.TempDir(), bytes.NewReader(pack), strings.Repeat("a", 40), nil); err == nil || err.Error() != "publisher-object-head-mismatch" {
		t.Fatalf("different authorized head was accepted: %v", err)
	}
}

func TestPublisherIncrementalPackRequiresRecordedBase(t *testing.T) {
	ctx := t.Context()
	origin := t.TempDir()
	run := func(stdin io.Reader, args ...string) []byte {
		t.Helper()
		out, err := git(ctx, origin, stdin, "", args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	run(nil, "init", "--template=", "--object-format=sha1", "--initial-branch=main", ".")
	if err := os.WriteFile(filepath.Join(origin, "base.txt"), []byte("invented shared file\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run(nil, "add", "base.txt")
	run(nil, "-c", "user.name=Invented", "-c", "user.email=invented@example.test", "commit", "-m", "base")
	base := strings.TrimSpace(string(run(nil, "rev-parse", "HEAD")))
	run(nil, "checkout", "-b", "candidate")
	run(nil, "-c", "user.name=Invented", "-c", "user.email=invented@example.test", "commit", "--allow-empty", "-m", "candidate")
	head := strings.TrimSpace(string(run(nil, "rev-parse", "HEAD")))
	basePack := run(strings.NewReader(base+"\n"), "pack-objects", "--stdout", "--revs")
	incremental := run(strings.NewReader(head+"\n^"+base+"\n"), "pack-objects", "--stdout", "--revs")
	frame := append([]byte(IncrementalPackV1+base+"\n"), incremental...)
	for _, tc := range []struct {
		name, head, want string
		frame            []byte
		load             bool
	}{
		{"recorded base", head, "", frame, true},
		{"unavailable base", head, "missing fixture base", frame, false},
		{"missing prerequisite objects", head, "publisher-object-pack-rejected", frame, true},
		{"different head", strings.Repeat("a", 40), "publisher-object-head-mismatch", frame, true},
		{"invalid prerequisite", head, "publisher-incremental-pack-header-invalid", append([]byte(IncrementalPackV1+strings.Repeat("z", 40)+"\n"), incremental...), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			err := importPublishingObjects(ctx, dir, bytes.NewReader(tc.frame), tc.head, func(prerequisite string) error {
				if prerequisite != base {
					t.Fatalf("prerequisite = %s, want %s", prerequisite, base)
				}
				if !tc.load {
					return errors.New("missing fixture base")
				}
				if tc.name == "missing prerequisite objects" {
					return nil
				}
				_, err := git(ctx, dir, bytes.NewReader(basePack), "", "index-pack", "--strict", "--stdin")
				return err
			})
			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != tc.want {
				t.Fatalf("import = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPublisherRestoresSuccessivePacks(t *testing.T) {
	ctx := t.Context()
	source := t.TempDir()
	run := func(in io.Reader, args ...string) []byte {
		t.Helper()
		out, err := git(ctx, source, in, "", args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	commit := func(message string) string {
		run(nil, "-c", "user.name=Invented", "-c", "user.email=invented@example.test", "commit", "--allow-empty", "-m", message)
		return strings.TrimSpace(string(run(nil, "rev-parse", "HEAD")))
	}
	run(nil, "init", "--template=", "--object-format=sha1", ".")
	main := commit("main")
	if err := os.WriteFile(filepath.Join(source, "shared.txt"), []byte("invented branch data"), 0600); err != nil {
		t.Fatal(err)
	}
	run(nil, "add", "shared.txt")
	first := commit("unmerged first publication")
	second := commit("second publication")
	packNewObjects := func(head string) []byte {
		baseObjects := run(nil, "rev-list", "--objects", "--no-object-names", first)
		headObjects := run(nil, "rev-list", "--objects", "--no-object-names", head)
		return run(bytes.NewReader(NewPackObjects(headObjects, baseObjects)), "pack-objects", "--stdout")
	}
	next := packNewObjects(second)
	if len(next) < 12 || binary.BigEndian.Uint32(next[8:12]) != 1 {
		t.Fatal("successive pack repeats objects from the first publication")
	}
	prior := run(strings.NewReader(first+"\n"), "pack-objects", "--stdout", "--revs")
	run(nil, "checkout", "--detach", main)
	run(nil, "read-tree", first)
	rebased := commit("same branch objects on a different parent")
	rebasedPack := packNewObjects(rebased)
	if len(rebasedPack) < 12 || binary.BigEndian.Uint32(rebasedPack[8:12]) != 1 {
		t.Fatal("rebased pack repeats stored branch objects")
	}
	build := func(base, finalHead string, payload []byte, cut int) []byte {
		var chain bytes.Buffer
		chain.WriteString(PackChainV1)
		for _, entry := range []struct {
			head string
			pack []byte
		}{
			{first, prior},
			{finalHead, append([]byte(IncrementalPackV1+base+"\n"), payload...)},
		} {
			if err := binary.Write(&chain, binary.BigEndian, uint64(len(entry.pack))); err != nil {
				t.Fatal(err)
			}
			chain.WriteString(entry.head)
			chain.Write(entry.pack)
		}
		return chain.Bytes()[:chain.Len()-cut]
	}
	for _, tc := range []struct {
		name, prereq, last, expected, want string
		payload                            []byte
		cut                                int
	}{
		{"exact chain", first, second, second, "", next, 0},
		{"rebased chain", first, rebased, rebased, "", rebasedPack, 0},
		{"wrong prerequisite", main, second, second, "publisher-pack-chain-prerequisite-mismatch", next, 0},
		{"incomplete last pack", first, second, second, "publisher-object-pack-rejected", next, 1},
		{"different final head", first, first, second, "publisher-pack-chain-invalid", next, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := importPublishingObjects(ctx, t.TempDir(), bytes.NewReader(build(tc.prereq, tc.last, tc.payload, tc.cut)), tc.expected, func(string) error {
				t.Fatal("a chain with a legacy root must restore with its stored dependencies alone")
				return nil
			})
			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != tc.want {
				t.Fatalf("import = %q, want %q", got, tc.want)
			}
		})
	}
}
