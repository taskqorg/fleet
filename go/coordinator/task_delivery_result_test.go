package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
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
	project := installedRecoveryTestProject(t, e)
	for _, tc := range []struct {
		name, publisherOutcome, destination string
		wrongHead, wrongReview, wantGap     bool
	}{
		{name: "exact reviewed publisher", publisherOutcome: "succeeded"},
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

			runLifecycleWake(t, e, "task:"+task, time.Now().Add(time.Second))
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
			var attempts int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state,t.accepted_artifact_ids,
				coalesce(p.data->>'gapKind',''),coalesce(p.data->>'reason',''),
				(SELECT count(*) FROM task_delivery_verification WHERE task_id=t.id)
				FROM task t LEFT JOIN problem p ON p.cause=$2 AND p.state='open' WHERE t.id=$1`,
				task, deliveryGapCause(task)).Scan(&state, &accepted, &gap, &reason, &attempts); err != nil {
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
			if state != "completed" || !slices.Equal(accepted, originals) || gap != wantGap || attempts != 0 {
				t.Fatalf("state=%s accepted=%v gap=%q live attempts=%d, want originals=%v gap=%q",
					state, accepted, gap, attempts, originals, wantGap)
			}
		})
	}
}
