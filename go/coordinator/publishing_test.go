package main

import (
	"strings"
	"testing"

	"fleet/contract"
)

func TestHostProjectPublishingMissingReason(t *testing.T) {
	settings := runSettings{
		Repos: []projectRepo{{
			ID:     "cs",
			Remote: "git@gitlab.ufobe.com:gradus/cs.git",
			Forge:  "gitlab",
			Host:   "gitlab.ufobe.com",
		}},
	}
	code, got, _ := hostProjectPublishingRefusal(nil, settings, "windows", false, "")
	if code != RefusalHostForge {
		t.Fatalf("got %q, want host_forge", code)
	}
	if !strings.HasPrefix(got, "project forge connection unavailable on windows: ") {
		t.Fatalf("unexpected prefix: %q", got)
	}
	if !strings.Contains(got, "FLEET_FORGE_CONFIG_DIR/glab/config.yml") {
		t.Fatalf("expected glab config path in %q", got)
	}
	if !strings.Contains(got, "gitlab.ufobe.com/gradus/cs") {
		t.Fatalf("expected repo slug in %q", got)
	}

	caps := []string{contract.PublishingHostCapability("gitlab", "gitlab.ufobe.com", "gradus/cs")}
	if code, got, _ := hostProjectPublishingRefusal(caps, settings, "windows", false, ""); code != "" || got != "" {
		t.Fatalf("expected empty reason when capability present, got %q", got)
	}
}

// A green provider status alone cannot admit an exact head, and a recorded
// owner veto must still stop it after its independent Fleet review is recorded.
func TestDeclaredNoQueueMergeAdmission(t *testing.T) {
	env := openTestCoordinator(t, false)
	const project, repo, branch = "lead-assistant", "taskqorg/lead-assistant", "fleet/invented"
	head, stale := strings.Repeat("a", 40), strings.Repeat("b", 40)
	if err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		payload := contract.PublishingCommandPayload{
			Action: "request_merge", ProjectId: project, RequestId: "invented-request", Provider: "github",
			Host: "github.com", Repo: repo, BaseBranch: "main", Number: ptr(int64(3)), ExpectedHeadSha: &head,
		}
		cmd := agentCommand{ID: "invented-command", ProjectID: project, Kind: string(contract.CommandKindPublishing)}
		record := contract.PublishingHostRecord{
			ProjectId: ptr(project), Action: ptr(contract.ForgeMergeScopeCheck), RequestId: ptr("invented-request"),
			Provider: "github", Host: "github.com", Repo: repo, BaseBranch: ptr("main"), Number: 3,
			Branch: branch, HeadSha: head, Result: jsonBytes(doc{"mergeQueuePolicy": "none"}),
		}
		review := func(sha string, independent bool) {
			t.Helper()
			err := audit(q, "forge:"+repo+":"+sha, "code-review", nil, doc{
				"headSha": sha, "branch": branch, "host": "github.com", "provider": "github", "independent": independent,
			}, auditExtra{ProjectID: ptr(project)})
			if err != nil {
				t.Fatal(err)
			}
		}
		admit := func(refusal string) {
			t.Helper()
			cmd.Payload = jsonBytes(payload)
			_, err := recordLegacyMergePermission(q, &record, cmd, "")
			if refusal == "" && err != nil || refusal != "" && (err == nil || !strings.Contains(err.Error(), refusal)) {
				t.Fatalf("merge admission error = %v, want %q", err, refusal)
			}
		}
		review(stale, true)
		review(head, false)
		admit("recorded independent review of the exact head")
		review(head, true)
		record.Result = nil
		admit("does not support the project's declared no-queue merge policy")
		record.Result = jsonBytes(doc{"mergeQueuePolicy": "none"})
		veto := func() int64 {
			t.Helper()
			if err := audit(q, "publishing:"+repo, "merge_veto", nil, doc{"number": 3, "branch": branch}, auditExtra{ProjectID: ptr(project)}); err != nil {
				t.Fatal(err)
			}
			seq, err := publishingVetoSequence(q, project, repo, "3", branch)
			if err != nil || seq == 0 {
				t.Fatalf("veto sequence = %d, %v", seq, err)
			}
			return seq
		}
		first := veto()
		admit("on hold after a merge veto")
		for _, tc := range []struct {
			head *string
			want string
		}{
			{nil, "on hold after a merge veto"},
			{&stale, "does not match the dispatched operation"},
		} {
			payload.ExpectedHeadSha, payload.OperatorVetoSeq = tc.head, &first
			admit(tc.want)
		}
		newer := veto()
		payload.ExpectedHeadSha = &head
		admit("on hold after a merge veto")
		payload.OperatorVetoSeq = &newer
		admit("")
		payload.OperatorVetoSeq = nil
		admit("on hold after a merge veto")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
