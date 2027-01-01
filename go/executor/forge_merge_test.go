package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

type forgeWithPR struct {
	publishingAdapter
	pr pubView
}

func (f forgeWithPR) liveStatus(forgeContext, bool) (pubView, M, error) { return f.pr, nil, nil }

// GitHub enforces nothing on a repository declared without a merge queue: the executor refuses a merge without passed
// checks and review on the expected head, and every merge without the coordinator's positive answer. After the merge call
// only what GitLab's answer shows counts.
func TestMergeAdmissionAndAnswer(t *testing.T) {
	const ci = `{"__typename":"CheckRun","name":"check","workflowName":"CI","status":"COMPLETED","conclusion":"SUCCESS"}`
	const review = `{"__typename":"StatusContext","context":"code-review","state":"SUCCESS"}`
	const checked = `{"ok":true,"mergeScopeChecked":true,"mergeQueuePolicy":"none"}`
	ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: "taskqorg/lead-assistant"}
	for _, c := range []struct{ name, checks, answer, want string }{
		{"passed", ci + "," + review, checked, ""},
		{"failed CI", strings.Replace(ci, "SUCCESS", "FAILURE", 1) + "," + review, checked, "CI / check"},
		{"missing CI", review, checked, "CI / check"},
		{"missing review", ci, checked, "code-review"},
		{"head moved", ci + "," + review, checked, "head changed"},
		{"no coordinator answer", ci + "," + review, `{}`, "preflight unavailable"},
		{"coordinator refuses", ci + "," + review, `{"ok":true,"mergeScopeChecked":false}`, "mergeScopeChecked:false"},
		{"held by a problem", ci + "," + review, `{"ok":true,"mergeScopeChecked":true,"mergeQueuePolicy":"none","problemCode":"P-1"}`, "waiting for P-1"},
	} {
		pr := pubView{Number: 3, State: "OPEN", HeadRefName: "fleet/invented", HeadRefOid: "expected", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", QueueEnabled: new(false),
			GitHub: typedRaw[forgePRView]([]byte(`{"isCrossRepository":false,"statusCheckRollup":[` + c.checks + `]}`))}
		if c.name == "head moved" {
			pr.HeadRefOid = "another"
		}
		ctx := forgeContext{Repo: ref.Slug, Number: 3}
		pr, err := publishingLiveOpen(ctx, forgeWithPR{pr: pr}, "expected")
		if err == nil {
			err = declaredNoQueueAdmission(ctx, ref, pr, "expected")
		}
		if err == nil {
			err = coordinatorAdmission(typedRaw[contract.PublishingHostRecordReply]([]byte(c.answer)), "", true)
		}
		if (err != nil) != (c.want != "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	// GitLab's null for a setting nobody touched is its default, false; a reply without the field confirms nothing.
	for field, want := range map[string]contract.CheckStatus{`{"flag":null}`: contract.CheckStatusOk, `{"flag":false}`: contract.CheckStatusOk,
		`{"flag":true}`: contract.CheckStatusFailed, `{}`: contract.CheckStatusUnknown} {
		var repo struct{ Flag gitLabFlag }
		err := json.Unmarshal([]byte(field), &repo)
		got := forgePipelineReadinessCheck("invented", contract.ForgeMergePermission{Repository: true, RequireGreenPipeline: new(true), AllowSkippedPipeline: repo.Flag.value})
		if err != nil || got.Status != want {
			t.Errorf("skipped pipelines %s: %s, %v; want %s", field, got.Status, err, want)
		}
	}
	for body, want := range map[string]string{
		`{"iid":7,"state":"merged"}`:                                     "MERGED",
		`{"iid":7,"state":"opened","merge_when_pipeline_succeeds":true}`: "OPEN",
		`{"iid":7,"state":"opened"}`:                                     "neither merged",
		`<html>`:                                                         "unreadable",
	} {
		state, err := gitlabMergeAnswer(strings.NewReader(body), 7)
		if err != nil {
			state = err.Error()
		}
		if !strings.Contains(state, want) || (err == nil) != (state == want) {
			t.Errorf("answer %s: %s, want %s", body, state, want)
		}
	}
	// The same moment on GitLab, whose list of merge requests names no pipeline: while it runs, auto-merge is set for exactly
	// this head; once it is green, the merge is immediate; a red one is a refusal, reported as such; a new commit asks nothing.
	second := replyWaitSecond
	replyWaitSecond = time.Millisecond
	t.Cleanup(func() { replyWaitSecond = second })
	head := strings.Repeat("a", 40)
	for _, c := range []struct{ name, read, atMerge, head, want, sent string }{
		{"running", "running", "running", head, "", "merge_when_pipeline_succeeds=true -f sha=" + head},
		{"green meanwhile", "running", "success", head, "", "merge_when_pipeline_succeeds=true -f sha=" + head},
		{"green", "success", "success", head, "", "squash=true -f sha=" + head},
		{"red", "failed", "failed", head, "project-merge-refused: GitLab HTTP 405 (merge state ci_must_pass, pipeline failed)", "squash=true -f sha=" + head},
		{"new commit", "running", "running", strings.Repeat("b", 40), "head changed", ""},
	} {
		dir := t.TempDir()
		journal := filepath.Join(dir, "journal.sqlite")
		mr := `"iid":7,"source_branch":"fleet/invented","target_branch":"main","detailed_merge_status":"ci_must_pass","sha":"` + c.head + `"`
		noErr(t, os.WriteFile(filepath.Join(dir, "glab"), []byte(`#!/bin/sh
answer() { printf 'HTTP/1.1 %s\r\n\r\n%s' "$1" "$2"; }
case "$*" in
  *"/labels?"*) echo '[]' ;;
  *"/merge_requests?"*) echo '[{`+mr+`,"state":"opened"}]' ;;
  *"/merge_requests/7") echo '{`+mr+`,"state":"opened","head_pipeline":{"id":1,"status":"`+c.read+`"}}' ;;
  *"/7/merge "*) echo "$*" >> '`+dir+`/sent'
    case "`+c.atMerge+` $*" in
      "success "*) answer '200 OK' '{"iid":7,"state":"merged"}' ;;
      "running "*merge_when_pipeline_succeeds=true*) answer '200 OK' '{"iid":7,"state":"opened","merge_when_pipeline_succeeds":true}' ;;
      *) answer '405 Method Not Allowed' '{}'; echo 'glab: 405 Method Not Allowed (HTTP 405)' >&2; exit 1 ;;
    esac ;;
  *) exit 1 ;;
esac
`), 0o700))
		write(t, filepath.Join(dir, "glab-cli", "config.yml"), "hosts: {}\n")
		t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
		t.Setenv("FLEET_FORGE_REPOSITORIES", "gitlab.example.test/invented/project")
		out, err := executePublishingAction(forgeContext{Provider: "gitlab", Host: "gitlab.example.test", Repo: "invented/project",
			Remote: "https://gitlab.example.test/invented/project.git", Repositories: "gitlab.example.test/invented/project",
			CredentialHome: dir, Store: dir, GlabStore: filepath.Join(dir, "glab-cli"), Workdir: dir, Branch: "fleet/invented", Base: "main",
			AutoMerge: true, MergeMethod: "squash", SkipWorktreeHead: true, HostId: "host", CommandId: "command", ProjectId: "invented",
			Journal: journal, ReportPublishing: true,
			checkPublishingScope: func(contract.PublishingHostRecord) (contract.PublishingHostRecordReply, error) {
				return contract.PublishingHostRecordReply{Ok: true, MergeScopeChecked: new(true)}, nil
			}}, "request_merge", publishingArgs{RequestId: new("same"), ExpectedHeadSha: new(head)})
		if (err != nil) != (c.want != "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
		if err == nil && out["autoMergeEnabled"] != (c.atMerge == "running") {
			t.Errorf("%s: answered %s", c.name, enc(out))
		}
		sent, _ := os.ReadFile(filepath.Join(dir, "sent"))
		if !strings.HasSuffix(strings.TrimSpace(string(sent)), c.sent) || (len(sent) == 0) != (c.sent == "") {
			t.Errorf("%s: sent %q, want %q", c.name, sent, c.sent)
		}
		if strings.HasPrefix(c.want, contract.PublishingMergeRefused) {
			db, err := openJournal(journal)
			noErr(t, err)
			var receipt string
			noErr(t, db.QueryRow("SELECT json_extract(body,'$.error') FROM outbox WHERE json_extract(body,'$.action')='request_merge' AND json_extract(body,'$.headSha')=?", head).Scan(&receipt))
			db.Close()
			if !strings.Contains(receipt, c.want) {
				t.Errorf("%s: the coordinator hears %q", c.name, receipt)
			}
		}
	}
	// One passage of a live description changes; a person's note beside it stays, and the same request again succeeds without a write.
	dir := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(dir, "glab"), []byte(`#!/bin/sh
for last; do :; done
case "$*" in
  *"/labels?"*) echo '[]'; exit ;;
  *"/merge_requests/7 --method PUT -f description="*) echo "${last#description=}" > '`+dir+`/text'; echo >> '`+dir+`/writes' ;;
esac
echo '{"iid":7,"source_branch":"fleet/invented","target_branch":"main","sha":"`+head+`","state":"opened","description":"'"$(cat '`+dir+`/text')"'"}'
`), 0o700))
	write(t, filepath.Join(dir, "text"), "an old claim, a human note")
	write(t, filepath.Join(dir, "glab-cli", "config.yml"), "hosts: {}\n")
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for range 2 {
		_, err := publishingCall("publish_draft", M{"title": "unused", "body": "the measured result", "replaces": "an old claim"},
			forgeContext{Provider: "gitlab", Host: "gitlab.example.test", Repo: "invented/project", Number: 7,
				Remote: "https://gitlab.example.test/invented/project.git", Repositories: "gitlab.example.test/invented/project",
				CredentialHome: dir, Store: dir, GlabStore: filepath.Join(dir, "glab-cli"), Workdir: dir, Branch: "fleet/invented", Base: "main",
				MergeMethod: "squash", SkipWorktreeHead: true})
		text, _ := os.ReadFile(filepath.Join(dir, "text"))
		writes, _ := os.ReadFile(filepath.Join(dir, "writes"))
		if err != nil || len(writes) != 1 || string(text) != "the measured result, a human note\n" {
			t.Errorf("a corrected description: %v after %d writes; it reads %q", err, len(writes), text)
		}
	}
}
