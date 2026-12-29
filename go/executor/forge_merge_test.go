package main

import (
	"encoding/json"
	"strings"
	"testing"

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
}
