package main

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// The writer of an open managed change was lost (unknown:abandoned). Host-loss recovery and problem_recover retry
// refuse while that delivery is pending, so the delivery poll is the only route to the next turn
// (task-lifecycle.md, lost writer with a pending delivery). Production 2026-12-14: T-FLT-1007 stopped on
// "Fleet could not continue the conversation that owns the published branch" with an unpublished commit in
// the lost writer's worktree.
func TestDeliveryRecoveryContinuesLostWriter(t *testing.T) {
	e := openTestCoordinator(t, false)
	const closed = "abandoned: reconciled (process_closed_host_missing): process closed and its host reports no active execution or queued terminal receipt"
	for _, tc := range []struct {
		name, slug     string
		runError       string
		hostPolling    bool
		pendingPublish bool
		closeEvent     bool // a retained process.closed event; the process_closed_ errors imply it
		want           int  // admitted turns
		rung           deliveryRecoveryRung
		problem        deliveryRecoveryCode
		reason         string // part of the Problem text
	}{
		{name: "host polling: the same conversation continues", slug: "polling", runError: closed, hostPolling: true,
			want: 1, rung: deliverySameSession},
		{name: "host not polling: the ladder starts at the other-host rung", slug: "offline", runError: closed,
			problem: deliveryRoute, reason: "no remaining eligible recovery route"},
		{name: "failed terminal receipt with a recorded close continues", slug: "outbox", hostPolling: true, closeEvent: true,
			runError: "abandoned: reconciled (outbox_failed_receipt): host terminal receipt failed delivery",
			want:     1, rung: deliverySameSession},
		{name: "unconfirmed publishing action keeps custody with duty", slug: "publishing", runError: closed, hostPolling: true,
			pendingPublish: true, problem: deliveryCustody, reason: "publishing action of the lost run has no confirmed forge result"},
		{name: "no recorded process close keeps custody", slug: "open-process", hostPolling: true,
			runError: "abandoned: reconciled (unconfirmed_expired): unconfirmed for too long",
			problem:  deliveryCustody, reason: "could not continue the conversation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project, repo, host := "invented-lost-writer-"+tc.slug, "invented/lost-writer-"+tc.slug, "invented-host-"+tc.slug
			e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
				"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
					"repos":     []doc{{"remote": "https://github.com/" + repo + ".git", "defaultBranch": "release"}},
					"execution": doc{"forge": true}, "integration": doc{"mode": "pr"}},
				"contextFiles": []doc{{"path": "rules.md", "text": "Invented delivery fixture."}},
			}}, e.ownerHeaders(), &doc{})
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "succeeded")
			lifecycleSQL(t, e, "UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting recovery' WHERE id=$1", id, project)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2,payload='{"access":"write","branch":true,"agentConfig":{"id":"coding-worker"}}' WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,host_id=$3,state='failed',observation='unconfirmed',problem='unknown:abandoned',
				ended_at=now()-interval '1 minute',data=jsonb_build_object('error',$4::text,'stopDetail','abandoned') WHERE id=$1`,
				run, project, host, tc.runError)
			if tc.closeEvent || strings.Contains(tc.runError, "process_closed_") {
				lifecycleSQL(t, e, `INSERT INTO event (id,execution_id,event_seq,type,payload) VALUES('event:'||$1::text||':close-1',$1,1,'process.closed','{}')`, run)
			}
			if tc.hostPolling {
				lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES($1,now(),'{"capabilities":["steer"]}')`, host)
			}
			head, branch := strings.Repeat("b", 40), "fleet/"+sid
			url := "https://github.com/" + repo + "/pull/42"
			ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: repo}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				if err := audit(q, "publishing:"+repo, "publish_draft", nil, contract.PublishingHostRecord{
					ProjectId: ptr(project), SourceExecutionId: &run, Number: 42, State: "OPEN", IsDraft: true,
					Provider: ref.Provider, Host: ref.Host, Repo: repo, HeadSha: head, Branch: branch, BaseBranch: ptr("release"),
				}, auditExtra{ProjectID: ptr(project)}); err != nil {
					return err
				}
				// The host-loss pass left its duty Problem: retry is refused while the delivery is pending.
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				if err := taskRecoveryProblem(q, task, run, sid, "Host loss: The task's delivery is still pending", "abandoned"); err != nil {
					return err
				}
				if tc.pendingPublish {
					return audit(q, "execution:"+run, "publishing_intent", nil, doc{"action": "publish_draft", "commandId": newID(),
						"authorizationKey": "invented", "requestId": "invented", "branch": branch, "head": head}, auditExtra{ProjectID: ptr(project)})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			read := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
				number, _ := strconv.ParseInt(args["number"], 10, 64)
				if projectID != project || tool != "pull_get" || number != 42 {
					t.Fatalf("unexpected forge read %s/%s: %v", projectID, tool, args)
				}
				pr := ghPull{Number: number, Draft: true, State: "open", URL: url}
				pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, branch, repo, "release"
				*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
				return jsonBytes(pr), nil
			}
			for range 2 {
				deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
			}
			var admissions, rung int
			var lost, code, text, input string
			var lossOpen bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
				(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='delivery-recovery-admission'),
				coalesce((SELECT (value->>'rung')::int FROM audit_log WHERE target='task:'||$1 AND field='delivery-recovery-admission' LIMIT 1),-1),
				coalesce((SELECT value->>'lostWriter' FROM audit_log WHERE target='task:'||$1 AND field='delivery-recovery-admission' LIMIT 1),''),
				coalesce((SELECT data->>'code' FROM problem WHERE cause=$2 AND state='open'),''),
				coalesce((SELECT text FROM problem WHERE cause=$2 AND state='open'),''),
				EXISTS (SELECT 1 FROM problem WHERE cause=$3 AND state='open'),
				coalesce((SELECT string_agg(text,' ') FROM message WHERE session_id=$4),'')`,
				id, taskRecoveryCause(id, deliveryRecoveryCause), taskRecoveryCause(id, "abandoned"), sid).
				Scan(&admissions, &rung, &lost, &code, &text, &lossOpen, &input); err != nil {
				t.Fatal(err)
			}
			if admissions != tc.want || code != string(tc.problem) || !strings.Contains(text, tc.reason) {
				t.Fatalf("admissions = %d, problem = %q (%s), want %d and %q containing %q", admissions, code, text, tc.want, tc.problem, tc.reason)
			}
			if tc.want == 0 {
				if !lossOpen {
					t.Fatal("the host-loss Problem closed although no turn was admitted")
				}
				return
			}
			if rung != int(tc.rung) || lost != run {
				t.Fatalf("admission rung = %d, lostWriter = %q, want %d and the lost run %s", rung, lost, tc.rung, run)
			}
			if lossOpen {
				t.Fatal("the host-loss Problem stayed open after its continuation was admitted")
			}
			if !strings.Contains(input, "Fleet lost the previous run of this conversation") {
				t.Fatalf("the admitted turn is not told about the loss: %s", input)
			}
		})
	}
}
