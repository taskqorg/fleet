package main

import (
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
)

// bindReviewRecovery binds a review recovery to the writer's canonical keyed branch (publicationExecutionBranch of the
// caller) and its bundle to the same workspace. Characterization before the branch owner moves (family F1): every
// refusal below stops before the provider is called.
func TestReviewRecoveryBranchBinding(t *testing.T) {
	env := openTestCoordinator(t, false)
	const key = "invented-recovery-workspace"
	task, session, source := appBranchFixture(t, env, key)
	keyed, keyless := "fleet/"+contract.WorkspaceSession(session, key), "fleet/"+session
	other, bundle := newID(), newID()
	head, lease := strings.Repeat("a", 40), strings.Repeat("b", 40)
	bind := func(branch string) error {
		return env.app.store.Write(env.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			q.agentRunProject, q.agent = "fleet", "execution:"+source
			_, err := bindReviewRecovery(q, &contract.SessionStartRequest{ReviewBranch: &branch, CallerExecutionId: ptr(source),
				ReviewRecovery: &contract.ReviewRecoveryRequest{Number: 42, ExpectedRemoteHeadSha: lease, BundleArtifactId: bundle}},
				"fleet", task, head)
			return err
		})
	}
	expect := func(branch, want string) {
		t.Helper()
		if err := bind(branch); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v, want %q", branch, err, want)
		}
	}
	// The key-less name and a foreign prefix are not the writer's branch.
	expect(keyless, "branch differs from the current grant")
	expect("custom/"+contract.WorkspaceSession(session, key), "branch differs from the current grant")
	// The canonical name passes the branch binding and stops at the missing publication receipt.
	expect(keyed, "existing published PR and branch")

	// With the receipt, a bundle stored by an execution of the same session in another workspace is refused.
	if err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := audit(q, "publishing:"+projectpublisher.Repo, "publish_draft", nil, contract.PublishingHostRecord{
			ExecutionId: &source, SourceExecutionId: &source, ProjectId: ptr("fleet"), Provider: "github",
			Host: projectpublisher.Host, Repo: projectpublisher.Repo, Branch: keyed, BaseBranch: ptr("main"), Number: 42,
			State: "OPEN", HeadSha: lease,
		}, auditExtra{ProjectID: ptr("fleet")}); err != nil {
			return err
		}
		if err := executionWrite(q, &agentExecution{ID: other, SessionID: session, ProjectID: "fleet", TaskID: task, HostID: ptr("invented-remote"),
			State: "succeeded", DirectedBy: testOwnerEmail, Dispatch: &agentDispatch{ProjectID: ptr("fleet"), WorkspaceKey: ptr(key + "-other")}}); err != nil {
			return err
		}
		return q.db().ArtInsert(q.ctx(), db.ArtInsertParams{ID: bundle, ProjectID: ptr("fleet"), Scope: "prod",
			ContentHash: strings.Repeat("c", 64), Size: 17, MediaType: reviewBundleMediaType, Name: "review.bundle",
			ExecutionID: &other, TaskID: &task, Role: "original", State: "stored"})
	}); err != nil {
		t.Fatal(err)
	}
	expect(keyless, "branch differs from the current grant")
	expect(keyed, "must come from the owning managed workspace")
}
