package main

import (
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
		"wrong key", "late check", "missing original", "missing publisher with verifier original", "deleted original",
		"unrelated turn with deleted publisher original", "duplicate publication after unrelated turn", "refused check artifact", "rejected publisher",
		"closure wake", "closure wake with original", "closure wake in other session", "closure wake reporting check", "closure wake after unadmitted check",
		"closure wake after different head", "closure wake without report", "closure wake after failed report", "closure wake with verifier-only original",
		"closure wake with purged verifier original",
		"closure wake after failed report without originals", "closure wake with all verifier originals purged",
		"reportless closure wake with purged verifier original",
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
			purgedVerifier := strings.Contains(name, "purged verifier original") || name == "closure wake with all verifier originals purged"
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
			deletedOriginal := name == "deleted original" || name == "unrelated turn with deleted publisher original"
			if name == "unrelated original" {
				originalOwner = followup
			} else if !deletedOriginal && !strings.Contains(name, "verifier-only") && !strings.Contains(name, "without originals") && !purgedVerifier {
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
			if name == "admitted retry" {
				prior := newID()
				addRun(prior, session, merged.Add(time.Minute), merged.Add(2*time.Minute), doc{
					"report": doc{"outcome": "failed", "liveCheck": key, "liveCheckGap": "unavailable_evidence"},
				})
				sql(`INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline,attempt)
					VALUES($1,$2,$3,$4,$5,1)`, key, task, project, prior, merged.Add(3*time.Minute))
				attempt = 2
			}
			if name != "missing original" && name != "missing publisher with verifier original" && !strings.Contains(name, "verifier-only") && !strings.Contains(name, "without originals") && !purgedVerifier {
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
				name == "closure wake with verifier-only original" || purgedVerifier {
				verifierOriginal = newID()
				saveArtifact(verifierOriginal, verifier, "check.txt", true)
				purged := newID()
				if purgedVerifier {
					saveArtifact(purged, verifier, "check2.txt", true)
					sql("UPDATE artifact SET state='deleted',deleted_at=$2 WHERE id=$1", purged, merged)
				}
				if name == "closure wake with all verifier originals purged" {
					sql("UPDATE artifact SET state='deleted',deleted_at=$2 WHERE id=$1", verifierOriginal, merged)
				}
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
			if strings.HasPrefix(name, "closure wake") {
				// A later status-only turn after the admitted check, as a Problem closure wake produces.
				wakeSession, wakeData := session, doc{"report": doc{"outcome": "succeeded", "summary": "Acknowledged the closure."}}
				if name == "closure wake in other session" {
					wakeSession = other
				}
				if name == "closure wake reporting check" {
					wakeData = doc{"report": doc{"outcome": "succeeded", "liveCheck": key}}
				}
				if name == "closure wake without report" || name == "reportless closure wake with purged verifier original" {
					wakeData = doc{}
				}
				wake := newID()
				if strings.HasPrefix(name, "closure wake after failed report") {
					addRun(newID(), session, now.Add(500*time.Millisecond), now.Add(900*time.Millisecond), doc{"report": doc{"outcome": "failed", "summary": "Contradicts the check."}})
				}
				addRun(wake, wakeSession, now.Add(time.Second), now.Add(2*time.Second), wakeData)
				if name == "closure wake with original" {
					saveArtifact(newID(), wake, "wake.txt", true)
				}
				if name == "closure wake after unadmitted check" {
					sql("DELETE FROM task_delivery_verification WHERE execution_id=$1", verifier)
				}
			}
			publishedHead := pr.HeadSHA
			if name == "different head" {
				publishedHead = strings.Repeat("c", 40)
			}
			publication := doc{"host": "github.com", "branch": pr.Branch, "headSha": publishedHead, "number": pr.Number, "sourceExecutionId": publisher}
			sql(`INSERT INTO audit_log(id,target,field,value,actor,project_id,at,payload)
				VALUES($1,$2,'publish_draft',$3,'fleet',$4,$5,'{}')`,
				newID(), "publishing:"+pr.Repo, jsonBytes(publication), project, published)
			if name == "closure wake after different head" {
				other := doc{"host": "github.com", "branch": pr.Branch, "headSha": strings.Repeat("d", 40), "number": pr.Number, "sourceExecutionId": verifier}
				sql(`INSERT INTO audit_log(id,target,field,value,actor,project_id,at,payload)
					VALUES($1,$2,'publish_draft',$3,'fleet',$4,$5,'{}')`,
					newID(), "publishing:"+pr.Repo, jsonBytes(other), project, now.Add(500*time.Millisecond))
			}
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
			case "automatic", "human", "task artifact rule", "admitted retry", "earlier overlap", "required verifier original", "optional followup artifacts", "closure wake", "closure wake without report", "closure wake with verifier-only original":
				expected := []string{artifact}
				if name == "closure wake with verifier-only original" {
					expected = nil
				}
				if verifierOriginal != "" {
					expected = append(expected, verifierOriginal)
				}
				if row.State != "completed" || !slices.Equal(accepted, expected) || row.AcceptanceEvidence == nil ||
					!slices.Contains(row.AcceptanceEvidence.Checked, "live check "+check) {
					t.Fatalf("state=%s accepted=%v evidence=%+v, want exact originals %v and installed check", row.State, accepted, row.AcceptanceEvidence, expected)
				}
				if name == "closure wake with verifier-only original" {
					return
				}
				var owner, digest string
				var size int
				err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT execution_id, content_hash, size FROM artifact WHERE id=$1", artifact).Scan(&owner, &digest, &size)
				if err != nil || owner != publisher || digest != strings.Repeat("a", 64) || size != 12 {
					t.Fatalf("publisher original owner=%s digest=%s size=%d (%v)", owner, digest, size, err)
				}
			case "closure wake after failed report without originals":
				// Nothing is owed, so ordinary selection settles it exactly as without the check pair.
				if row.State != "completed" || len(accepted) != 0 {
					t.Fatalf("state=%s accepted=%v", row.State, accepted)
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
