package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
	"fleet/projectpublisher"
)

func TestPausedAcceptanceRetainsInstalledDelivery(t *testing.T) {
	e := openTestCoordinator(t, false)
	genericProject := installedRecoveryTestProject(t, e)
	e.opInto(t, "project_create", doc{"id": "fleet", "requestId": "paused-backup-fixture", "content": doc{
		"settings": doc{"id": "fleet", "name": "Fleet fixture", "contextFiles": []string{"rules.md"},
			"repos": []doc{{"remote": "https://github.com/taskqorg/fleet.git"}}, "integration": doc{"autoAccept": true}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented backup diagnostic fixture."}},
	}}, e.ownerHeaders(), &doc{})
	e.registerHost(t, "paused-backup-fixture-host")
	lifecycleSQL(t, e, `INSERT INTO store(id,host_id,bucket,endpoint,state)
		VALUES('fixture-store','paused-backup-fixture-host','fleet','http://invalid.test','reachable')`)
	machine := siteAgentsTestHeaders(t, e)
	for _, tc := range []struct {
		name, before, after string
		control             string
		pilot               bool
		humanOnly           bool
		external            bool   // the delivered head differs from the Fleet receipt head (FLT-114)
		personOffers        bool   // a person, not the site-agents machine, requests acceptance
		refusal             string // text the refusal must name
	}{
		{name: "machine accepts when task permits"},
		{name: "only person accepts a human-only task", humanOnly: true},
		{name: "admitted backup gap is resolved by current attestation", pilot: true},
		{name: "backup pilot with unrelated installed version", pilot: true, before: "wrong version"},
		{name: "backup pilot with wrong verification subject", pilot: true, before: "wrong subject"},
		{name: "backup pilot with superseded installation observation", pilot: true, before: "stale attestation"},
		{name: "backup pilot with no verification admission", pilot: true, before: "missing admission"},
		{name: "backup pilot with the original on an earlier head", pilot: true, before: "unbound lineage"},
		{name: "held", before: "held"},
		{name: "pending continuation", before: "queued"},
		{name: "pending continuation after offer", after: "queued"},
		{name: "detached reviewer preparing", before: "detached preparing"},
		{name: "detached reviewer in flight", before: "detached running"},
		{name: "detached reviewer waiting after offer", after: "detached waiting"},
		{name: "detached reviewer in flight after offer", after: "detached running"},
		{name: "terminal detached reviewer", control: "detached succeeded"},
		{name: "attached historical pending reservation", before: "attached pending intent"},
		{name: "attached historical initiating reservation", before: "attached initiating intent"},
		{name: "attached historical pending reservation after offer", after: "attached pending intent"},
		{name: "attached historical initiating reservation after offer", after: "attached initiating intent"},
		{name: "attached historical resolved reservation", control: "attached resolved intent"},
		{name: "attached run directly belongs to another task", control: "attached run belongs to another task"},
		{name: "required intent without an artifact", before: "pending intent"},
		{name: "required intent without an artifact after offer", after: "pending intent"},
		{name: "required intent initiating", before: "initiating intent"},
		{name: "required intent initiating after offer", after: "initiating intent"},
		{name: "installation missing", before: "no delivery"},
		{name: "independent review missing", before: "no review"},
		{name: "review original purged after offer", after: "review original purged"},
		{name: "review receipt replaced after offer", after: "review receipt replaced"},
		{name: "review digest changed after offer", after: "review digest changed"},
		{name: "latest review is non-independent", after: "latest review not independent"},
		{name: "live check missing", before: "no check"},
		{name: "original missing", before: "no original"},
		{name: "original purged after offer", after: "no original"},
		{name: "delivery changed after offer", after: "different delivery"},
		{name: "publisher rejected", before: "rejected"},
		{name: "original belongs to earlier head", before: "different publisher"},
		{name: "contradictory work report", before: "failed work"},
		{name: "external delivery accepted in one call", external: true},
		{name: "external delivery human-only keeps the offer", external: true, humanOnly: true},
		{name: "external delivery human-only requested by a person keeps the offer", external: true, humanOnly: true, personOffers: true},
		{name: "external delivery uninstalled names every gap", external: true, before: "external not installed without queue", refusal: "merge queue"},
		{name: "external delivery undelivered names every gap", external: true, before: "external undelivered without queue", refusal: "merge queue"},
		{name: "external delivery patch differs", external: true, before: "external patch differs"},
		{name: "external delivery patch unreadable", external: true, before: "external patch unreadable"},
		{name: "external delivery without queue run", external: true, before: "external no queue"},
		{name: "external delivery queue run failed", external: true, before: "external queue failed"},
		{name: "external delivery CI on another head", external: true, before: "external CI other head"},
		{name: "external delivery open requirement", external: true, before: "external open requirement"},
		{name: "external delivery without confirmation", external: true, before: "external unconfirmed"},
		{name: "external delivery queue run removed after offer", external: true, humanOnly: true, after: "external no queue"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sql := func(query string, args ...any) {
				t.Helper()
				lifecycleSQL(t, e, query, args...)
			}
			project := genericProject
			if tc.pilot || tc.external {
				project = "fleet"
			}
			taskID, sessionID, publisherID, originalID := newID(), newID(), newID(), newID()
			supplementID, finalPublisherID := newID(), publisherID
			originals := []string{originalID}
			split := tc.before == "unbound lineage"
			if split {
				finalPublisherID = newID()
				originals = append(originals, supplementID)
			}
			const liveCheck = "Confirm the scheduled backup and its completion receipt for the installed fixture revision."
			const artifactName = "backup-report.md"
			const destination = "Reviewed GitHub pull request and accompanying required report"
			merged := time.Date(2025, 2, 3, 8, 30, 0, 0, time.UTC)
			pr := installedRecoveryTestPR(sessionID, merged)
			pr.Number = 424242
			pr.URL = "https://github.com/taskqorg/fleet/pull/424242"
			pr.HeadSHA = "000000000000000000000000000000000000a001"
			pr.MergeSHA = "000000000000000000000000000000000000a002"
			pr.ReleaseTarget = pr.MergeSHA
			pr.Release = "v1.250203.7"
			pr.InstalledOn[0].Version = "1.250203.7"
			pr.DeliveredAt = "2025-02-03T10:00:00Z"
			reviewedHead := pr.HeadSHA // the head of the Fleet receipt and its independent review
			if tc.external {
				reviewedHead = "000000000000000000000000000000000000a00f"
			}
			requirement := requirementID(liveCheck)
			requirements := doc{"visualImpact": "nonvisual", "liveCheck": liveCheck, "artifacts": []string{artifactName}}
			if tc.humanOnly {
				requirements["acceptance"] = "human"
			}
			sql(`INSERT INTO task(id,title,state,state_before_pause,project_id,directed_by,result_destination,expected_outcome,completion_requirements)
				VALUES($1,'Invented backup diagnostic task','paused','waiting',$2,$3,$4,$5,$6)`,
				taskID, project, testOwnerEmail, destination, "- "+liveCheck, jsonBytes(requirements))
			sql("INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", sessionID, taskID, project, testOwnerEmail)
			addRun := func(id, endedAt string, data doc) {
				sql(`INSERT INTO execution(id,kind,task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
					VALUES($1,'agent_run',$2,$3,$4,'succeeded','confirmed',$5,$6::timestamptz-interval '1 minute',$6::timestamptz,$7)`,
					id, taskID, sessionID, project, testOwnerEmail, endedAt, jsonBytes(data))
			}
			sourceData := doc{"requiredArtifacts": []string{artifactName}}
			workspace := doc{"workspaceKey": "fixture-workspace"}
			reviewID, reviewerID, reviewSession, reviewArtifact, reviewAudit := newID(), newID(), newID(), newID(), newID()
			reviewHash := sha256hex([]byte("fixture independent review"))
			if !split {
				sourceData["report"] = doc{"outcome": "succeeded"}
			}
			if tc.pilot {
				sourceData["dispatch"] = workspace
			}
			addRun(publisherID, "2025-02-03T08:04:00Z", sourceData)
			if split {
				addRun(finalPublisherID, "2025-02-03T08:09:00Z", doc{"dispatch": workspace})
				addRun(reviewID, "2025-02-03T08:14:00Z", doc{"dispatch": workspace, "report": doc{"outcome": "succeeded"}})
			} else {
				addRun(reviewID, "2025-02-03T08:09:00Z", doc{})
				addRun(newID(), "2025-02-03T08:14:00Z", doc{"report": doc{"outcome": "succeeded"}})
			}
			sql(`INSERT INTO session(id,project_id,directed_by,payload) VALUES($1,$2,$3,$4)`,
				reviewSession, project, testOwnerEmail, jsonBytes(doc{"access": "read", "branch": false, "role": "reviewer", "reviewHead": reviewedHead}))
			sql(`INSERT INTO execution(id,kind,review_task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at)
				VALUES($1,'agent_run',$2,$3,$4,'succeeded','confirmed',$5,$6,$7)`,
				reviewerID, taskID, reviewSession, project, testOwnerEmail, merged.Add(-18*time.Minute), merged.Add(-17*time.Minute))
			sql(`INSERT INTO artifact(id,scope,project_id,task_id,execution_id,name,media_type,content_hash,size,state,role,required)
				VALUES($1,'prod',$2,$3,$4,'review-reply.md','text/markdown',$5,26,'stored','original',false)`,
				reviewArtifact, project, taskID, reviewerID, reviewHash)
			sql(`INSERT INTO artifact_copy(artifact_id,store_id,project_id,state,verified_at)
				VALUES($1,'fixture-store',$2,'verified',$3)`, reviewArtifact, project, merged.Add(-17*time.Minute))
			stop := "superseded"
			if tc.pilot {
				stop = "deadline"
			}
			sql(`INSERT INTO execution(id,kind,task_id,session_id,project_id,state,observation,directed_by,ended_at,data)
				VALUES($1,'agent_run',$2,$3,$4,'cancelled','confirmed',$5,$6,$7)`,
				newID(), taskID, sessionID, project, testOwnerEmail, merged, jsonBytes(doc{"automaticStop": stop}))
			sql(`INSERT INTO artifact(id,scope,project_id,task_id,execution_id,name,media_type,content_hash,size,state,role,required)
				VALUES($1,'prod',$2,$3,$4,$5,'text/markdown',$6,120,'stored','original',true)`,
				originalID, project, taskID, publisherID, artifactName, strings.Repeat("a", 64))
			key := deliveryCheckKey(taskID, liveCheck, pr)
			saveDelivery := func(pr deliveryMergedPR) {
				sql(`INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key)
					VALUES($1,$2,$3,$4) ON CONFLICT(task_id) DO UPDATE SET proof=excluded.proof,verification_key=excluded.verification_key`,
					taskID, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: true}), deliveryCheckKey(taskID, liveCheck, pr))
			}
			saveDelivery(pr)
			publishing := doc{"provider": "github", "host": "github.com", "repo": pr.Repo, "taskId": taskID, "branch": pr.Branch,
				"headSha": reviewedHead, "number": pr.Number, "sourceExecutionId": finalPublisherID, "sessionId": sessionID, "url": pr.URL}
			review := doc{"provider": "github", "host": "github.com", "repo": pr.Repo, "taskId": taskID, "branch": pr.Branch,
				"headSha": reviewedHead, "sourceExecutionId": reviewID, "sessionId": sessionID, "independent": true,
				"reviewExecutionId": reviewerID, "artifactId": reviewArtifact, "artifactSha256": reviewHash}
			sql(`INSERT INTO audit_log(id,target,field,value,project_id,at,actor)
				VALUES($8,$1,'publish_draft',$2,$3,$4,'fixture'),($9,$5,'code-review',$6,$3,$7,'fixture')`,
				"publishing:"+pr.Repo, jsonBytes(publishing), project, merged.Add(-20*time.Minute),
				"forge:"+pr.Repo+":"+reviewedHead, jsonBytes(review), merged.Add(-16*time.Minute), newID(), reviewAudit)
			external := seedExternalDelivery(t, e, tc.external, pr, reviewedHead)
			installedVersion := pr.Release
			if tc.pilot {
				installedVersion = seedPausedBackupGap(t, e, project, taskID, key, tc.before, pr, addRun)
			}
			if split {
				seedPausedBackupSplit(t, e, project, taskID, sessionID, publisherID, finalPublisherID, originalID, supplementID, pr)
			}
			var attestationID string
			if tc.before != "no check" {
				var detail contract.TaskDetail
				e.opInto(t, "task_live_check_attach", doc{
					"taskId": taskID, "observed": "Fixture scheduled backup and completion receipt verified.",
					"checkedAt": "2025-02-05T10:00:00Z", "installedVersion": installedVersion, "outcome": "affirmative", "complete": true,
					"requirementIds": []string{requirement},
				}, e.ownerHeaders(), &detail)
				if len(detail.LiveCheckAttestations) != 1 || !detail.LiveCheckAttestations[0].Counted {
					t.Fatalf("fixture live check did not count: %+v", detail.LiveCheckAttestations)
				}
				attestationID = detail.LiveCheckAttestations[0].Id
				if len(detail.Requirements) != 1 || detail.Requirements[0].Id != requirement || detail.Requirements[0].Disposition != reqSatisfied {
					t.Fatalf("fixture did not close the exact live requirement: %+v", detail.Requirements)
				}
			}
			var offerInputExternal doc
			savePublication := func(at time.Time) {
				sql(`INSERT INTO audit_log(id,target,field,value,project_id,at,actor)
					VALUES($5,$1,'republish_draft',$2,$3,$4,'fixture')`,
					"publishing:"+pr.Repo, jsonBytes(publishing), project, at, newID())
			}
			alter := func(change string) {
				switch change {
				case "detached preparing", "detached running", "detached waiting", "detached succeeded",
					"attached pending intent", "attached initiating intent", "attached resolved intent", "attached run belongs to another task":
					seedPausedLinkedWork(t, e, project, taskID, change)
				case "held":
					sql("UPDATE task SET held_by=$2,hold_reason=$3,pause_reason='held' WHERE id=$1", taskID, testOwnerEmail, holdReasonFplan)
				case "queued":
					sql(`INSERT INTO queued_message(id,session_id,project_id,task_id,request_id,text,state)
						VALUES($1,$2,$3,$4,$1,'Invented pending continuation','queued')`, newID(), sessionID, project, taskID)
				case "pending intent", "initiating intent":
					state, initiating := "pending", change == "initiating intent"
					if initiating {
						state = "confirmed"
					}
					id := newID()
					sql(`INSERT INTO required_reservation_intent(artifact_id,execution_id,project_id,identity,state,initiating,created_at,initiation_started_at)
						VALUES($1,$2,$3,$4,$5,$6,now(),CASE WHEN $6 THEN now() END)`, id, publisherID, project,
						jsonBytes(doc{"required": true, "role": "original", "name": "pending-original.md"}), state, initiating)
					var artifactExists bool
					if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT EXISTS(SELECT 1 FROM artifact WHERE id=$1)", id).Scan(&artifactExists); err != nil || artifactExists {
						t.Fatalf("expected an intent without an artifact: exists=%t err=%v", artifactExists, err)
					}
				case "no delivery":
					sql("DELETE FROM task_delivery_result WHERE task_id=$1", taskID)
				case "no review":
					sql("DELETE FROM audit_log WHERE field='code-review' AND value->>'taskId'=$1", taskID)
				case "review original purged":
					sql("UPDATE artifact SET state='deleted',deleted_at=now() WHERE id=$1", reviewArtifact)
				case "review receipt replaced":
					sql(`INSERT INTO audit_log(id,target,field,value,project_id,at,actor)
						SELECT $2,target,field,value,project_id,at,actor FROM audit_log WHERE id=$1`, reviewAudit, newID())
				case "review digest changed":
					changedHash := sha256hex([]byte("fixture replacement review"))
					sql("UPDATE artifact SET content_hash=$2 WHERE id=$1", reviewArtifact, changedHash)
					sql(`UPDATE audit_log SET value=jsonb_set(value,'{artifactSha256}',to_jsonb($2::text)) WHERE id=$1`,
						reviewAudit, changedHash)
				case "latest review not independent":
					sql(`INSERT INTO audit_log(id,target,field,value,project_id,at,actor)
						SELECT $2,target,field,jsonb_set(value,'{independent}','false'),project_id,at,actor FROM audit_log WHERE id=$1`,
						reviewAudit, newID())
				case "no original":
					sql("UPDATE artifact SET state='deleted',deleted_at=now() WHERE id=$1", originalID)
				case "different delivery":
					changed := pr
					changed.HeadSHA = strings.Repeat("d", 40)
					saveDelivery(changed)
					publishing["headSha"] = changed.HeadSHA
					savePublication(merged.Add(-10 * time.Minute))
					review["headSha"] = changed.HeadSHA
					sql(`INSERT INTO audit_log(id,target,field,value,project_id,at,actor)
						VALUES($5,$1,'code-review',$2,$3,$4,'fixture')`,
						"forge:"+changed.Repo+":"+changed.HeadSHA, jsonBytes(review), project, merged.Add(-9*time.Minute), newID())
				case "rejected":
					sql(`INSERT INTO audit_log(id,target,field,value,project_id,at,actor) VALUES($4,$1,'result_reopened',$2,$3,now(),'fixture')`,
						"task:"+taskID, jsonBytes(doc{"executionId": publisherID}), project, newID())
				case "different publisher":
					priorHead := "000000000000000000000000000000000000a003"
					sql(`UPDATE audit_log SET value=jsonb_set(value,'{headSha}',to_jsonb($2::text))
						WHERE value->>'taskId'=$1 AND field='publish_draft'`, taskID, priorHead)
					publishing["sourceExecutionId"] = reviewID
					savePublication(merged.Add(-18 * time.Minute))
					sql(`UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, reviewID)
				case "external patch differs", "external patch unreadable", "external no queue", "external queue failed", "external CI other head":
					external.alter(t, change)
				case "external not installed without queue", "external undelivered without queue":
					changed := pr
					changed.Stage = "merged"
					delivered := change == "external not installed without queue"
					sql(`UPDATE task_delivery_result SET proof=$2 WHERE task_id=$1`, taskID,
						jsonBytes(deliverySnapPR{deliveryMergedPR: changed, SnapDelivered: delivered}))
					external.alter(t, "external no queue")
				case "external open requirement":
					sql(`UPDATE task SET requirement_rows=jsonb_set(requirement_rows,'{0,disposition}','"open"') WHERE id=$1`, taskID)
				case "external unconfirmed":
					delete(offerInputExternal, "externalDelivery")
				case "failed work":
					addRun(newID(), "2025-02-03T11:05:00Z", doc{"report": doc{"outcome": "failed", "liveCheck": key, "liveCheckGap": "unavailable_evidence"}})
				}
			}

			// Compare identities and states so a delete-and-replace cannot pass.
			workSnapshot := func() string {
				t.Helper()
				var out string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `WITH scoped_runs AS (
					SELECT id,state,started_at,ended_at FROM execution
					WHERE task_id=$1 OR review_task_id=$1 OR session_id=$2
						OR (task_id IS NULL AND session_id IN (SELECT id FROM session WHERE task_id=$1))
				) SELECT jsonb_build_array(
					(SELECT jsonb_agg(jsonb_build_array(id,state,started_at,ended_at) ORDER BY id) FROM scoped_runs),
					(SELECT jsonb_agg(jsonb_build_array(id,status,handed_out) ORDER BY id) FROM command
						WHERE session_id=$2 OR execution_id IN (SELECT id FROM scoped_runs)),
					(SELECT jsonb_agg(jsonb_build_array(id,state) ORDER BY id) FROM queued_message WHERE task_id=$1 OR session_id=$2),
					(SELECT jsonb_agg(jsonb_build_array(id,disposition,attempts,revision) ORDER BY id) FROM task_wake WHERE task_id=$1),
					(SELECT jsonb_agg(jsonb_build_array(field,value) ORDER BY seq) FROM audit_log WHERE target='task:'||$1 AND field LIKE 'run-budget%'),
					(SELECT jsonb_agg(jsonb_build_array(artifact_id,state,initiating) ORDER BY artifact_id) FROM required_reservation_intent
						WHERE execution_id IN (SELECT id FROM scoped_runs))
				)::text`, taskID, sessionID).Scan(&out); err != nil {
					t.Fatal(err)
				}
				var budget int64
				if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
					budget, err = taskRunBudgetCount(q, taskID, false)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return fmt.Sprintf("work=%s budget=%d", out, budget)
			}
			requireUnchanged := func(before string) {
				t.Helper()
				if after := workSnapshot(); before != after {
					t.Fatalf("acceptance changed work or budget: before %s, after %s", before, after)
				}
			}
			req := doc{"taskId": taskID}
			offerInput := doc{"taskId": taskID}
			if tc.external {
				offerInput["externalDelivery"] = doc{"repo": pr.Repo, "number": pr.Number, "receiptHead": reviewedHead,
					"deliveredHead": pr.HeadSHA, "mergeSha": pr.MergeSHA, "release": pr.Release,
					// Claimed facts are ignored: Fleet reads every proof itself.
					"verified": doc{"receiptPatch": "x", "deliveredPatch": "x", "queueRun": 1}, "reviewedPatchId": "x", "deliveredPatchId": "x",
					"ciRun": "1", "ciHead": pr.HeadSHA, "queueRun": "2", "queueHead": pr.MergeSHA, "requirements": doc{requirement: "claimed"}}
			}
			offerInputExternal = offerInput
			if split {
				offerInput["artifactIds"] = originals
			}
			requireRefusal := func(path string, input doc, change string, before string) contract.TaskDetail {
				t.Helper()
				status, body := e.post(t, path, jsonBytes(input), e.ownerHeaders())
				if status != 409 {
					t.Fatalf("%s with %s = %d %s, want conflict", path, change, status, body)
				}
				t.Logf("%s: %s", change, body)
				if tc.refusal != "" && !strings.Contains(string(body), tc.refusal) {
					t.Fatalf("%s refusal does not name %q: %s", change, tc.refusal, body)
				}
				var detail contract.TaskDetail
				e.opInto(t, "task_get", req, e.ownerHeaders(), &detail)
				if detail.State != "paused" || detail.AcceptedAt != nil {
					t.Fatalf("refusal changed task: state=%s accepted=%v", detail.State, detail.AcceptedAt)
				}
				requireUnchanged(before)
				return detail
			}
			alter(tc.control)
			alter(tc.before)
			before := workSnapshot()
			if tc.before != "" {
				detail := requireRefusal("/api/ops/task_request_acceptance", offerInput, tc.before, before)
				if detail.DeliveredResult != nil {
					t.Fatalf("refused request recorded an offer: %+v", detail.DeliveredResult)
				}
				return
			}

			if tc.external && !tc.humanOnly {
				// Authority and the task's own publication come before any forge read (review F4, round 4).
				outsider := e.ownerHeaders()
				outsider["X-Fleet-Person"] = "outsider@trial.test"
				if status, body := e.post(t, "/api/ops/task_request_acceptance", jsonBytes(offerInput), outsider); status != 403 && status != 404 {
					t.Fatalf("external request without project access = %d %s", status, body)
				}
				other := doc{}
				for k, v := range offerInput {
					other[k] = v
				}
				named := doc{}
				for k, v := range offerInput["externalDelivery"].(doc) {
					named[k] = v
				}
				named["number"] = pr.Number + 1
				other["externalDelivery"] = named
				if status, body := e.post(t, "/api/ops/task_request_acceptance", jsonBytes(other), machine); status != 409 {
					t.Fatalf("external request naming another change = %d %s", status, body)
				}
				if n := external.fetches.Load(); n != 0 {
					t.Fatalf("forge read %d times before authority and task link", n)
				}
				// Forge reads that never answer cost one deadline for the whole prefetch, not one per read (review F5, round 4):
				// the request refuses on the unread compares well before four deadlines.
				external.hang = true
				started := time.Now()
				if status, body := e.post(t, "/api/ops/task_request_acceptance", jsonBytes(offerInput), machine); status != 409 ||
					time.Since(started) > 3*externalForgeTimeout {
					t.Fatalf("hung forge = %d after %s, want a refusal within one deadline: %s", status, time.Since(started), body)
				}
				external.hang = false
				external.fetches.Store(0)
			}
			offerHeaders := machine
			if tc.personOffers {
				offerHeaders = e.ownerHeaders()
			}
			var offered contract.TaskDetail
			e.opInto(t, "task_request_acceptance", offerInput, offerHeaders, &offered)
			if tc.external && external.fetches.Load() != 5 {
				t.Fatalf("prefetch read the forge %d times, want the pull request and both heads' compare and diff", external.fetches.Load())
			}
			if tc.personOffers {
				// A task reserved to a person keeps the offer for that person, even when that person requested it (review F4).
				if offered.State != "paused" || offered.AcceptedAt != nil || offered.DeliveredResult == nil {
					t.Fatalf("person-reserved external delivery settled on request: state=%s accepted=%v", offered.State, offered.AcceptedAt)
				}
				requireUnchanged(before)
				return
			}
			if tc.external && !tc.humanOnly {
				// A fully verified external delivery is accepted in the same call, with no further click.
				if offered.State != "completed" || offered.AcceptedAt == nil || deref(offered.AcceptedBy) != siteAgentsTestActor ||
					offered.AcceptanceEvidence == nil || !slices.ContainsFunc(offered.AcceptanceEvidence.Checked, func(c string) bool {
					return strings.HasPrefix(c, "external delivery head "+pr.HeadSHA)
				}) {
					t.Fatalf("verified external delivery not accepted in one call: state=%s evidence=%+v", offered.State, offered.AcceptanceEvidence)
				}
				requireUnchanged(before)
				external.requireAudit(t, taskID, reviewedHead)
				return
			}
			offer := offered.DeliveredResult
			if offered.State != "paused" || offered.AcceptedAt != nil || offer == nil || offer.ResultId == "" || offer.CanSettle == tc.humanOnly ||
				deref(offer.ExecutionId) != finalPublisherID || !slices.Equal(offer.ArtifactIds, originals) {
				t.Fatalf("expected paused offer bound to publisher and original: state=%s accepted=%v offer=%+v", offered.State, offered.AcceptedAt, offer)
			}
			requireUnchanged(before)
			var ownerView contract.TaskDetail
			e.opInto(t, "task_get", req, e.ownerHeaders(), &ownerView)
			if card := ownerView.DeliveredResult; card == nil || card.ResultId != offer.ResultId || !card.CanSettle {
				t.Fatalf("owner cannot settle the machine-prepared offer: %+v", card)
			}
			accept := doc{"taskId": taskID, "resultId": offer.ResultId}
			alter(tc.after)
			before = workSnapshot()
			const acceptPath = "/api/ops/task_accept"
			if tc.after != "" {
				requireRefusal(acceptPath, accept, tc.after, before)
				return
			}

			acceptHeaders, acceptActor := machine, siteAgentsTestActor
			if tc.humanOnly {
				if status, body := e.post(t, acceptPath, jsonBytes(accept), machine); status != 403 {
					t.Fatalf("accept human-only result as machine = %d %s, want 403", status, body)
				}
				acceptHeaders, acceptActor = e.ownerHeaders(), testOwnerEmail
			}
			outsider := e.ownerHeaders()
			outsider["X-Fleet-Person"] = "outsider@trial.test"
			if status, body := e.post(t, acceptPath, jsonBytes(accept), outsider); status != 403 && status != 404 {
				t.Fatalf("accept without project access = %d %s", status, body)
			}
			requireUnchanged(before)
			removedOriginal := doc{"taskId": taskID, "resultId": offer.ResultId, "artifactIds": []string{}}
			requireRefusal(acceptPath, removedOriginal, "required original omitted", before)
			var accepted contract.TaskDetail
			e.opInto(t, "task_accept", accept, acceptHeaders, &accepted)
			if accepted.State != "completed" || accepted.AcceptedAt == nil || deref(accepted.AcceptedBy) != acceptActor ||
				!slices.Equal(accepted.AcceptedArtifactIds, originals) || accepted.AcceptanceEvidence == nil ||
				accepted.AcceptanceEvidence.Actor != acceptActor || accepted.AcceptanceEvidence.AutomaticBy != nil ||
				deref(accepted.AcceptanceEvidence.ResultId) != offer.ResultId {
				t.Fatalf("wrong acceptance readback: state=%s accepted=%v originals=%v evidence=%+v",
					accepted.State, accepted.AcceptedAt, accepted.AcceptedArtifactIds, accepted.AcceptanceEvidence)
			}
			requireUnchanged(before)
			for _, fact := range []string{"published head " + pr.HeadSHA, "merged commit " + pr.MergeSHA, "live-check evidence " + attestationID} {
				if !slices.Contains(accepted.AcceptanceEvidence.Checked, fact) {
					t.Fatalf("acceptance evidence missing %q: %+v", fact, accepted.AcceptanceEvidence)
				}
			}
			if len(accepted.Requirements) != 1 || accepted.Requirements[0].Id != requirement || accepted.Requirements[0].Disposition != reqSatisfied {
				t.Fatalf("acceptance lost the satisfied requirement: %+v", accepted.Requirements)
			}
			var replay contract.TaskDetail
			e.opInto(t, "task_accept", accept, acceptHeaders, &replay)
			if replay.State != accepted.State || deref(replay.AcceptedAt) != deref(accepted.AcceptedAt) ||
				!slices.Equal(replay.AcceptedArtifactIds, accepted.AcceptedArtifactIds) {
				t.Fatalf("idempotent acceptance changed result: state=%s accepted=%v originals=%v", replay.State, replay.AcceptedAt, replay.AcceptedArtifactIds)
			}
			requireUnchanged(before)
			var audits int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log
				WHERE target='task:'||$1 AND field='paused_result_accepted'`, taskID).Scan(&audits); err != nil || audits != 1 {
				t.Fatalf("acceptance audit after replay = %d, %v, want one", audits, err)
			}
		})
	}
}

func seedPausedBackupGap(t *testing.T, e *testCoordEnv, project, taskID, key, change string, pr deliveryMergedPR, addRun func(id, endedAt string, data doc)) string {
	t.Helper()
	stageSince := pr.DeliveredAt
	if change == "stale attestation" {
		stageSince = "2025-02-05T10:30:00Z"
	}
	lifecycleSQL(t, e, "UPDATE task_delivery_result SET stage_since=$2 WHERE task_id=$1", taskID, stageSince)
	verifyID := newID()
	verifyKey := key
	if change == "wrong subject" {
		verifyKey = strings.Repeat("f", 64)
	}
	gap := doc{"outcome": "failed", "liveCheck": verifyKey, "liveCheckGap": "unavailable_evidence",
		"summary": "The scheduled evidence was unavailable during the fixture check."}
	addRun(verifyID, "2025-02-03T11:05:00Z", doc{"dispatch": doc{"workspaceKey": "fixture-workspace"}, "report": gap})
	deadline := time.Date(2025, 2, 3, 11, 30, 0, 0, time.UTC)
	lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline,generation,turns,execution_id)
		VALUES($1,$2,$3,2,1,$4)`, taskID, project, deadline, verifyID)
	if change != "missing admission" {
		lifecycleSQL(t, e, `INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline,attempt)
			VALUES($1,$2,$3,$4,$5,1)`, verifyKey, taskID, project, verifyID, deadline)
	}
	if change == "wrong version" {
		return "v1.250203.99"
	}
	return "v1.250203.7 (verified fixture revision)"
}

// The historical final receipt has no retained relay command binding.
func seedPausedBackupSplit(t *testing.T, e *testCoordEnv, project, taskID, sessionID, publisherID, finalPublisherID, originalID, supplementID string, pr deliveryMergedPR) {
	t.Helper()
	sql := func(query string, args ...any) {
		t.Helper()
		lifecycleSQL(t, e, query, args...)
	}
	sql(`INSERT INTO artifact(id,scope,project_id,task_id,execution_id,session_id,name,media_type,content_hash,size,state,role)
		VALUES($1,'prod',$2,$3,$4,$5,'followup.patch','text/plain',$6,160,'stored','original')`,
		supplementID, project, taskID, finalPublisherID, sessionID, strings.Repeat("b", 64))
	sql("DELETE FROM audit_log WHERE field='publish_draft' AND value->>'taskId'=$1", taskID)
	const initialHead = "000000000000000000000000000000000000a003"
	initialPack := projectpublisher.DraftPackID(publisherID, "fixture-draft-1")
	for _, pack := range []struct {
		source, request, head string
		parent                *string
		at                    time.Time
	}{
		{publisherID, "fixture-draft-1", initialHead, nil, time.Date(2025, 2, 3, 8, 1, 0, 0, time.UTC)},
		{finalPublisherID, "fixture-draft-2", pr.HeadSHA, &initialPack, time.Date(2025, 2, 3, 8, 8, 0, 0, time.UTC)},
	} {
		id := projectpublisher.DraftPackID(pack.source, pack.request)
		sql(`INSERT INTO artifact(id,scope,project_id,task_id,execution_id,session_id,name,media_type,content_hash,size,state,role,derived_from_artifact_id,created_at)
			VALUES($1,'prod',$2,$3,$4,$5,$6,$7,$8,100,'stored','diagnostic',$9,$10)`,
			id, project, taskID, pack.source, sessionID, "publishing-"+pack.head+".pack",
			projectpublisher.PackMediaType, sha256hex([]byte(pack.head)), pack.parent, pack.at)
		receipt := doc{"provider": "github", "host": "github.com", "repo": pr.Repo, "taskId": taskID, "projectId": project,
			"branch": pr.Branch, "baseBranch": "main", "headSha": pack.head, "number": pr.Number, "sourceExecutionId": pack.source,
			"sessionId": sessionID, "url": pr.URL, "action": "publish_draft", "state": "OPEN",
			"commandId": appPackCommandID(pack.source, pack.request), "executionId": newID(), "requestId": pack.request}
		sql(`INSERT INTO audit_log(id,target,field,value,project_id,at,actor)
			VALUES($1,$2,'publish_draft',$3,$4,$5,'fixture')`,
			newID(), "publishing:"+pr.Repo, jsonBytes(receipt), project, pack.at)
	}
	sql(`INSERT INTO artifact_copy(artifact_id,store_id,project_id,state,verified_at)
		VALUES($1,'fixture-store',$4,'verified','2025-02-03T08:04:05Z'),($2,'fixture-store',$4,'verified','2025-02-03T08:08:20Z'),
		      ($3,'fixture-store',$4,'verified','2025-02-03T08:01:00Z')`,
		originalID, supplementID, initialPack, project)
}

// A detached review remains attributed by review_task_id. A standalone
// execution joined through an attached conversation retains its original task_id.
func seedPausedLinkedWork(t *testing.T, e *testCoordEnv, project, task, kind string) func() {
	t.Helper()
	sql := func(query string, args ...any) {
		t.Helper()
		lifecycleSQL(t, e, query, args...)
	}
	session, run, command := newID(), newID(), newID()
	sql(`INSERT INTO session(id,project_id,directed_by) VALUES($1,$2,$3)`, session, project, testOwnerEmail)
	if strings.HasPrefix(kind, "detached ") {
		state := strings.TrimPrefix(kind, "detached ")
		sql(`INSERT INTO execution(id,project_id,session_id,review_task_id,kind,state,observation)
			VALUES($1,$2,$3,$4,'agent_run',$5,'confirmed')`, run, project, session, task, state)
		status := "started"
		if state == "succeeded" {
			status = "completed"
		}
		sql(`INSERT INTO command(id,project_id,session_id,execution_id,kind,status,handed_out,payload)
			VALUES($1,$2,$3,$4,'start',$5,true,'{}')`, command, project, session, run, status)
		return func() {
			sql("DELETE FROM command WHERE id=$1", command)
			sql("DELETE FROM execution WHERE id=$1", run)
			sql("DELETE FROM session WHERE id=$1", session)
		}
	}

	sql(`INSERT INTO execution(id,project_id,session_id,kind,state,observation,started_at,ended_at)
		VALUES($1,$2,$3,'agent_run','succeeded','confirmed',now()-interval '2 minutes',now()-interval '1 minute')`, run, project, session)
	id := newID()
	state := "pending"
	initiating := kind == "attached initiating intent"
	if initiating || kind == "attached resolved intent" {
		state = "confirmed"
	}
	sql(`INSERT INTO required_reservation_intent(artifact_id,execution_id,project_id,identity,state,initiating,created_at,initiation_started_at)
		VALUES($1,$2,$3,'{"required":true,"role":"original","name":"fixture-required.md"}',$4,$5,now(),CASE WHEN $5 THEN now() END)`,
		id, run, project, state, initiating)
	var attached contract.SessionTaskAttachReply
	e.opInto(t, "session_task_attach", doc{"sessionId": session, "taskId": task}, e.ownerHeaders(), &attached)
	if attached.SessionId != session || attached.TaskId != task {
		t.Fatalf("attach lost task binding: %+v", attached)
	}
	var unbound, absent bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT task_id IS NULL,NOT EXISTS(SELECT 1 FROM artifact WHERE id=$2)
		FROM execution WHERE id=$1`, run, id).Scan(&unbound, &absent); err != nil || !unbound || !absent {
		t.Fatalf("want historical NULL-task run and intent without artifact: unbound=%t absent=%t err=%v", unbound, absent, err)
	}
	var directTask string
	if kind == "attached run belongs to another task" {
		directTask = newID()
		sql(`INSERT INTO task(id,project_id,title,directed_by) VALUES($1,$2,'Other fixture task',$3)`, directTask, project, testOwnerEmail)
		sql("UPDATE execution SET task_id=$2 WHERE id=$1", run, directTask)
	}
	return func() {
		sql("DELETE FROM required_reservation_intent WHERE artifact_id=$1", id)
		sql("DELETE FROM execution WHERE id=$1", run)
		sql("DELETE FROM session WHERE id=$1", session)
		if directTask != "" {
			sql("DELETE FROM task WHERE id=$1", directTask)
		}
	}
}

type externalDeliveryFixture struct {
	fetches atomic.Int64 // prefetch forge reads
	hang    bool         // prefetch reads never answer
	e       *testCoordEnv
	pr      deliveryMergedPR
	runID   int64
	patchB  string // the delivered head's patch body
	broken  bool
}

// seedExternalDelivery retains the delivery history of an externally delivered change (green PR CI on the delivered
// head, a successful merge-queue run on the merge commit) and serves both heads' patches from a stub forge.
func seedExternalDelivery(t *testing.T, e *testCoordEnv, on bool, pr deliveryMergedPR, receiptHead string) *externalDeliveryFixture {
	t.Helper()
	f := &externalDeliveryFixture{e: e, pr: pr, runID: 990000 + pr.Number%1000, patchB: "@@ -40,3 +40,3 @@\n ctx\n-old\n+new"}
	if !on {
		return f
	}
	lifecycleSQL(t, e, "DELETE FROM delivery_run WHERE (payload->>'pr')::bigint=$1", pr.Number)
	f.putPR(t, pr.HeadSHA)
	f.putRun(t, "success")
	// The stub forge answers the prefetch only; the locked step reads what the prefetch kept (externalForgeRead).
	previousFetch, previousTimeout := externalForgeFetch, externalForgeTimeout
	release := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		externalForgeFetch, externalForgeTimeout = previousFetch, previousTimeout
	})
	externalForgeTimeout = time.Second
	base := strings.Repeat("b", 40)
	externalForgeFetch = func(_ context.Context, _ *App, _, tool string, args map[string]string) ([]byte, error) {
		f.fetches.Add(1)
		switch {
		case tool == "pull_get" && args["number"] == fmt.Sprint(pr.Number):
			return []byte(`{"base":{"sha":"` + base + `"}}`), nil
		case f.hang:
			<-release // ignores its context, like a snapshot publication holding its mutex
			return nil, fmt.Errorf("released")
		case (tool == "compare_commits" || tool == externalDiffTool) && args["base"] == base && f.broken:
			return nil, fmt.Errorf("provider-404")
		case (tool == "compare_commits" || tool == externalDiffTool) && args["base"] == base && (args["head"] == receiptHead || args["head"] == pr.HeadSHA):
			file := ghFile{from: "a.go", to: "a.go", header: []string{"index 1111111..2222222 100644"}, hunks: "@@ -1,3 +1,3 @@\n ctx\n-old\n+new"}
			if args["head"] == pr.HeadSHA {
				file.header, file.hunks = []string{"index 3333333..4444444 100644"}, f.patchB
			}
			cmp, diff := ghRange(file)
			if tool == externalDiffTool {
				return diff, nil
			}
			return cmp, nil
		}
		return nil, fmt.Errorf("unexpected forge read %s %v", tool, args)
	}
	return f
}

func (f *externalDeliveryFixture) putPR(t *testing.T, head string) {
	t.Helper()
	done, release := "2025-02-03T08:25:00Z", f.pr.Release
	f.write(t, "delivery-pr", "delivery-pr:"+fmt.Sprint(f.pr.Number), contract.DeliveryPr{Number: f.pr.Number, HeadSha: head,
		MergeSha: f.pr.MergeSHA, Merged: "2025-02-03T08:30:00Z", PrCiDone: &done, Release: &release,
		Installed: map[string]string{}, Durations: map[string]int64{}})
}

func (f *externalDeliveryFixture) putRun(t *testing.T, conclusion string) {
	t.Helper()
	number := f.pr.Number
	f.write(t, "delivery-run", "delivery-run:"+fmt.Sprint(f.runID), contract.DeliveryRun{Id: f.runID, Attempt: 1, Pr: &number,
		Sha: f.pr.MergeSHA, Conclusion: conclusion, Created: "2025-02-03T08:28:00Z", Url: "https://github.com/taskqorg/fleet/actions/runs/1",
		Jobs: []contract.DeliveryJob{}})
}

func (f *externalDeliveryFixture) write(t *testing.T, kind, id string, v any) {
	t.Helper()
	if err := f.e.appStore.Write(f.e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return dhPut(q, kind, id, v) }); err != nil {
		t.Fatal(err)
	}
}

func (f *externalDeliveryFixture) alter(t *testing.T, change string) {
	t.Helper()
	switch change {
	case "external patch differs":
		f.patchB = "@@ -40,3 +40,3 @@\n ctx\n-old\n+changed after review"
	case "external patch unreadable":
		f.broken = true
	case "external no queue":
		lifecycleSQL(t, f.e, "DELETE FROM delivery_run WHERE (payload->>'pr')::bigint=$1", f.pr.Number)
	case "external queue failed":
		f.putRun(t, "failure")
	case "external CI other head":
		f.putPR(t, strings.Repeat("c", 40))
	}
}

// requireAudit: the confirmation is a separate audit entry beside a copy of the receipt, and the receipt is unchanged.
func (f *externalDeliveryFixture) requireAudit(t *testing.T, taskID, receiptHead string) {
	t.Helper()
	var confirmed, receipts int
	var queueRun int64
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT count(*),max((value->'confirmation'->'verified'->>'queueRun')::bigint)
		FROM audit_log WHERE target='task:'||$1 AND field='external_delivery_confirmed' AND value->'fleetReceipt'->>'headSha'=$2`,
		taskID, receiptHead).Scan(&confirmed, &queueRun); err != nil || confirmed != 1 || queueRun != f.runID {
		t.Fatalf("external confirmation audit = %d run %d, %v; want one entry on run %d", confirmed, queueRun, err, f.runID)
	}
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT count(*) FROM audit_log
		WHERE field='publish_draft' AND value->>'taskId'=$1 AND value->>'headSha'=$2`, taskID, receiptHead).Scan(&receipts); err != nil || receipts != 1 {
		t.Fatalf("Fleet receipt changed: %d, %v", receipts, err)
	}
}
