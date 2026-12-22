package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// The managed route must keep the exact head, CI, review and permission fences
// when the declared Lead Assistant target cannot read GitHub branch rules.
func TestGitHubDeclaredNoQueueMerge(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("FLEET_FORGE_CONFIG_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "hosts.yml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	const head = "8e2b58389701d06726bd716f568a0cef73d5476f"
	const ci = `{"__typename":"CheckRun","name":"check","workflowName":"CI","status":"COMPLETED","conclusion":"SUCCESS"}`
	const review = `{"__typename":"StatusContext","context":"code-review","state":"SUCCESS"}`
	for _, tc := range []struct {
		name, project, checks, rules, rulesFail, merge, wantError    string
		oldCoordinator, denyWrite, stale, queueEnabled, queueUnknown bool
	}{
		{name: "declared", project: "lead-assistant", checks: ci + "," + review, merge: "mergePullRequest"},
		{name: "unknown policy", project: "another-project", checks: ci + "," + review, wantError: "merge queue policy unavailable"},
		{name: "ordinary 403 on branch rules", project: "another-project", checks: ci + "," + review, rulesFail: "Resource not accessible by integration", wantError: "merge queue policy unavailable"},
		// An undeclared private repository on a plan without rulesets stays fail-closed: nothing else would enforce CI.
		{name: "undeclared plan without rulesets", project: "another-project", checks: ci + "," + review, rulesFail: "Upgrade to GitHub Pro or make this repository public to enable this feature.", wantError: "merge queue policy unavailable"},
		{name: "queue", project: "another-project", checks: ci + "," + review, rules: `[{"type":"merge_queue"}]`, merge: "enqueuePullRequest"},
		{name: "declaration contradicted by GitHub", project: "lead-assistant", checks: ci + "," + review, queueEnabled: true, wantError: "has not confirmed the declared no-queue policy"},
		{name: "queue unreadable", project: "lead-assistant", checks: ci + "," + review, queueUnknown: true, wantError: "has not confirmed the declared no-queue policy"},
		{name: "failed CI", project: "lead-assistant", checks: strings.Replace(ci, "SUCCESS", "FAILURE", 1) + "," + review, wantError: "CI / check"},
		{name: "missing CI", project: "lead-assistant", checks: review, wantError: "CI / check"},
		{name: "missing review", project: "lead-assistant", checks: ci, wantError: "code-review"},
		{name: "unknown permission", project: "lead-assistant", checks: ci + "," + review, denyWrite: true, wantError: "forge-repository-push-unready"},
		{name: "coordinator without declaration", project: "lead-assistant", checks: ci + "," + review, oldCoordinator: true, wantError: "no-queue admission unavailable"},
		{name: "head moved", project: "lead-assistant", checks: ci + "," + review, stale: true, wantError: "head changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const repo = "taskqorg/lead-assistant"
			ctx := forgeContext{
				Provider: "github", Host: "github.com", Repo: repo, Repositories: repo,
				Base: "main", Branch: "fleet/invented", Number: 3, AutoMerge: true, MergeMethod: "squash",
				HostId: "fixture-host", ProjectId: tc.project, CommandId: "fixture-command", ExecutionId: "fixture-execution",
				Store: dir, Home: dir, CredentialHome: dir, Journal: t.TempDir(), SkipWorktreeHead: true,
			}
			admission := `{"ok":true,"mergeScopeChecked":true}`
			if !tc.oldCoordinator && tc.project == "lead-assistant" {
				admission = `{"ok":true,"mergeScopeChecked":true,"mergeQueuePolicy":"none"}`
			}
			ctx.checkMergePermission = func(rec contract.PublishingHostRecord) (contract.PublishingHostRecordReply, error) {
				if rec.HeadSha != head || rec.Repo != repo || rec.Branch != ctx.Branch || rec.Number != ctx.Number {
					t.Fatalf("unbound admission: %+v", rec)
				}
				return typedRaw[contract.PublishingHostRecordReply]([]byte(admission)), nil
			}
			push := `"push":true`
			if tc.denyWrite {
				push = ""
			}
			providerHead := head
			if tc.stale {
				providerHead = strings.Repeat("b", 40)
			}
			queue := "false"
			if tc.queueEnabled {
				queue = "true"
			}
			if tc.queueUnknown {
				queue = "null"
			}
			rules := "echo 'gh: HTTP 403' >&2; exit 1"
			if tc.rules != "" {
				rules = "echo '" + tc.rules + "'"
			}
			if tc.rulesFail != "" {
				rules = `echo '{"message":"` + tc.rulesFail + `","status":"403"}'; echo 'gh: ` + tc.rulesFail + ` (HTTP 403)' >&2; exit 1`
			}
			mutated := filepath.Join(ctx.Journal, "mutation")
			rulesRead := filepath.Join(ctx.Journal, "rules")
			script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  "pr view "*) echo '{"id":"PR_fixture","number":3,"state":"OPEN","baseRefName":"main","headRefName":"fleet/invented","headRefOid":"%s","isCrossRepository":false,"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","statusCheckRollup":[%s]}' ;;
  *"query=mutation"*)
    printf '%%s' "$*" > %q
    echo '{"data":{"%s":{"pullRequest":{"state":"MERGED","headRefOid":"%s"}}}}' ;;
  *"/rules/branches/main") : > %q; %s ;;
  *"repos/%s") echo '{"full_name":"%s","permissions":{%s}}' ;;
  *" user") echo '{"login":"invented-bot"}' ;;
  *" graphql "*) echo '{"data":{"repository":{"pullRequest":{"id":"PR_fixture","headRefOid":"%s","baseRefName":"main","isMergeQueueEnabled":%s}}}}' ;;
  *) exit 2 ;;
esac
`, providerHead, tc.checks, mutated, tc.merge, head, rulesRead, rules, repo, repo, push, head, queue)
			if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			result, err := executePublishingAction(ctx, "request_merge", publishingArgs{ExpectedHeadSha: new(head)})
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("expected %q, got %+v, %v", tc.wantError, result, err)
				}
				if _, err := os.Stat(mutated); !os.IsNotExist(err) {
					t.Fatalf("refusal reached a merge mutation: %v", err)
				}
			} else {
				args, readErr := os.ReadFile(mutated)
				if err != nil || readErr != nil || result["headSha"] != head || !strings.Contains(string(args), tc.merge) ||
					!strings.Contains(string(args), "expectedHeadOid:$head") || !strings.Contains(string(args), "head="+head) {
					t.Fatalf("wrong exact-head mutation: %+v, %v, %s, %v", result, err, args, readErr)
				}
				if tc.project == "lead-assistant" && (result["state"] != "MERGED" || result["autoMergeEnabled"] != false ||
					!strings.Contains(string(args), "method=SQUASH")) {
					t.Fatalf("wrong direct merge receipt: %+v, %s", result, args)
				}
			}
			if tc.project == "lead-assistant" {
				if _, err := os.Stat(rulesRead); !os.IsNotExist(err) {
					t.Fatalf("declared route read REST branch rules: %v", err)
				}
			}
		})
	}
}

// Exercise the native worker's journal and outbox with invented forge and coordinator replies.
func TestLegacyGitLabAutoMergeReceivesAdmission(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("FLEET_FORGE_CONFIG_DIR", dir)
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const glab = `#!/bin/sh
case "$*" in
  *"/labels?include_ancestor_groups=false&search=merge-queue") echo '[]' ;;
  *"/merge_requests/7/merge"*)
    case "$*" in
      *"--method PUT"*"sha=` + head + `") echo '{"iid":7,"state":"merged"}' ;;
      *) exit 2 ;;
    esac ;;
  *"/merge_requests/7")
    echo '{"iid":7,"state":"opened","target_branch":"main","source_branch":"fleet/invented","sha":"` + head + `","head_pipeline":{"status":"success","sha":"` + head + `"}}' ;;
  *"/statuses")
    echo '[{"name":"code-review","status":"success","sha":"` + head + `"}]' ;;
  *) exit 2 ;;
esac
`
	for name, body := range map[string]string{"glab": glab, "config.yml": ""} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, problemCode, wantError string
		checked                      bool
	}{
		{name: "admitted", checked: true},
		{name: "held", checked: true, problemCode: "P-1", wantError: "merge is waiting for P-1"},
		{name: "unconfirmed", wantError: "coordinator answered mergeScopeChecked:false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetRetryRows(t)
			db := journal(t)
			defer db.Close()
			ctx := forgeContext{
				Provider: "gitlab", Host: "gitlab.example.test", Repo: "invented/project",
				Repositories: "gitlab.example.test/invented/project",
				Base:         "main", Branch: "fleet/invented", Number: 7, AutoMerge: true, MergeMethod: "squash",
				HostId: "fixture-host", ProjectId: "fixture-project", CommandId: "fixture-command", ExecutionId: "fixture-execution",
				Store: dir, Home: dir, CredentialHome: dir, Journal: filepath.Join(journalDir(db), "journal.sqlite"),
				SkipWorktreeHead: true, ReportPublishing: true,
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var rec contract.PublishingHostRecord
				decoder := json.NewDecoder(r.Body)
				decoder.DisallowUnknownFields()
				if r.URL.Path != contract.RoutePublishingRecord.Path || decoder.Decode(&rec) != nil ||
					str0(rec.Action) != contract.ForgeMergeScopeCheck || rec.HeadSha != head ||
					rec.Branch != ctx.Branch || str0(rec.BaseBranch) != ctx.Base || rec.Number != ctx.Number {
					t.Errorf("unexpected admission request: %+v", rec)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(contract.PublishingHostRecordReply{
					Ok: true, MergeScopeChecked: new(tc.checked), ProblemCode: optStr(tc.problemCode),
				})
			}))
			defer srv.Close()
			type result struct {
				value M
				err   error
			}
			done := make(chan result, 1)
			go func() {
				v, err := executePublishingAction(ctx, "request_merge", publishingArgs{ExpectedHeadSha: new(head)})
				done <- result{v, err}
			}()
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			deadline := time.After(5 * time.Second)
			for count(db, "outbox") == 0 {
				select {
				case r := <-done:
					t.Fatalf("merge ended before asking for admission: %v", r.err)
				case <-deadline:
					t.Fatal("executor did not journal merge admission")
				case <-ticker.C:
				}
			}
			if err := flush(db, srv.URL, "invented-token", ctx.HostId); err != nil {
				t.Fatal(err)
			}
			got := <-done
			if tc.wantError != "" {
				if got.err == nil || !strings.Contains(got.err.Error(), tc.wantError) {
					t.Fatalf("merge did not stop at preflight: %+v, %v", got.value, got.err)
				}
			} else if got.err != nil || got.value["requested"] != true || got.value["headSha"] != head {
				t.Fatalf("admitted GitLab merge did not reach the provider: %+v, %v", got.value, got.err)
			}
		})
	}
}

// The old preflight can leave after the scan while its lane is still waiting to
// load bodies. A replacement with the same SQLite rowid belongs to a new scan.
func TestMergePreflightReplacementBeforeBodyLoad(t *testing.T) {
	for _, tc := range []struct{ name, route string }{
		{"different endpoint", contract.RouteReceipts.Path},
		{"same endpoint different execution", contract.RoutePublishingRecord.Path},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetRetryRows(t)
			db := journal(t)
			defer db.Close()
			const prefix = "pub:fixture:merge-scope:test"
			const old = `{"agentToolKey":"pub:fixture:merge-scope:test:old","executionId":"old-execution","action":"merge_scope_check"}`
			const replacement = `{"agentToolKey":"pub:fixture:merge-scope:test:new","executionId":"different-execution","action":"merge_scope_check"}`
			if err := journalOnce(db, prefix+":old", old, contract.RoutePublishingRecord.Path, ""); err != nil {
				t.Fatal(err)
			}
			var claimed []outboxRow
			if err := scanOutbox(db, func(row outboxRow) { claimed = append(claimed, row) }); err != nil {
				t.Fatal(err)
			}
			if len(claimed) != 1 {
				t.Fatalf("claimed %d rows, want one", len(claimed))
			}
			if err := dropMergeScopeAcks(db, prefix, contract.PublishingHostRecord{CommandId: new("fixture")}); err != nil {
				t.Fatal(err)
			}
			if err := journalOnce(db, prefix+":new", replacement, tc.route, ""); err != nil {
				t.Fatal(err)
			}
			var id int64
			if err := db.QueryRow("SELECT rowid FROM outbox").Scan(&id); err != nil || id != claimed[0].n {
				t.Fatalf("replacement did not reuse claimed rowid: %d, %v", id, err)
			}
			sent := make(chan string, 2)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent <- r.URL.Path
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			defer srv.Close()
			pass := outboxPass{db: db, url: srv.URL, token: "invented-token", host: "fixture-host", routes: map[string]bool{}}
			if err := pass.lane(claimed); err != nil {
				t.Fatal(err)
			}
			select {
			case path := <-sent:
				t.Fatalf("stale lane sent the replacement via %q instead of yielding", path)
			default:
			}
			if err := flush(db, srv.URL, "invented-token", "fixture-host"); err != nil {
				t.Fatal(err)
			}
			select {
			case path := <-sent:
				if path != tc.route {
					t.Fatalf("fresh lane sent to %q, want %q", path, tc.route)
				}
			default:
				t.Fatal("fresh lane did not send the replacement")
			}
			if n := count(db, "outbox"); n != 0 {
				t.Fatalf("replacement remained in outbox after acknowledgement: %d", n)
			}
		})
	}
}

// SQLite reuses a row id: the late answer to a deleted row must not delete or fail the receipt that took its id.
func TestMergePreflightLateAnswerKeepsReplacementRow(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			resetRetryRows(t)
			db := journal(t)
			defer db.Close()
			insert := func(key string) (id int64, body string) {
				body = `{"agentToolKey":"` + key + `","action":"merge_scope_check"}`
				r, err := db.Exec("INSERT INTO outbox(route,body) VALUES(?,?)", contract.RoutePublishingRecord.Path, body)
				noErr(t, err)
				id, err = r.LastInsertId()
				noErr(t, err)
				return id, body
			}
			oldID, _ := insert("old")
			started, release := make(chan struct{}), make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(started)
				<-release
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				json.NewEncoder(w).Encode(contract.PublishingHostRecordReply{Ok: true, MergeScopeChecked: new(true)})
			}))
			defer srv.Close()
			done := make(chan error, 1)
			go func() { done <- flush(db, srv.URL, "invented-token", "fixture-host") }()
			<-started
			_, err := db.Exec("DELETE FROM outbox WHERE rowid=?", oldID)
			noErr(t, err)
			newID, want := insert("new")
			if newID != oldID {
				t.Fatalf("fixture did not reuse rowid: %d != %d", newID, oldID)
			}
			close(release)
			noErr(t, <-done)
			var body string
			var attempts int
			if err := db.QueryRow("SELECT body,attempts FROM outbox WHERE rowid=?", newID).Scan(&body, &attempts); err != nil || body != want || attempts != 0 {
				t.Fatalf("replacement lost or failed: %q attempts=%d err=%v", body, attempts, err)
			}
		})
	}
}
