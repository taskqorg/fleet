package main

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestInstalledCheckPreservesPublisherOriginal(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	const check = "Observe the exact installed change"
	for _, name := range []string{
		"automatic", "human", "task artifact rule", "admitted retry", "earlier overlap", "required verifier original",
		"optional followup artifacts", "different head", "different review head", "later different head",
		"unrelated session", "unrelated intervening turn", "unrelated turn with verifier original", "unrelated original", "unadmitted check",
		"closure wake reportless", "closure wake with report", "failed report then wake", "failed report then wake with originals",
		"wake with own original", "publisher owing none", "failure then unadmitted check claim", "wake with two originals one purged", "wake with only original purged", "cancelled check then same key claim", "wake after purged verifier original", "wake after purged one of two verifier originals", "unrelated session wake",
		"cancelled admission then verified retry", "failed admission then verified retry", "failed check then same key claim",
		"failed check then reportless admitted turn", "purged publisher then verifier log and wake",
		"wrong key", "late check", "missing original", "missing publisher with verifier original", "deleted original",
		"unrelated turn with deleted publisher original", "duplicate publication after unrelated turn", "refused check artifact", "rejected publisher",
	} {
		t.Run(name, func(t *testing.T) {
			task, session, other, publisher, followup, verifier, artifact := newID(), newID(), newID(), newID(), newID(), newID(), newID()
			now := time.Now().UTC().Truncate(time.Second)
			merged := now.Add(-10 * time.Minute)
			pr := installedRecoveryTestPR(session, merged)
			published := merged.Add(-15 * time.Second)
			key := deliveryCheckKey(task, check, pr)
			req := doc{"liveCheck": check, "visualImpact": "nonvisual"}
			if name == "human" {
				req["acceptance"] = "human"
			}
			if name == "task artifact rule" || name == "optional followup artifacts" {
				req["artifacts"] = []string{"proof.*"}
			}
			sql := func(query string, args ...any) { lifecycleSQL(t, e, query, args...) }
			sql(`INSERT INTO task(id,title,project_id,state,wait_reason,directed_by,result_destination,completion_requirements)
				VALUES($1,'Invented split delivery',$2,'waiting',$3,$4,'Merged Fleet pull request and retained verification on the task',$5)`,
				task, project, awaitingResult, testOwnerEmail, jsonBytes(req))
			sql(`INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$3,$4,$5),($2,$3,$4,$5)`,
				session, other, task, project, testOwnerEmail)
			addRun := func(id, sid string, start, end time.Time, data doc) {
				sql(`INSERT INTO execution(id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
					VALUES($1,'agent_run',$2,$3,$4,'succeeded','confirmed',$5,$6,$7,$8)`,
					id, task, sid, project, testOwnerEmail, start, end, jsonBytes(data))
			}
			work := doc{"report": doc{"outcome": "succeeded"}}
			originalOwner := publisher
			deletedOriginal := name == "deleted original" || name == "unrelated turn with deleted publisher original" ||
				name == "purged publisher then verifier log and wake"
			if name == "unrelated original" {
				originalOwner = followup
			} else if !deletedOriginal && name != "publisher owing none" {
				work["requiredArtifacts"] = []string{"proof.txt"}
			}
			addRun(publisher, session, merged.Add(-time.Minute), merged, work)
			if name == "earlier overlap" {
				addRun(newID(), other, merged.Add(-55*time.Second), merged.Add(-30*time.Second), doc{})
			}
			followupSession, verifierSession, reportKey := session, session, key
			if name == "unrelated intervening turn" || name == "unrelated turn with verifier original" ||
				name == "unrelated turn with deleted publisher original" || name == "duplicate publication after unrelated turn" {
				followupSession = other
			}
			if name == "unrelated session" {
				verifierSession = other
			}
			if name == "wrong key" {
				reportKey = strings.Repeat("c", 64)
			}
			followupData := doc{}
			if name == "optional followup artifacts" {
				followupData["refusedArtifacts"] = []doc{{"name": "extra-debug.txt", "error": "fixture refusal"}}
			}
			addRun(followup, followupSession, merged.Add(time.Second), merged.Add(30*time.Second), followupData)
			saveArtifact := func(id, run, filename string, required bool) {
				sql(`INSERT INTO artifact(id,scope,project_id,task_id,execution_id,name,media_type,content_hash,size,state,role,required)
					VALUES($1,'prod',$2,$3,$4,$5,'text/plain',$6,12,'stored','original',$7)`,
					id, project, task, run, filename, strings.Repeat("a", 64), required)
			}
			if name == "optional followup artifacts" {
				saveArtifact(newID(), followup, "debug.txt", false)
			}
			attempt := 1
			if name == "admitted retry" || name == "cancelled admission then verified retry" || name == "failed admission then verified retry" {
				prior := newID()
				priorReport := doc{"outcome": "failed", "liveCheck": key, "liveCheckGap": "unavailable_evidence"}
				if name != "admitted retry" {
					// The admission recorded success before its execution ended without succeeding.
					priorReport = doc{"outcome": "succeeded", "liveCheck": key}
				}
				addRun(prior, session, merged.Add(time.Minute), merged.Add(2*time.Minute), doc{"report": priorReport})
				if name == "cancelled admission then verified retry" {
					sql("UPDATE execution SET state='cancelled' WHERE id=$1", prior)
				} else if name == "failed admission then verified retry" {
					sql("UPDATE execution SET state='failed' WHERE id=$1", prior)
				}
				sql(`INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline,attempt)
					VALUES($1,$2,$3,$4,$5,1)`, key, task, project, prior, merged.Add(3*time.Minute))
				attempt = 2
			}
			if name != "missing original" && name != "missing publisher with verifier original" && name != "publisher owing none" {
				saveArtifact(artifact, originalOwner, "proof.txt", true)
			}
			if deletedOriginal {
				sql("UPDATE artifact SET state='deleted',deleted_at=$2 WHERE id=$1", artifact, merged)
			}
			report := doc{
				"report": doc{"outcome": "succeeded", "liveCheck": reportKey, "summary": "Observed the installed change."},
			}
			if name == "refused check artifact" {
				report["requiredArtifacts"] = []string{"check.txt"}
				report["refusedArtifacts"] = []doc{{"name": "check.txt", "error": "fixture refusal"}}
			}
			addRun(verifier, verifierSession, now.Add(-time.Minute), now, report)
			var verifierOriginal string
			if name == "required verifier original" || name == "missing publisher with verifier original" ||
				name == "unrelated turn with verifier original" || name == "unrelated turn with deleted publisher original" ||
				strings.HasPrefix(name, "closure wake") || name == "publisher owing none" || name == "wake with only original purged" || name == "cancelled check then same key claim" || name == "failed report then wake with originals" || name == "wake with own original" ||
				strings.HasPrefix(name, "wake after purged") || name == "purged publisher then verifier log and wake" {
				verifierOriginal = newID()
				saveArtifact(verifierOriginal, verifier, "check.txt", true)
			}
			if name == "wake after purged verifier original" || name == "wake after purged one of two verifier originals" {
				sql("UPDATE artifact SET state='deleted',deleted_at=$2 WHERE id=$1", verifierOriginal, now)
			}
			if name == "wake after purged one of two verifier originals" {
				saveArtifact(newID(), verifier, "check2.txt", true)
			}
			var wakeOriginal string
			tailAt := now.Add(time.Second)
			tail := func(data doc, sid string) string {
				id := newID()
				addRun(id, sid, tailAt, tailAt.Add(time.Second), data)
				tailAt = tailAt.Add(2 * time.Second)
				return id
			}
			switch name {
			case "closure wake reportless", "publisher owing none", "wake after purged verifier original", "wake after purged one of two verifier originals":
				tail(doc{}, session)
			case "closure wake with report":
				tail(doc{"report": doc{"outcome": "succeeded", "summary": "Closed the earlier problem."}}, session)
			case "failed report then wake", "failed report then wake with originals":
				failed := tail(doc{"report": doc{"outcome": "failed"}}, session)
				sql("UPDATE execution SET state='failed' WHERE id=$1", failed)
				tail(doc{}, session)
			case "wake with own original":
				wakeOriginal = newID()
				saveArtifact(wakeOriginal, tail(doc{"report": doc{"outcome": "succeeded"}}, session), "wake.txt", true)
			case "failure then unadmitted check claim":
				failed := tail(doc{"report": doc{"outcome": "failed"}}, session)
				sql("UPDATE execution SET state='failed' WHERE id=$1", failed)
				tail(doc{"report": doc{"outcome": "succeeded", "liveCheck": strings.Repeat("d", 64)}}, session)
			case "wake with only original purged":
				wake := tail(doc{}, session)
				only := newID()
				saveArtifact(only, wake, "w1.txt", true)
				sql("UPDATE artifact SET state='deleted',deleted_at=$2 WHERE id=$1", only, now)
			case "cancelled check then same key claim":
				cancelled := tail(doc{"report": doc{"outcome": "succeeded", "liveCheck": key}}, session)
				sql("UPDATE execution SET state='cancelled' WHERE id=$1", cancelled)
				tail(doc{"report": doc{"outcome": "succeeded", "liveCheck": key}}, session)
			case "wake with two originals one purged":
				wake := tail(doc{}, session)
				saveArtifact(newID(), wake, "w1.txt", true)
				purged := newID()
				saveArtifact(purged, wake, "w2.txt", true)
				sql("UPDATE artifact SET state='deleted',deleted_at=$2 WHERE id=$1", purged, now)
			case "unrelated session wake":
				tail(doc{}, other)
			case "purged publisher then verifier log and wake":
				tail(doc{}, session)
			case "failed check then same key claim", "failed check then reportless admitted turn":
				failed := tail(doc{"report": doc{"outcome": "failed", "liveCheck": key}}, session)
				sql("UPDATE execution SET state='failed' WHERE id=$1", failed)
				if name == "failed check then same key claim" {
					tail(doc{"report": doc{"outcome": "succeeded", "liveCheck": key}}, session)
					break
				}
				admitted := tail(doc{}, session)
				sql(`INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline,attempt)
					VALUES($1,$2,$3,$4,$5,2)`, key, task, project, admitted, now.Add(time.Minute))
			}
			if name != "unadmitted check" {
				deadline := now.Add(time.Minute)
				if name == "late check" {
					deadline = now.Add(-time.Second)
				}
				sql(`INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline,attempt)
					VALUES($1,$2,$3,$4,$5,$6)`, key, task, project, verifier, deadline, attempt)
			}
			if name == "rejected publisher" {
				sql(`INSERT INTO question(id,kind,project_id,task_id,execution_id,text,state,answer,answered_at)
					VALUES($1,'acceptance',$2,$3,$4,'Reject this result','answered','rejected',$5)`,
					newID(), project, task, publisher, merged)
			}
			publishedHead := pr.HeadSHA
			if name == "different head" {
				publishedHead = strings.Repeat("c", 40)
			}
			publication := doc{"host": "github.com", "branch": pr.Branch, "headSha": publishedHead, "number": pr.Number, "sourceExecutionId": publisher}
			sql(`INSERT INTO audit_log(id,target,field,value,actor,project_id,at,payload)
				VALUES($1,$2,'publish_draft',$3,'fleet',$4,$5,'{}')`,
				newID(), "publishing:"+pr.Repo, jsonBytes(publication), project, published)
			if name == "duplicate publication after unrelated turn" {
				sql(`INSERT INTO audit_log(id,target,field,value,actor,project_id,at,payload)
					VALUES($1,$2,'publish_draft',$3,'fleet',$4,$5,'{}')`,
					newID(), "publishing:"+pr.Repo, jsonBytes(publication), project, merged.Add(45*time.Second))
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				if name == "later different head" {
					publication["sourceExecutionId"], publication["headSha"] = followup, strings.Repeat("c", 40)
					if err := audit(q, "publishing:"+pr.Repo, "publish_draft", nil, publication, auditExtra{ProjectID: &project}); err != nil {
						return err
					}
				}
				head := pr.HeadSHA
				if name == "different review head" {
					head = strings.Repeat("c", 40)
				}
				review := doc{"host": "github.com", "repo": pr.Repo, "taskId": task, "branch": pr.Branch, "headSha": head,
					"sourceExecutionId": publisher, "sessionId": session, "independent": true}
				if err := audit(q, "forge:"+pr.Repo+":"+head, "code-review", nil, review, auditExtra{ProjectID: &project}); err != nil {
					return err
				}
				row, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				return retainTaskDelivery(q, row, pr)
			}); err != nil {
				t.Fatal(err)
			}
			runLifecycleWake(t, e, "task:"+task, now.Add(5*time.Second))
			var row contract.TaskDetail
			e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &row)
			if name == "human" {
				offer := row.DeliveredResult
				if offer == nil || offer.ExecutionId == nil || *offer.ExecutionId != publisher {
					t.Fatalf("expected offer for publishing execution, got %+v", offer)
				}
				e.opInto(t, "task_accept", doc{"taskId": task, "resultId": offer.ResultId}, e.ownerHeaders(), &row)
			}
			var accepted []string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT accepted_artifact_ids FROM task WHERE id=$1", task).Scan(&accepted); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "automatic", "human", "task artifact rule", "admitted retry", "earlier overlap", "required verifier original", "optional followup artifacts",
				"closure wake reportless", "closure wake with report", "publisher owing none":
				expected := []string{artifact}
				if name == "publisher owing none" {
					expected = nil
				}
				if verifierOriginal != "" {
					expected = append(expected, verifierOriginal)
				}
				if row.State != "completed" || !slices.Equal(accepted, expected) || row.AcceptanceEvidence == nil ||
					!slices.Contains(row.AcceptanceEvidence.Checked, "live check "+check) {
					t.Fatalf("state=%s accepted=%v evidence=%+v, want exact originals %v and installed check", row.State, accepted, row.AcceptanceEvidence, expected)
				}
				var owner, digest string
				var size int
				err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT execution_id, content_hash, size FROM artifact WHERE id=$1", artifact).Scan(&owner, &digest, &size)
				if name != "publisher owing none" && (err != nil || owner != publisher || digest != strings.Repeat("a", 64) || size != 12) {
					t.Fatalf("publisher original owner=%s digest=%s size=%d (%v)", owner, digest, size, err)
				}
			case "purged publisher then verifier log and wake":
				if len(accepted) != 0 || row.DeliveredResult != nil || row.AcceptanceEvidence != nil {
					t.Fatalf("ineligible result selected: accepted=%v offer=%+v", accepted, row.DeliveredResult)
				}
				// An explicitly requested earlier result cannot offer the verifier's log alone either.
				for _, earlier := range []bool{false, true} {
					err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
						_, err := eligibleTaskResult(q, task, earlier, false, false, nil)
						return err
					})
					if !errors.Is(err, errPurgedPublisherOriginal) {
						t.Fatalf("earlier=%t selection = %v, want the purged publisher refusal", earlier, err)
					}
				}
			case "wake with own original":
				// The wake's own result is selected; it never carries the earlier originals.
				if !slices.Equal(accepted, []string{wakeOriginal}) {
					t.Fatalf("accepted=%v, want the wake's own original %s", accepted, wakeOriginal)
				}
			default:
				if len(accepted) != 0 || row.DeliveredResult != nil || row.AcceptanceEvidence != nil {
					t.Fatalf("ineligible result selected: state=%s accepted=%v offer=%+v evidence=%+v", row.State, accepted, row.DeliveredResult, row.AcceptanceEvidence)
				}
			}
		})
	}
}

// Requirement: T-FLT-783 — deliverySuppliesResult accepts plain GitHub PR phrases (optionally naming pr.Repo)
// so a merged and installed PR settles the task without a separate work report, while free-text destinations
// asking for extra evidence still require a report.
// Risk: GitHub phrases like "Merged pull request in taskqorg/fleet." fail to clear requireReport and open the
// "finished without a successful work report" Problem, or an overly loose matcher drops report requirements.
func TestDeliverySuppliesResultGitHubPhrases(t *testing.T) {
	pr := deliveryMergedPR{
		Repo:   "taskqorg/fleet",
		Number: 783,
		URL:    "https://github.com/taskqorg/fleet/pull/783",
	}
	dottedPR := deliveryMergedPR{
		Repo:   "org/service.api",
		Number: 12,
		URL:    "https://github.com/org/service.api/pull/12",
	}
	gitlabPR := deliveryMergedPR{
		Repo:   "group/service",
		Number: 42,
		URL:    "https://gitlab.example/group/service/-/merge_requests/42",
		GitLab: &gitLabInstallation{},
	}
	gitlabMergeOnlyPR := deliveryMergedPR{
		Repo:             "group/service",
		Number:           43,
		URL:              "https://gitlab.example/group/service/-/merge_requests/43",
		Delivered:        true,
		gitLabExactMerge: true,
	}

	cases := []struct {
		name string
		dest string
		pr   deliveryMergedPR
		reqs []byte
		want bool
	}{
		{name: "empty", dest: "", pr: pr, want: true},
		{name: "exact URL", dest: pr.URL, pr: pr, want: true},
		{name: "explicit repo ref", dest: "taskqorg/fleet#783", pr: pr, want: true},
		{name: "explicit repo ref with period", dest: "taskqorg/fleet#783.", pr: pr, want: true},
		{name: "embedded repo ref with extra evidence", dest: "taskqorg/fleet#783 and retained verification evidence", pr: pr, want: false},
		{name: "embedded PR URL with extra evidence", dest: pr.URL + " and retained verification evidence", pr: pr, want: false},
		{name: "bare pull request", dest: "pull request", pr: pr, want: true},
		{name: "bare PR uppercase", dest: "PR", pr: pr, want: true},
		{name: "pull request with period", dest: "Pull Request.", pr: pr, want: true},
		{name: "article pull request", dest: "a pull request", pr: pr, want: true},
		{name: "the PR", dest: "the PR", pr: pr, want: true},
		{name: "merged pull request in repo", dest: "Merged pull request in taskqorg/fleet.", pr: pr, want: true},
		{name: "reviewed pull request in repo case-insensitive", dest: "Reviewed pull request in TASKQORG/FLEET", pr: pr, want: true},
		{name: "merged PR on repo", dest: "A merged PR on taskqorg/fleet.", pr: pr, want: true},
		{name: "reviewed and merged pull request in repo", dest: "Reviewed and merged pull request in taskqorg/fleet", pr: pr, want: true},
		{name: "backticked repo", dest: "Merged pull request in `taskqorg/fleet`.", pr: pr, want: true},
		{name: "repo name containing period", dest: "Merged pull request in org/service.api.", pr: dottedPR, want: true},
		{name: "wrong repo", dest: "Merged pull request in taskqorg/other.", pr: pr, want: false},
		{name: "empty pr repo with named repo", dest: "Merged pull request in taskqorg/fleet.", pr: deliveryMergedPR{Number: 1}, want: false},
		{name: "PR and retained evidence", dest: "PR and retained evidence", pr: pr, want: false},
		{name: "deployed and verified", dest: "deployed and verified", pr: pr, want: false},
		{name: "merged PR plus extra evidence", dest: "Merged pull request in taskqorg/fleet and retained verification evidence", pr: pr, want: false},
		{name: "reviewed Fleet PR with scoped evidence", dest: "A reviewed Fleet PR with scoped evidence", pr: pr, want: false},
		{name: "visual live check destination", dest: "Fleet task and merged PR on taskqorg/fleet, with exact installed-release live check retained on the task", pr: pr, want: false},
		{name: "unknown completion requirement", dest: "Merged pull request in taskqorg/fleet.", pr: pr, reqs: []byte(`{"customCheck":true}`), want: false},
		{name: "gitlab MR phrase still accepted", dest: "Reviewed merge request.", pr: gitlabPR, want: true},
		{name: "github phrase not matched on gitlab MR", dest: "Merged pull request in group/service.", pr: gitlabPR, want: false},
		{name: "gitlab merge-only MR accepts MR phrase", dest: "Reviewed merge request.", pr: gitlabMergeOnlyPR, want: true},
		{name: "github phrase not matched on gitlab merge-only MR", dest: "Merged pull request in group/service.", pr: gitlabMergeOnlyPR, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dest := tc.dest
			task := db.Task{
				ResultDestination:      &dest,
				CompletionRequirements: tc.reqs,
			}
			if got := deliverySuppliesResult(task, tc.pr); got != tc.want {
				t.Fatalf("deliverySuppliesResult(%q, repo=%q) = %v, want %v", tc.dest, tc.pr.Repo, got, tc.want)
			}
		})
	}
}

func TestSessionContinuationPreservesPublisherOriginal(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	for _, name := range []string{
		"reported continuation", "different session", "different head", "different review head", "later different head",
		"missing original", "rejected publisher", "continuation original", "unrelated intervening turn", "human", "human with intervening turn and deleted publisher original",
		"different session with deleted publisher original",
	} {
		t.Run(name, func(t *testing.T) {
			task, session, other, publisher, followup, artifact := newID(), newID(), newID(), newID(), newID(), newID()
			now := time.Now().UTC().Truncate(time.Second)
			merged := now.Add(-10 * time.Minute)
			pr := installedRecoveryTestPR(session, merged)
			published := merged.Add(-15 * time.Second)
			requirements := doc{"visualImpact": "nonvisual"}
			if strings.HasPrefix(name, "human") {
				requirements["acceptance"] = "human"
			}
			sql := func(query string, args ...any) { lifecycleSQL(t, e, query, args...) }
			sql(`INSERT INTO task(id,title,project_id,state,wait_reason,directed_by,result_destination,completion_requirements)
				VALUES($1,'Invented ordinary continuation',$2,'waiting',$3,$4,'Merged Fleet pull request',$5)`,
				task, project, awaitingResult, testOwnerEmail, jsonBytes(requirements))
			sql(`INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$3,$4,$5),($2,$3,$4,$5)`,
				session, other, task, project, testOwnerEmail)
			addRun := func(id, sid string, start, end time.Time, data doc) {
				sql(`INSERT INTO execution(id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
					VALUES($1,'agent_run',$2,$3,$4,'succeeded','confirmed',$5,$6,$7,$8)`,
					id, task, sid, project, testOwnerEmail, start, end, jsonBytes(data))
			}
			work := doc{"report": doc{"outcome": "succeeded"}}
			if name != "missing original" {
				work["requiredArtifacts"] = []string{"proof.txt"}
			}
			addRun(publisher, session, merged.Add(-time.Minute), merged, work)
			followupSession := session
			if name == "different session" || name == "different session with deleted publisher original" {
				followupSession = other
			}
			if name == "unrelated intervening turn" || name == "human with intervening turn and deleted publisher original" {
				addRun(newID(), other, merged.Add(time.Second), merged.Add(2*time.Second), doc{})
			}
			addRun(followup, followupSession, merged.Add(5*time.Second), merged.Add(30*time.Second),
				doc{"report": doc{"outcome": "succeeded", "summary": "Reported the retained result."}})
			saveArtifact := func(id, run, filename string) {
				sql(`INSERT INTO artifact(id,scope,project_id,task_id,execution_id,name,media_type,content_hash,size,state,role,required)
					VALUES($1,'prod',$2,$3,$4,$5,'text/plain',$6,12,'stored','original',true)`,
					id, project, task, run, filename, strings.Repeat("a", 64))
			}
			if name != "missing original" {
				saveArtifact(artifact, publisher, "proof.txt")
			}
			continuationOriginal := newID()
			if name == "continuation original" || name == "human" || strings.HasPrefix(name, "human with") ||
				name == "different session with deleted publisher original" {
				saveArtifact(continuationOriginal, followup, "other.txt")
			}
			if name == "different session with deleted publisher original" || strings.HasPrefix(name, "human with") {
				sql("UPDATE artifact SET state='deleted',deleted_at=$2 WHERE id=$1", artifact, merged)
			}
			if name == "rejected publisher" {
				sql(`INSERT INTO question(id,kind,project_id,task_id,execution_id,text,state,answer,answered_at)
					VALUES($1,'acceptance',$2,$3,$4,'Reject this result','answered','rejected',$5)`,
					newID(), project, task, publisher, merged)
			}
			head := pr.HeadSHA
			if name == "different head" {
				head = strings.Repeat("c", 40)
			}
			publication := doc{"host": "github.com", "branch": pr.Branch, "headSha": head, "number": pr.Number, "sourceExecutionId": publisher}
			sql(`INSERT INTO audit_log(id,target,field,value,actor,project_id,at,payload)
				VALUES($1,$2,'publish_draft',$3,'fleet',$4,$5,'{}')`,
				newID(), "publishing:"+pr.Repo, jsonBytes(publication), project, published)
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				if name == "later different head" {
					publication["sourceExecutionId"], publication["headSha"] = followup, strings.Repeat("c", 40)
					if err := audit(q, "publishing:"+pr.Repo, "publish_draft", nil, publication, auditExtra{ProjectID: &project}); err != nil {
						return err
					}
				}
				reviewed := pr.HeadSHA
				if name == "different review head" {
					reviewed = strings.Repeat("c", 40)
				}
				review := doc{"host": "github.com", "repo": pr.Repo, "taskId": task, "branch": pr.Branch, "headSha": reviewed,
					"sourceExecutionId": publisher, "sessionId": session, "independent": true}
				if err := audit(q, "forge:"+pr.Repo+":"+reviewed, "code-review", nil, review, auditExtra{ProjectID: &project}); err != nil {
					return err
				}
				row, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				return retainTaskDelivery(q, row, pr)
			}); err != nil {
				t.Fatal(err)
			}
			runLifecycleWake(t, e, "task:"+task, now.Add(5*time.Second))
			var row contract.TaskDetail
			e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &row)
			if strings.HasPrefix(name, "human") {
				offer := row.DeliveredResult
				if offer == nil || offer.ExecutionId == nil {
					t.Fatalf("expected an acceptance offer, got %+v", offer)
				}
				e.opInto(t, "task_accept", doc{"taskId": task, "resultId": offer.ResultId}, e.ownerHeaders(), &row)
			}
			var accepted []string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT accepted_artifact_ids FROM task WHERE id=$1", task).Scan(&accepted); err != nil {
				t.Fatal(err)
			}
			expected := []string{artifact}
			if name == "continuation original" || name == "human" {
				expected = append(expected, continuationOriginal)
			}
			if name == "different session with deleted publisher original" || strings.HasPrefix(name, "human with") {
				expected = []string{continuationOriginal}
			}
			if name == "reported continuation" || name == "continuation original" || strings.HasPrefix(name, "human") ||
				name == "different session with deleted publisher original" {
				if row.State != "completed" || !slices.Equal(accepted, expected) {
					t.Fatalf("state=%s accepted=%v, want publisher original %v", row.State, accepted, expected)
				}
				return
			}
			// Mismatched or missing evidence never records the publisher's original;
			// the task keeps its disclosed required-original gap.
			if len(accepted) != 0 {
				t.Fatalf("ineligible continuation accepted artifacts %v", accepted)
			}
		})
	}
}

func TestInstalledReportlessTailPreservesRequiredOriginals(t *testing.T) {
	e := openTestCoordinator(t, false)
	originalPool := e.appStore.pool
	config := originalPool.Config()
	config.ConnConfig.Tracer = reservationPreflightTracer{}
	pool, err := pgxpool.NewWithConfig(e.ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	e.appStore.pool = pool
	t.Cleanup(func() {
		e.appStore.pool = originalPool
		pool.Close()
	})
	project := installedRecoveryTestProject(t, e)
	for _, tc := range []struct {
		name, publisherOutcome, destination, stalledUpload, manualGap string
		wrongHead, wrongReview, wantGap, pendingOriginal, staleUpload bool
	}{
		{name: "exact reviewed publisher", publisherOutcome: "succeeded"},
		{name: "pending exact original", publisherOutcome: "succeeded", pendingOriginal: true},
		{name: "manual gap with terminal exact upload", publisherOutcome: "succeeded", pendingOriginal: true, manualGap: "failed", wantGap: true},
		{name: "manual gap with pending exact upload", publisherOutcome: "succeeded", pendingOriginal: true, manualGap: "pending"},
		{name: "manual gap preview invalidated by a new exact upload", publisherOutcome: "succeeded", pendingOriginal: true, manualGap: "stale"},
		{name: "two independent pending originals both verify", publisherOutcome: "succeeded", pendingOriginal: true, stalledUpload: "two"},
		{name: "two independent pending originals verification wins during gap decision", publisherOutcome: "succeeded", pendingOriginal: true, stalledUpload: "two-race"},
		{name: "two independent pending originals second expires", publisherOutcome: "succeeded", pendingOriginal: true, stalledUpload: "two-expire", wantGap: true},
		{name: "exact original preflight and atomic claim", publisherOutcome: "succeeded", pendingOriginal: true, stalledUpload: "preclaim"},
		{name: "cancelled preflight retries with the same reservation ID", publisherOutcome: "succeeded", pendingOriginal: true, stalledUpload: "preclaim-cancel"},
		{name: "required declaration during preflight protects the original", publisherOutcome: "succeeded", pendingOriginal: true, stalledUpload: "preclaim-declare"},
		{name: "stalled exact original then verifies", publisherOutcome: "succeeded", pendingOriginal: true, stalledUpload: "quiet"},
		{name: "stalled exact original materializes before wake", publisherOutcome: "succeeded", pendingOriginal: true, stalledUpload: "materialize-first"},
		{name: "stalled exact original materializes then expires", publisherOutcome: "succeeded", pendingOriginal: true, stalledUpload: "expire", wantGap: true},
		{name: "stalled exact original verifies while paused", publisherOutcome: "succeeded", pendingOriginal: true, stalledUpload: "pause"},
		{name: "pending original from prior head", publisherOutcome: "succeeded", pendingOriginal: true, staleUpload: true, wantGap: true},
		{name: "evidence destination", publisherOutcome: "succeeded", destination: "Reviewed PR and retained timing evidence"},
		{name: "wrong publishing head", publisherOutcome: "succeeded", wrongHead: true, wantGap: true},
		{name: "wrong review head", publisherOutcome: "succeeded", wrongReview: true, wantGap: true},
		{name: "incomplete publisher report", publisherOutcome: "failed", wantGap: true},
		{name: "publisher without a report", wantGap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, stale, publisher, tail := newID(), newID(), newID(), newID(), newID()
			now := time.Now().UTC().Truncate(time.Second)
			merged := now.Add(-10 * time.Minute)
			pr := installedRecoveryTestPR(session, merged)
			lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason,directed_by,completion_requirements,result_destination)
				VALUES($1,'Invented installed result with a reportless tail',$2,'waiting',$3,$4,'{"visualImpact":"nonvisual"}',$5)`,
				task, project, awaitingResult, testOwnerEmail, tc.destination)
			lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)`,
				session, task, project, testOwnerEmail)

			staleHead := strings.Repeat("c", 40)
			recordPublisher := func(run, head, outcome string, end time.Time) {
				t.Helper()
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
					VALUES($1,'agent_run',$2,$3,$4,'succeeded','confirmed',$5,$6,$7,
						CASE WHEN $8::text='' THEN '{}'::jsonb ELSE jsonb_build_object('report',jsonb_build_object('outcome',$8::text)) END)`,
					run, task, session, project, testOwnerEmail, end.Add(-time.Minute), end, outcome)
				value := doc{"host": "github.com", "branch": pr.Branch, "headSha": head, "number": pr.Number, "sourceExecutionId": run}
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,value,actor,project_id,at,payload)
					VALUES($1,$2,'publish_draft',$3,'fleet',$4,$5,'{}')`, newID(), "publishing:"+pr.Repo, jsonBytes(value), project, end.Add(-time.Second))
			}
			recordPublisher(stale, staleHead, "succeeded", merged.Add(-4*time.Minute))
			head := pr.HeadSHA
			if tc.wrongHead {
				head = strings.Repeat("d", 40)
			}
			recordPublisher(publisher, head, tc.publisherOutcome, merged.Add(-time.Minute))
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at)
				VALUES($1,'agent_run',$2,$3,$4,'succeeded','confirmed',$5,$6,$7)`, tail, task, session, project, testOwnerEmail,
				merged.Add(time.Minute), now.Add(-time.Minute))

			var originals []string
			for _, name := range []string{"timing.txt", "timing-sha256.txt"} {
				for _, piece := range []struct {
					run, contents string
					required      bool
				}{
					{stale, "invented header-only " + name, true},
					{publisher, "invented exact-head " + name, true},
					{tail, "invented exact-head " + name, false},
				} {
					if tc.pendingOriginal && piece.run == publisher {
						continue
					}
					id := newID()
					lifecycleSQL(t, e, `INSERT INTO artifact(id,scope,project_id,task_id,execution_id,name,media_type,content_hash,size,state,role,required)
						VALUES($1,'prod',$2,$3,$4,$5,'text/plain',$6,$7,'stored','original',$8)`,
						id, project, task, piece.run, name, sha256hex([]byte(piece.contents)), len(piece.contents), piece.required)
					if piece.run == publisher {
						originals = append(originals, id)
					}
				}
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				reviewed := pr.HeadSHA
				if tc.wrongReview {
					reviewed = staleHead
				}
				review := doc{"host": "github.com", "repo": pr.Repo, "taskId": task, "branch": pr.Branch, "headSha": reviewed,
					"sourceExecutionId": publisher, "sessionId": session, "independent": true}
				if err := audit(q, "forge:"+pr.Repo+":"+reviewed, "code-review", nil, review, auditExtra{ProjectID: &project}); err != nil {
					return err
				}
				row, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				return retainTaskDelivery(q, row, pr)
			}); err != nil {
				t.Fatal(err)
			}

			var dependent string
			if tc.pendingOriginal {
				dependent = newID()
				lifecycleSQL(t, e, "INSERT INTO task(id,title,project_id,state,directed_by) VALUES($1,'Dependent fixture',$2,'queued',$3)", dependent, project, testOwnerEmail)
				e.opInto(t, "task_dependency_set", doc{"taskId": dependent, "dependsOn": task, "action": "add"}, e.ownerHeaders(), &contract.TaskDetail{})
				uploadRun := publisher
				if tc.staleUpload {
					uploadRun = stale
				}
				if tc.manualGap != "" {
					uploadState := tc.manualGap
					var reserveAfterPreview func() string
					var reserveNext *func() string
					if tc.manualGap == "stale" {
						uploadState, reserveNext = "failed", &reserveAfterPreview
					}
					id := reserveInstalledOriginal(t, e, task, uploadRun, pr, true, "leave-pending", reserveNext)
					checkManualInstalledOriginalGap(t, e, task, session, tail, dependent, id, uploadState, reserveAfterPreview)
					return
				}
				if strings.HasPrefix(tc.stalledUpload, "two") {
					originals = reserveTwoInstalledOriginals(t, e, task, uploadRun, pr, tc.stalledUpload)
				} else {
					id := reserveInstalledOriginal(t, e, task, uploadRun, pr, !tc.staleUpload, tc.stalledUpload, nil)
					originals = append(originals, id)
				}
			} else {
				runLifecycleWake(t, e, "task:"+task, time.Now().Add(time.Second))
			}
			if !tc.wantGap {
				var row contract.TaskDetail
				e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &row)
				offer := row.DeliveredResult
				if row.State != "waiting" || offer == nil || deref(offer.ExecutionId) != publisher || !slices.Equal(offer.ArtifactIds, originals) {
					t.Fatalf("state=%s offer=%+v, want publisher=%s and originals=%v", row.State, offer, publisher, originals)
				}
				e.opInto(t, "task_accept", doc{"taskId": task, "resultId": offer.ResultId}, e.ownerHeaders(), &row)
			}
			var state, gap, reason string
			var accepted []string
			var attempts, executions int
			var ready bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state,t.accepted_artifact_ids,task_result_ready(t.id),
				(SELECT count(*) FROM execution e WHERE e.task_id=t.id),
				coalesce(p.data->>'gapKind',''),coalesce(p.data->>'reason',''),
				(SELECT count(*) FROM task_delivery_verification WHERE task_id=t.id)
				FROM task t LEFT JOIN problem p ON p.cause=$2 AND p.state='open' WHERE t.id=$1`,
				task, deliveryGapCause(task)).Scan(&state, &accepted, &ready, &executions, &gap, &reason, &attempts); err != nil {
				t.Fatal(err)
			}
			wantGap := ""
			if tc.wantGap {
				originals = nil
				wantGap = gapRequiredOriginal
				if !strings.Contains(reason, "The task is complete.") || !strings.Contains(reason, "a follow-up for this head") {
					t.Fatalf("completed gap needs follow-up guidance, got %q", reason)
				}
			}
			if state != "completed" || !slices.Equal(accepted, originals) || gap != wantGap || ready == tc.wantGap || attempts != 0 || executions != 3 {
				t.Fatalf("state=%s accepted=%v ready=%v gap=%q executions=%d live attempts=%d, want originals=%v gap=%q",
					state, accepted, ready, gap, executions, attempts, originals, wantGap)
			}
			if dependent != "" {
				var row contract.TaskDetail
				e.opInto(t, "task_get", doc{"taskId": dependent}, e.ownerHeaders(), &row)
				if len(row.Dependencies) != 1 || row.Dependencies[0].Ready == nil || *row.Dependencies[0].Ready != !tc.wantGap {
					t.Fatalf("dependent readiness after predecessor reconciliation: %+v", row.Dependencies)
				}
			}
		})
	}
}

type reservationPreflightKey struct{}

type reservationPreflightBarrier struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

type reservationPreflightTracer struct{}

func (reservationPreflightTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	barrier, ok := ctx.Value(reservationPreflightKey{}).(*reservationPreflightBarrier)
	if ok && strings.HasPrefix(data.SQL, "-- name: ArtVerifiedContent :one") {
		barrier.once.Do(func() {
			close(barrier.entered)
			select {
			case <-barrier.release:
			case <-ctx.Done():
			}
		})
	}
	return ctx
}

func (reservationPreflightTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// reserveInstalledOriginal drives real host routes with a loopback fixture store.
func reserveInstalledOriginal(t *testing.T, e *testCoordEnv, task, uploadRun string, pr deliveryMergedPR, wantWaiting bool, stalled string, reserveNext *func() string) string {
	t.Helper()
	host, store := "installed-original-"+newID(), "installed-original-"+newID()
	auth := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	oldDir, oldLoc := storeSecretsDir, defaultLocations
	storeSecretsDir, defaultLocations = t.TempDir(), []string{host}
	t.Cleanup(func() { storeSecretsDir, defaultLocations = oldDir, oldLoc })
	storeFixture := &intentMultipartStore{objects: map[string]int64{}}
	leavePending := stalled == "leave-pending"
	if stalled != "" && !leavePending {
		storeFixture.blockCreate = true
		storeFixture.barrier = make(chan struct{})
		storeFixture.entered = make(chan struct{})
	}
	srv := httptest.NewServer(storeFixture)
	t.Cleanup(srv.Close)
	keyPath := filepath.Join(storeSecretsDir, store+".key")
	fakeKeys := []byte(`{"accessKeyId":"k","secretAccessKey":"s"}`)
	if err := os.WriteFile(keyPath, fakeKeys, 0600); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, "UPDATE execution SET host_id=$2 WHERE id=$1", uploadRun, host)
	lifecycleSQL(t, e, "INSERT INTO store(id,host_id,bucket,endpoint,state) VALUES($1,$2,'fleet',$3,'reachable')", store, host, srv.URL)
	id, hash, required := newID(), strings.Repeat("a", 64), stalled != "preclaim-declare"
	req := contract.ArtifactReserveRequest{HostId: host, ExecutionId: uploadRun, ArtifactId: &id, Name: "timing.txt", MediaType: "text/plain", Sha256: hash, Size: 10, Required: &required}
	key := "task:" + task
	if strings.HasPrefix(stalled, "preclaim") {
		// Pause the actual preflight read and the store call on either side of admission.
		barrier := &reservationPreflightBarrier{entered: make(chan struct{}), release: make(chan struct{})}
		releasePreflight := sync.OnceFunc(func() { close(barrier.release) })
		release := sync.OnceFunc(func() { close(storeFixture.barrier) })
		var requests sync.WaitGroup
		t.Cleanup(func() {
			releasePreflight()
			release()
			requests.Wait()
		})
		beginReserve := func(ctx context.Context) <-chan *httptest.ResponseRecorder {
			response := make(chan *httptest.ResponseRecorder, 1)
			requests.Add(1)
			go func() {
				defer requests.Done()
				r := httptest.NewRequestWithContext(ctx, "POST", contract.RouteArtifactsReserve.Path, bytes.NewReader(jsonBytes(req)))
				r.Header.Set("Authorization", auth["Authorization"])
				w := httptest.NewRecorder()
				e.app.routes().ServeHTTP(w, r)
				response <- w
			}()
			return response
		}
		requestCtx, cancel := context.WithCancel(e.ctx)
		defer cancel()
		reserve := beginReserve(context.WithValue(requestCtx, reservationPreflightKey{}, barrier))
		select {
		case <-barrier.entered:
		case early := <-reserve:
			t.Fatalf("route returned before preflight: %d %s", early.Code, early.Body.String())
		case <-time.After(5 * time.Second):
			t.Fatal("route did not reach preflight before claim")
		}
		assertNotRegistered := func() {
			var registered bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (
				SELECT 1 FROM required_reservation_intent r WHERE r.artifact_id=$1)`, id).Scan(&registered); err != nil || registered {
				t.Fatalf("preflight published an unclaimed registration: registered=%v err=%v", registered, err)
			}
		}
		assertNotRegistered()
		if stalled == "preclaim-declare" {
			decl := contract.ArtifactDeclareRequest{HostId: host, ExecutionId: uploadRun, Name: req.Name}
			if code, body := e.callJSON(t, "POST", contract.RouteArtifactsDeclare.Path, decl, auth); code != 200 {
				t.Fatalf("declare during preflight=%d %v", code, body)
			}
		}
		if stalled == "preclaim-cancel" {
			cancel()
		}
		releasePreflight()
		if stalled == "preclaim-cancel" {
			select {
			case result := <-reserve:
				if result.Code == 200 {
					t.Fatal("cancelled preflight returned a successful reservation")
				}
			case <-storeFixture.entered:
				t.Fatal("cancelled preflight initiated store I/O")
			case <-time.After(5 * time.Second):
				t.Fatal("cancelled preflight did not return")
			}
			assertNotRegistered()
			retryCtx, cancelRetry := context.WithCancel(e.ctx)
			defer cancelRetry()
			reserve = beginReserve(retryCtx)
		}
		select {
		case <-storeFixture.entered:
		case early := <-reserve:
			t.Fatalf("reserve ended before the store call: %d %s", early.Code, early.Body.String())
		case <-time.After(5 * time.Second):
			t.Fatal("upload did not reach the store after admission")
		}
		var claimed bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT r.state='pending' AND r.initiating AND r.identity->>'required'='true'
			AND NOT EXISTS (SELECT 1 FROM artifact a WHERE a.id=r.artifact_id)
			FROM required_reservation_intent r WHERE r.artifact_id=$1`, id).Scan(&claimed); err != nil || !claimed {
			t.Fatalf("store call without a committed required claim: claimed=%v err=%v", claimed, err)
		}
		runLifecycleWake(t, e, key, time.Now().Add(time.Second))
		var taskState string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM task WHERE id=$1", task).Scan(&taskState); err != nil || taskState != "waiting" {
			t.Fatalf("automatic gap passed an admitted exact upload: state=%s err=%v", taskState, err)
		}
		release()
		select {
		case late := <-reserve:
			if late.Code != 200 {
				t.Fatalf("admitted reserve=%d %s", late.Code, late.Body.String())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("store response did not materialize the reservation")
		}
	} else if stalled == "" || leavePending {
		if code, body := e.callJSON(t, "POST", contract.RouteArtifactsReserve.Path, req, auth); code != 200 || body["state"] != "pending" {
			t.Fatalf("reserve=%d %v", code, body)
		}
		if leavePending {
			if reserveNext != nil {
				*reserveNext = func() string {
					t.Helper()
					secondID := newID()
					second := req
					second.ArtifactId, second.Name, second.Sha256 = &secondID, "timing-sha256.txt", strings.Repeat("b", 64)
					if code, body := e.callJSON(t, "POST", contract.RouteArtifactsReserve.Path, second, auth); code != 200 || body["state"] != "pending" {
						t.Fatalf("new required original reservation status=%d, state=%v", code, body["state"])
					}
					return secondID
				}
			}
			return id
		}
	} else {
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(storeFixture.barrier) }) }
		t.Cleanup(release)
		response := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			r := httptest.NewRequest("POST", contract.RouteArtifactsReserve.Path, bytes.NewReader(jsonBytes(req)))
			r.Header.Set("Authorization", auth["Authorization"])
			w := httptest.NewRecorder()
			e.app.routes().ServeHTTP(w, r)
			response <- w
		}()
		select {
		case <-storeFixture.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("reserve did not reach the fake store")
		}
		lifecycleSQL(t, e, "UPDATE required_reservation_intent SET initiation_started_at=now()-interval '31 minutes' WHERE artifact_id=$1", id)
		if err := auditReservationStalls(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
		if stalled != "materialize-first" {
			runLifecycleWake(t, e, key, time.Now().Add(time.Second))
			var quiet, knownUnknown bool
			var revision int64
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT w.disposition IS NOT NULL,w.revision,
				EXISTS (SELECT 1 FROM problem p WHERE p.cause='problem:artifact-reservation:'||$2 AND p.state='open')
				FROM task_wake w WHERE w.id=$1`, key, id).Scan(&quiet, &revision, &knownUnknown); err != nil {
				t.Fatal(err)
			}
			if !quiet || !knownUnknown {
				t.Errorf("known unknown must stop repeated task checks, quiet=%v Problem=%v", quiet, knownUnknown)
			}
			if stalled == "quiet" {
				otherTask, otherExecution, otherID := newID(), newID(), newID()
				lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason)
					SELECT $2,'Independent task to audit',project_id,'waiting',$3 FROM task WHERE id=$1`, task, otherTask, awaitingResult)
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id)
					SELECT $2,'agent_run','succeeded',project_id,id FROM task WHERE id=$1`, otherTask, otherExecution)
				lifecycleSQL(t, e, `INSERT INTO required_reservation_intent(artifact_id,execution_id,project_id,identity,initiating,initiation_started_at)
					SELECT $2,id,project_id,'{"role":"original","required":true}',true,now()-interval '31 minutes' FROM execution WHERE id=$1`, otherExecution, otherID)
				if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
					t.Fatal(err)
				}
				var scheduled bool
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM task_wake WHERE id='task:'||$1 AND disposition IS NULL)`, otherTask).Scan(&scheduled); err != nil || !scheduled {
					t.Fatalf("independent task with another intent was not scheduled: %v (%v)", scheduled, err)
				}
			} else if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
				t.Fatal(err)
			}
			var after int64
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT revision FROM task_wake WHERE id=$1", key).Scan(&after); err != nil || after != revision {
				t.Fatalf("audit rescheduled a quiet wake: revision=%d -> %d (%v)", revision, after, err)
			}
		}
		if stalled == "pause" {
			e.opInto(t, "task_update", doc{"taskId": task, "action": "pause"}, e.ownerHeaders(), &contract.TaskDetail{})
		}
		release()
		select {
		case w := <-response:
			if w.Code != 200 {
				t.Fatalf("late reserve=%d %s", w.Code, w.Body.String())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("late reserve did not materialize")
		}
	}
	storeID := store
	commit := contract.ArtifactCommitRequest{HostId: host, ArtifactId: id, StoreId: &storeID, Parts: []contract.ArtifactPart{}}
	if code, body := e.callJSON(t, "POST", contract.RouteArtifactsCommit.Path, commit, auth); code != 200 || body["state"] != "verifying" {
		t.Fatalf("commit=%d %v", code, body)
	}
	if stalled == "expire" {
		lifecycleSQL(t, e, "UPDATE artifact_copy SET lease_expires_at=now()-interval '1 minute' WHERE artifact_id=$1", id)
		if err := expireLeases(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
	}
	if stalled != "" {
		// The durable receipt change is discovered by the existing audit, not an injected wake.
		if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
	}
	var due time.Time
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT next_attempt_at FROM task_wake WHERE id=$1 AND disposition IS NULL", key).Scan(&due); err != nil {
		t.Fatalf("materialized upload has no wake: %v", err)
	}
	if stalled == "expire" {
		runLifecycleWake(t, e, key, due.Add(time.Second))
		var artifactState string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM artifact WHERE id=$1", id).Scan(&artifactState); err != nil || artifactState != "failed" {
			t.Fatalf("expired materialized upload: artifact=%s err=%v", artifactState, err)
		}
		return id
	}
	if stalled != "pause" {
		runLifecycleWake(t, e, key, due.Add(time.Second))
	}
	var stage, intent string
	var ready bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state, i.state, task_result_ready(t.id)
		FROM task t, required_reservation_intent i WHERE t.id=$1 AND i.artifact_id=$2`, task, id).Scan(&stage, &intent, &ready); err != nil {
		t.Fatal(err)
	}
	wantStage := "completed"
	if wantWaiting {
		wantStage = "waiting"
	}
	if stalled == "pause" {
		wantStage = "paused"
	}
	if stage != wantStage || intent != "pending" || ready {
		t.Errorf("installed task during upload: state=%s intent=%s ready=%v, want %s/pending/false", stage, intent, ready, wantStage)
	}
	if wantWaiting && stage == "waiting" {
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			row, err := taskLoad(q, task)
			if err != nil {
				return err
			}
			now := time.Now()
			reason, due, err := settleInstalledRecoveryLease(q, now, row, db.TaskRecovery{Deadline: now.Add(-time.Minute)}, db.TaskAcceptanceExecutionRow{}, pr, "expired fixture lease")
			if err == nil && (reason != "waiting for required installed original upload" || !due.After(now)) {
				t.Errorf("expired lease during upload: reason=%q due=%v", reason, due)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	var staging string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT staging_key FROM artifact_copy WHERE artifact_id=$1 AND store_id=$2", id, store).Scan(&staging); err != nil {
		t.Fatal(err)
	}
	verified := contract.ArtifactVerifiedRequest{HostId: host, StoreId: store, ArtifactId: id, Sha256: &hash, StagingKey: &staging}
	if code, body := e.callJSON(t, "POST", contract.RouteArtifactsVerified.Path, verified, auth); code != 200 || body["state"] != "stored" {
		t.Fatalf("verify=%d %v", code, body)
	}
	if code, body := e.callJSON(t, "POST", contract.RouteArtifactsVerified.Path, verified, auth); code != 200 || body["state"] != "verified" {
		t.Fatalf("verification replay=%d %v", code, body)
	}
	var stillStored bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT a.state='stored' AND i.state='confirmed'
		FROM artifact a JOIN required_reservation_intent i ON i.artifact_id=a.id WHERE a.id=$1`, id).Scan(&stillStored); err != nil || !stillStored {
		t.Fatalf("stored original and confirmed intent after verification replay: stored=%v, err=%v", stillStored, err)
	}
	if stalled == "pause" {
		runLifecycleWake(t, e, key, due.Add(time.Second))
		var paused bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state='paused' AND accepted_at IS NULL FROM task WHERE id=$1", task).Scan(&paused); err != nil || !paused {
			t.Fatalf("stored receipt changed Pause: paused=%v err=%v", paused, err)
		}
		e.opInto(t, "task_update", doc{"taskId": task, "action": "resume"}, e.ownerHeaders(), &contract.TaskDetail{})
		runLifecycleWake(t, e, key, time.Now().Add(time.Second))
	} else if wantWaiting && stage == "waiting" {
		// Consume only the wake scheduled by the deferral. No manual wake is injected.
		var reason string
		var due time.Time
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT wait_reason,next_attempt_at FROM task_wake WHERE id=$1 AND disposition IS NULL", key).Scan(&reason, &due); err != nil {
			t.Fatal(err)
		}
		if reason != "waiting for required installed original upload" {
			t.Fatalf("recheck reason=%s", reason)
		}
		runLifecycleWake(t, e, key, due.Add(time.Second))
	}
	return id
}

func reserveTwoInstalledOriginals(t *testing.T, e *testCoordEnv, task, publisher string, pr deliveryMergedPR, mode string) []string {
	t.Helper()
	host, store := "installed-two-"+newID(), "installed-store-"+newID()
	auth := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	oldDir, oldLoc := storeSecretsDir, defaultLocations
	storeSecretsDir, defaultLocations = t.TempDir(), []string{host}
	t.Cleanup(func() { storeSecretsDir, defaultLocations = oldDir, oldLoc })
	srv := httptest.NewServer(&intentMultipartStore{objects: map[string]int64{}})
	t.Cleanup(srv.Close)
	if err := os.WriteFile(filepath.Join(storeSecretsDir, store+".key"), []byte(`{"accessKeyId":"k","secretAccessKey":"s"}`), 0600); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, "UPDATE execution SET host_id=$2 WHERE id=$1", publisher, host)
	lifecycleSQL(t, e, "INSERT INTO store(id,host_id,bucket,endpoint,state) VALUES($1,$2,'fleet',$3,'reachable')", store, host, srv.URL)
	ids := []string{newID(), newID()}
	var requests []contract.ArtifactVerifiedRequest
	for i, name := range []string{"timing.txt", "timing-sha256.txt"} {
		id, hash, required := ids[i], strings.Repeat(string(byte('a'+i)), 64), true
		req := contract.ArtifactReserveRequest{HostId: host, ExecutionId: publisher, ArtifactId: &id, Name: name, MediaType: "text/plain", Sha256: hash, Size: 10, Required: &required}
		if code, body := e.callJSON(t, "POST", contract.RouteArtifactsReserve.Path, req, auth); code != 200 || body["state"] != "pending" {
			t.Fatalf("reserve %s=%d %v", name, code, body)
		}
		commit := contract.ArtifactCommitRequest{HostId: host, ArtifactId: id, StoreId: &store, Parts: []contract.ArtifactPart{}}
		if code, body := e.callJSON(t, "POST", contract.RouteArtifactsCommit.Path, commit, auth); code != 200 || body["state"] != "verifying" {
			t.Fatalf("commit %s=%d %v", name, code, body)
		}
		var staging string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT staging_key FROM artifact_copy WHERE artifact_id=$1 AND store_id=$2", id, store).Scan(&staging); err != nil {
			t.Fatal(err)
		}
		requests = append(requests, contract.ArtifactVerifiedRequest{HostId: host, StoreId: store, ArtifactId: id, Sha256: &hash, StagingKey: &staging})
	}
	var pending int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM artifact a JOIN artifact_copy c ON c.artifact_id=a.id
		WHERE a.execution_id=$1 AND a.id=ANY($2) AND a.required AND a.role='original' AND a.state='pending' AND c.state IN ('pending','copying')`,
		publisher, ids).Scan(&pending); err != nil || pending != 2 {
		t.Fatalf("same publisher pending original count=%d, err=%v", pending, err)
	}
	reconcile := func() {
		t.Helper()
		if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
		key := "task:" + task
		var due time.Time
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT next_attempt_at FROM task_wake WHERE id=$1 AND disposition IS NULL", key).Scan(&due); err != nil {
			t.Fatalf("no scheduled reconciliation for upload state: %v", err)
		}
		runLifecycleWake(t, e, key, due.Add(time.Second))
	}
	verify := func(req contract.ArtifactVerifiedRequest) {
		t.Helper()
		if code, body := e.callJSON(t, "POST", contract.RouteArtifactsVerified.Path, req, auth); code != 200 || body["state"] != "stored" {
			t.Fatalf("verify %s=%d %v", req.ArtifactId, code, body)
		}
	}
	verify(requests[0])
	reconcile()
	var stage string
	var accepted, ready, secondPending bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state,t.accepted_at IS NOT NULL,task_result_ready(t.id),
		EXISTS(SELECT 1 FROM artifact a WHERE a.id=$2 AND a.state='pending')
		FROM task t WHERE t.id=$1`, task, ids[1]).Scan(&stage, &accepted, &ready, &secondPending); err != nil {
		t.Fatal(err)
	}
	if stage != "waiting" || accepted || ready || !secondPending {
		t.Fatalf("after first verified: state=%s accepted=%v ready=%v secondPending=%v", stage, accepted, ready, secondPending)
	}
	if mode == "two-race" {
		// Keep the real gap decision in one READ COMMITTED transaction. The
		// host's verified route runs its own transaction after the first selection.
		ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
		defer cancel()
		if err := e.appStore.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			row, err := taskLoad(q, task)
			if err != nil {
				return err
			}
			if _, err := reconcileTaskDelivery(q, task, pr); !errors.Is(err, errRetainedResultReconciliation) {
				t.Fatalf("initial result choice must see an unresolved original, got %v", err)
			}
			req := requests[1]
			r := httptest.NewRequestWithContext(ctx, "POST", contract.RouteArtifactsVerified.Path, bytes.NewReader(jsonBytes(req)))
			r.Header.Set("Authorization", auth["Authorization"])
			w := httptest.NewRecorder()
			e.app.routes().ServeHTTP(w, r)
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"stored"`) {
				t.Fatalf("second verify before gap decision: %d %s", w.Code, w.Body.String())
			}
			_, err = tryInstalledDisposition(q, row, deliveredGap{delivery: pr, kind: gapRequiredOriginal, detail: installedRequiredOriginalGap})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	if mode == "two-expire" {
		lifecycleSQL(t, e, "UPDATE artifact_copy SET lease_expires_at=now()-interval '1 minute' WHERE artifact_id=$1", ids[1])
		if err := expireLeases(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
		var state string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM artifact WHERE id=$1", ids[1]).Scan(&state); err != nil || state != "failed" {
			t.Fatalf("second expiry: state=%s err=%v", state, err)
		}
	} else {
		verify(requests[1])
	}
	reconcile()
	return ids
}
