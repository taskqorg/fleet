package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// The report producer, exact publisher, independent reviewer, confirming
// reporter, and later admitted live verifier are distinct executions.
func TestPausedAcceptanceExplicitSameSessionOriginal(t *testing.T) {
	t.Run("reportless publisher", func(t *testing.T) {
		testPausedAcceptanceExplicitOriginal(t, false)
	})
	t.Run("required glob with successful publisher", func(t *testing.T) {
		testPausedAcceptanceExplicitOriginal(t, true)
	})
}

func testPausedAcceptanceExplicitOriginal(t *testing.T, successfulPublisher bool) {
	t.Helper()
	e := openTestCoordinator(t, false)
	e.opInto(t, "project_create", doc{"id": "fleet", "requestId": "paused-original-fixture", "content": doc{
		"settings": doc{"id": "fleet", "name": "Fleet fixture", "contextFiles": []string{"rules.md"},
			"repos": []doc{{"remote": "https://github.com/taskqorg/fleet.git"}}, "integration": doc{"autoAccept": true}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented same-session original fixture."}},
	}}, e.ownerHeaders(), &doc{})
	e.registerHost(t, "paused-original-fixture-host")
	machine := siteAgentsTestHeaders(t, e)
	sql := func(query string, args ...any) {
		t.Helper()
		lifecycleSQL(t, e, query, args...)
	}
	const (
		task           = "90000000-0000-4000-8000-000000000001"
		session        = "90000000-0000-4000-8000-000000000002"
		producer       = "90000000-0000-4000-8000-000000000003"
		publisher      = "90000000-0000-4000-8000-000000000004"
		confirmer      = "90000000-0000-4000-8000-000000000005"
		reviewer       = "90000000-0000-4000-8000-000000000006"
		reviewSession  = "90000000-0000-4000-8000-000000000007"
		verifier       = "90000000-0000-4000-8000-000000000008"
		cancelled      = "90000000-0000-4000-8000-000000000009"
		original       = "90000000-0000-4000-8000-00000000000a"
		originalHash   = "000000000000000000000000000000000000000000000000000000000000a004"
		originalName   = "backup-report.md"
		delta          = "90000000-0000-4000-8000-00000000000b"
		deltaHash      = "000000000000000000000000000000000000000000000000000000000000a005"
		reviewArtifact = "90000000-0000-4000-8000-00000000000c"
		reviewHash     = "000000000000000000000000000000000000000000000000000000000000a006"
		reviewAudit    = "90000000-0000-4000-8000-00000000000d"
		reviewAt       = "2025-02-03T08:12:00Z"
		initialHead    = "000000000000000000000000000000000000a003"
		finalHead      = "000000000000000000000000000000000000a001"
		mergeHead      = "000000000000000000000000000000000000a002"
		installedAt    = "2025-02-03T10:00:00Z"
		destination    = "Reviewed GitHub pull request and accompanying required report"
		check          = "Confirm the scheduled backup and its completion receipt for the installed fixture revision."
	)
	pr := installedRecoveryTestPR(session, time.Date(2025, 2, 3, 8, 30, 0, 0, time.UTC))
	pr.Number, pr.URL = 424242, "https://github.com/taskqorg/fleet/pull/424242"
	pr.HeadSHA, pr.MergeSHA, pr.ReleaseTarget = finalHead, mergeHead, mergeHead
	pr.Release, pr.DeliveredAt = "v1.250203.7", installedAt
	pr.InstalledOn[0].Version = "1.250203.7"
	key := deliveryCheckKey(task, check, pr)
	requirements := doc{"visualImpact": "nonvisual", "liveCheck": check}
	publisherData := doc{}
	if successfulPublisher {
		requirements["artifacts"] = []string{originalName}
		publisherData["report"] = doc{"outcome": "succeeded"}
	}
	sql(`INSERT INTO task(id,title,state,state_before_pause,project_id,directed_by,result_destination,expected_outcome,completion_requirements)
		VALUES($1,'Fixture backup diagnostic','paused','waiting','fleet',$2,$3,$4,$5)`,
		task, siteAgentsTestActor, destination, "- "+check, jsonBytes(requirements))
	sql(`INSERT INTO session(id,task_id,project_id,directed_by,payload)
		VALUES($1,$2,'fleet',$3,'{}'),($4,NULL,'fleet',$3,$5)`,
		session, task, siteAgentsTestActor, reviewSession, jsonBytes(doc{"access": "read", "branch": false, "role": "reviewer", "reviewHead": finalHead}))
	addRun := func(id, sid string, tid, reviewTask *string, start, end string, data doc) {
		t.Helper()
		sql(`INSERT INTO execution(id,kind,task_id,review_task_id,session_id,project_id,state,observation,directed_by,started_at,ended_at,data)
			VALUES($1,'agent_run',$2,$3,$4,'fleet','succeeded','confirmed',$5,$6,$7,$8)`,
			id, tid, reviewTask, sid, siteAgentsTestActor, start, end, jsonBytes(data))
	}
	addRun(producer, session, ptr(task), nil, "2025-02-03T08:00:00Z", "2025-02-03T08:04:00Z", doc{"requiredArtifacts": []string{originalName}})
	addRun(publisher, session, ptr(task), nil, "2025-02-03T08:06:00Z", "2025-02-03T08:09:00Z", publisherData)
	addRun(reviewer, reviewSession, nil, ptr(task), "2025-02-03T08:09:20Z", "2025-02-03T08:10:10Z", doc{})
	addRun(confirmer, session, ptr(task), nil, "2025-02-03T08:11:00Z", "2025-02-03T08:14:00Z",
		doc{"report": doc{"outcome": "succeeded", "summary": "Verified the retained report and exact reviewed delivery."}})
	sql(`INSERT INTO execution(id,kind,task_id,session_id,project_id,state,observation,directed_by,data)
		VALUES($1,'agent_run',$2,$3,'fleet','cancelled','confirmed',$4,'{"automaticStop":"deadline"}')`,
		cancelled, task, session, siteAgentsTestActor)
	sql(`INSERT INTO command(id,execution_id,session_id,project_id,kind,status,handed_out,payload)
		VALUES('90000000-0000-4000-8000-00000000000e',$1,$2,'fleet','stop','stopped',NULL,'{}')`, cancelled, session)
	gap := doc{"outcome": "failed", "liveCheck": key, "liveCheckGap": "unavailable_evidence",
		"summary": "The scheduled evidence was unavailable during the fixture check."}
	addRun(verifier, session, ptr(task), nil, "2025-02-03T11:00:00Z", "2025-02-03T11:05:00Z", doc{"report": gap})
	sql(`INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline,attempt)
		VALUES($1,$2,'fleet',$3,'2025-02-03T11:30:00Z',1)`, key, task, verifier)
	sql(`INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key,stage_since)
		VALUES($1,'fleet',$2,$3,$4)`, task, jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: true}), key, installedAt)
	sql(`INSERT INTO artifact(id,scope,project_id,task_id,execution_id,name,media_type,content_hash,size,state,role,required,created_at)
		VALUES($1,'prod','fleet',$2,$3,$4,'text/markdown; charset=utf-8',$5,120,'stored','original',true,'2025-02-03T08:03:00Z'),
		      ($6,'prod','fleet',$2,$7,'followup.patch','text/plain',$8,160,'stored','original',false,'2025-02-03T08:08:10Z'),
		      ($9,'prod','fleet',$2,$10,'review-reply.md','text/markdown; charset=utf-8',$11,96,'stored','original',false,'2025-02-03T08:10:20Z')`,
		original, task, producer, originalName, originalHash, delta, publisher, deltaHash, reviewArtifact, reviewer, reviewHash)
	sql(`INSERT INTO store(id,host_id,bucket,endpoint,state)
		VALUES('fixture-store','paused-original-fixture-host','fleet','http://invalid.test','reachable')`)
	sql(`INSERT INTO artifact_copy(artifact_id,store_id,project_id,state,verified_at)
		VALUES($1,'fixture-store','fleet','verified','2025-02-03T08:03:10Z'),
		      ($2,'fixture-store','fleet','verified','2025-02-03T08:08:20Z'),
		      ($3,'fixture-store','fleet','verified','2025-02-03T08:10:20Z')`, original, delta, reviewArtifact)
	for _, pub := range []struct{ source, head, at string }{
		{producer, initialHead, "2025-02-03T08:01:00Z"},
		{publisher, finalHead, "2025-02-03T08:08:00Z"},
	} {
		receipt := doc{"provider": "github", "host": "github.com", "repo": pr.Repo, "projectId": "fleet", "taskId": task,
			"sourceExecutionId": pub.source, "number": pr.Number, "branch": pr.Branch, "baseBranch": "main", "headSha": pub.head,
			"state": "OPEN", "url": pr.URL, "sessionId": session}
		sql(`INSERT INTO audit_log(id,target,field,value,project_id,at,actor)
			VALUES($1,$2,'publish_draft',$3,'fleet',$4,$5)`,
			newID(), "publishing:"+pr.Repo, jsonBytes(receipt), pub.at, "execution:"+pub.source)
	}
	review := doc{"provider": "github", "host": "github.com", "repo": pr.Repo, "taskId": task, "branch": pr.Branch,
		"headSha": finalHead, "number": pr.Number, "sourceExecutionId": confirmer, "sessionId": session, "independent": true,
		"artifactId": reviewArtifact, "artifactSha256": reviewHash, "reviewExecutionId": reviewer}
	sql(`INSERT INTO audit_log(id,target,field,value,project_id,at,actor)
		VALUES($1,$2,'code-review',$3,'fleet',$4,$5)`,
		reviewAudit, "forge:"+pr.Repo+":"+finalHead, jsonBytes(review), reviewAt, "execution:"+confirmer)

	requirement := requirementID(check)
	var attached contract.TaskDetail
	attach := doc{
		"taskId": task, "observed": "Fixture scheduled backup, completion receipt, and installed revision verified.",
		"checkedAt": "2025-02-05T10:00:00Z", "installedVersion": "v1.250203.7 (verified fixture revision)",
		"outcome": "affirmative", "complete": true,
	}
	if successfulPublisher {
		attach["requirementIds"] = []string{requirement}
	}
	e.opInto(t, "task_live_check_attach", attach, e.ownerHeaders(), &attached)
	if len(attached.LiveCheckAttestations) != 1 || !attached.LiveCheckAttestations[0].Counted {
		t.Fatalf("expected exact counted fixture attestation: %+v", attached.LiveCheckAttestations)
	}
	attestation := attached.LiveCheckAttestations[0].Id

	workSnapshot := func(withWake bool) string {
		t.Helper()
		var state string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `WITH scoped_runs AS (
					SELECT id,state,started_at,ended_at FROM execution
					WHERE task_id=$1 OR review_task_id=$1 OR session_id=$2
						OR (task_id IS NULL AND session_id IN (SELECT id FROM session WHERE task_id=$1))
				) SELECT jsonb_build_array(
			(SELECT jsonb_agg(jsonb_build_array(id,state,started_at,ended_at) ORDER BY id) FROM scoped_runs),
			(SELECT jsonb_agg(jsonb_build_array(id,status,handed_out) ORDER BY id) FROM command WHERE session_id=$2 OR execution_id IN
				(SELECT id FROM scoped_runs)),
			(SELECT jsonb_agg(jsonb_build_array(id,state) ORDER BY id) FROM queued_message WHERE task_id=$1 OR session_id=$2),
			CASE WHEN $3::boolean THEN (SELECT jsonb_agg(jsonb_build_array(id,revision,disposition,attempts) ORDER BY id) FROM task_wake WHERE task_id=$1) END,
			(SELECT jsonb_agg(jsonb_build_array(field,value) ORDER BY seq) FROM audit_log WHERE target='task:'||$1 AND field LIKE 'run-budget%'),
			(SELECT jsonb_agg(jsonb_build_array(artifact_id,state,initiating) ORDER BY artifact_id) FROM required_reservation_intent
				WHERE execution_id IN (SELECT id FROM scoped_runs))
		)::text`, task, session, withWake).Scan(&state); err != nil {
			t.Fatal(err)
		}
		var budget int64
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
			budget, err = taskRunBudgetCount(q, task, false)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%s budget=%d", state, budget)
	}
	before := workSnapshot(true)
	requireNoWork := func() {
		t.Helper()
		if after := workSnapshot(true); after != before {
			t.Fatalf("offer or settlement changed dispatch work or budget: before %s, after %s", before, after)
		}
	}
	read := func() contract.TaskDetail {
		t.Helper()
		var detail contract.TaskDetail
		e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &detail)
		return detail
	}
	requireRefused := func(t *testing.T, op string, input doc, retainedOffer string) string {
		t.Helper()
		status, body := e.post(t, "/api/ops/"+op, jsonBytes(input), e.ownerHeaders())
		if status != 409 {
			t.Fatalf("%s = %d %s, want conflict", op, status, body)
		}
		t.Logf("%s: %s", op, body)
		detail := read()
		var offerID string
		if detail.DeliveredResult != nil {
			offerID = detail.DeliveredResult.ResultId
		}
		if detail.State != "paused" || detail.AcceptedAt != nil || offerID != retainedOffer {
			t.Fatalf("refusal changed task: state=%s accepted=%v offer=%s want=%s", detail.State, detail.AcceptedAt, offerID, retainedOffer)
		}
		requireNoWork()
		return body
	}

	const offerOp, acceptOp = "task_request_acceptance", "task_accept"
	selected := doc{"taskId": task, "artifactIds": []string{original}}
	requireRefused(t, offerOp, doc{"taskId": task}, "")
	requireRefused(t, offerOp, doc{"taskId": task, "artifactIds": []string{}}, "")
	requireRefused(t, offerOp, doc{"taskId": task, "artifactIds": []string{delta}}, "")
	requireRefused(t, offerOp, doc{"taskId": task, "artifactIds": []string{original, delta}}, "")

	setReview := func(field string, value any) {
		t.Helper()
		sql(`UPDATE audit_log SET value=jsonb_set(value,ARRAY[$2]::text[],$3) WHERE id=$1`, reviewAudit, field, jsonBytes(value))
	}
	for _, tc := range []struct {
		field       string
		wrong, good any
	}{
		{"headSha", initialHead, finalHead},
		{"sourceExecutionId", publisher, confirmer},
		{"artifactSha256", deltaHash, reviewHash},
		{"artifactId", newID(), reviewArtifact},
		{"independent", false, true},
	} {
		t.Run("invalid offer review "+tc.field, func(t *testing.T) {
			setReview(tc.field, tc.wrong)
			requireRefused(t, offerOp, selected, "")
			setReview(tc.field, tc.good)
		})
	}
	sql("UPDATE audit_log SET at='2025-02-03T08:15:00Z' WHERE id=$1", reviewAudit)
	requireRefused(t, offerOp, selected, "")
	sql("UPDATE audit_log SET at=$2 WHERE id=$1", reviewAudit, reviewAt)
	sql("UPDATE execution SET session_id=$2 WHERE id=$1", producer, reviewSession)
	requireRefused(t, offerOp, selected, "")
	sql("UPDATE execution SET session_id=$2 WHERE id=$1", producer, session)
	sql("UPDATE artifact SET required=true WHERE id=$1", delta)
	requireRefused(t, offerOp, selected, "")
	sql("UPDATE artifact SET required=false WHERE id=$1", delta)
	sql(`UPDATE task SET completion_requirements=jsonb_set(completion_requirements,'{artifacts}','["*.*"]') WHERE id=$1`, task)
	if body := requireRefused(t, offerOp, selected, ""); !strings.Contains(body, "Other original evidence") {
		t.Fatalf("another execution's original matching a mandatory glob escaped its guard: %s", body)
	}
	sql(`UPDATE task SET completion_requirements=$2 WHERE id=$1`, task, jsonBytes(requirements))
	unowned := newID()
	sql(`INSERT INTO artifact(id,scope,project_id,task_id,name,media_type,content_hash,size,state,role,required)
		VALUES($1,'prod','fleet',$2,'unbound-required-original.md','text/markdown',$3,8,'stored','original',true)`,
		unowned, task, sha256hex([]byte("invented")))
	requireRefused(t, offerOp, selected, "")
	sql("DELETE FROM artifact WHERE id=$1", unowned)
	if successfulPublisher {
		sql(`UPDATE execution SET data=data||'{"requiredArtifacts":["pending-publisher-original.md"]}' WHERE id=$1`, publisher)
		requireRefused(t, offerOp, selected, "")
		sql("UPDATE execution SET data=$2 WHERE id=$1", publisher, jsonBytes(publisherData))
	}

	for _, mode := range []string{"detached running", "attached pending intent", "attached initiating intent"} {
		cleanup := seedPausedLinkedWork(t, e, "fleet", task, mode)
		before = workSnapshot(true)
		requireRefused(t, offerOp, selected, "")
		cleanup()
	}
	seedPausedLinkedWork(t, e, "fleet", task, "detached succeeded")
	seedPausedLinkedWork(t, e, "fleet", task, "attached resolved intent")
	seedPausedLinkedWork(t, e, "fleet", task, "attached run belongs to another task")
	before = workSnapshot(true)

	var offered contract.TaskDetail
	e.opInto(t, offerOp, selected, machine, &offered)
	offer := offered.DeliveredResult
	if offer == nil || offer.ResultId == "" || deref(offer.ExecutionId) != confirmer || !slices.Equal(offer.ArtifactIds, []string{original}) ||
		offered.State != "paused" || offered.AcceptedAt != nil || !offer.CanSettle {
		t.Fatalf("expected explicit confirmer-backed paused offer for original: state=%s accepted=%v offer=%+v", offered.State, offered.AcceptedAt, offer)
	}
	wantRequirement := reqOpen
	if successfulPublisher {
		wantRequirement = reqSatisfied
	}
	if len(offered.Requirements) != 1 || offered.Requirements[0].Id != requirement ||
		offered.Requirements[0].Disposition != wantRequirement {
		t.Fatalf("initial offer requirement: got %+v, want %s in %s", offered.Requirements, requirement, wantRequirement)
	}
	requireNoWork()
	var reviewSeq int64
	var rawSources json.RawMessage
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT seq FROM audit_log WHERE id=$2), delivered_result->'pausedSources'
		FROM task WHERE id=$1`, task, reviewAudit).Scan(&reviewSeq, &rawSources); err != nil {
		t.Fatal(err)
	}
	wantSources := pausedResultSources{
		PublisherID: publisher, ConfirmedBy: confirmer, ProducerID: producer, ReviewSourceID: confirmer, ReviewExecution: reviewer,
		ReviewSequence: reviewSeq, ReviewArtifactID: reviewArtifact, ReviewSHA256: reviewHash,
		Originals: []pausedOriginal{{ID: original, SHA256: originalHash, Size: 120}},
	}
	requireSources := func(stage string, raw json.RawMessage) {
		t.Helper()
		var got pausedResultSources
		if err := json.Unmarshal(raw, &got); err != nil || !reflect.DeepEqual(got, wantSources) {
			t.Fatalf("%s sources = %+v, %v, want %+v", stage, got, err, wantSources)
		}
	}
	requireSources("stored offer", rawSources)
	var repeatedOffer contract.TaskDetail
	e.opInto(t, offerOp, selected, machine, &repeatedOffer)
	if repeat := repeatedOffer.DeliveredResult; repeat == nil || repeat.ResultId != offer.ResultId {
		t.Fatalf("same request replaced the offer: %+v", repeatedOffer.DeliveredResult)
	}
	accept := doc{"taskId": task, "resultId": offer.ResultId}
	for _, mode := range []string{"detached running", "attached pending intent", "attached initiating intent"} {
		cleanup := seedPausedLinkedWork(t, e, "fleet", task, mode)
		before = workSnapshot(true)
		requireRefused(t, acceptOp, accept, offer.ResultId)
		cleanup()
	}
	before = workSnapshot(true)
	requireRefused(t, acceptOp, doc{"taskId": task, "resultId": offer.ResultId, "artifactIds": []string{delta}}, offer.ResultId)
	outsider := e.ownerHeaders()
	outsider["X-Fleet-Person"] = "outsider@trial.test"
	if status, body := e.post(t, "/api/ops/"+acceptOp, jsonBytes(accept), outsider); status != 403 && status != 404 {
		t.Fatalf("settlement without project access = %d %s", status, body)
	}
	requireNoWork()

	for _, tc := range []struct {
		name, change, restore string
		args, restoreArgs     []any
	}{
		{
			name: "original producer changed", change: "UPDATE artifact SET execution_id=$2 WHERE id=$1",
			args: []any{original, publisher}, restore: "UPDATE artifact SET execution_id=$2 WHERE id=$1", restoreArgs: []any{original, producer},
		},
		{
			name: "original bytes changed", change: "UPDATE artifact SET content_hash=$2 WHERE id=$1",
			args: []any{original, deltaHash}, restore: "UPDATE artifact SET content_hash=$2 WHERE id=$1", restoreArgs: []any{original, originalHash},
		},
		{
			name: "original deleted", change: "UPDATE artifact SET state='deleted',deleted_at=now() WHERE id=$1",
			args: []any{original}, restore: "UPDATE artifact SET state='stored',deleted_at=NULL WHERE id=$1", restoreArgs: []any{original},
		},
		{
			name: "copy unavailable", change: "UPDATE artifact_copy SET state='failed' WHERE artifact_id=$1",
			args: []any{original}, restore: "UPDATE artifact_copy SET state='verified' WHERE artifact_id=$1", restoreArgs: []any{original},
		},
		{
			name: "review original purged", change: "UPDATE artifact SET state='deleted',deleted_at=now() WHERE id=$1",
			args: []any{reviewArtifact}, restore: "UPDATE artifact SET state='stored',deleted_at=NULL WHERE id=$1",
			restoreArgs: []any{reviewArtifact},
		},
		{
			name: "confirming report revoked", change: `UPDATE execution SET data=jsonb_set(data,'{report,outcome}','"failed"') WHERE id=$1`,
			args: []any{confirmer}, restore: `UPDATE execution SET data=jsonb_set(data,'{report,outcome}','"succeeded"') WHERE id=$1`, restoreArgs: []any{confirmer},
		},
		{
			name: "live proof withdrawn", change: "UPDATE task_live_check_attestation SET complete=false WHERE id=$1",
			args: []any{attestation}, restore: "UPDATE task_live_check_attestation SET complete=true WHERE id=$1", restoreArgs: []any{attestation},
		},
		{
			name: "required brief changed", change: "UPDATE task SET expected_outcome=expected_outcome||chr(10)||'- Verify a separate target.' WHERE id=$1",
			args: []any{task}, restore: "UPDATE task SET expected_outcome=$2 WHERE id=$1", restoreArgs: []any{task, "- " + check},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lifecycleSQL(t, e, tc.change, tc.args...)
			t.Cleanup(func() { lifecycleSQL(t, e, tc.restore, tc.restoreArgs...) })
			requireRefused(t, acceptOp, accept, offer.ResultId)
		})
	}
	replacement := newID()
	sql(`INSERT INTO audit_log(id,target,field,value,project_id,at,actor)
		SELECT $2,target,field,value,project_id,at,actor FROM audit_log WHERE id=$1`, reviewAudit, replacement)
	requireRefused(t, acceptOp, accept, offer.ResultId)
	requireRefused(t, offerOp, selected, offer.ResultId)
	sql("DELETE FROM audit_log WHERE id=$1", replacement)
	sql("UPDATE artifact SET content_hash=$2 WHERE id=$1", reviewArtifact, deltaHash)
	setReview("artifactSha256", deltaHash)
	requireRefused(t, acceptOp, accept, offer.ResultId)
	sql("UPDATE artifact SET content_hash=$2 WHERE id=$1", reviewArtifact, reviewHash)
	setReview("artifactSha256", reviewHash)
	revoked := newID()
	sql(`INSERT INTO audit_log(id,target,field,value,project_id,at,actor)
		SELECT $2,target,field,jsonb_set(value,'{independent}','false'),project_id,now(),actor FROM audit_log WHERE id=$1`,
		reviewAudit, revoked)
	requireRefused(t, acceptOp, accept, offer.ResultId)
	sql("DELETE FROM audit_log WHERE id=$1", revoked)
	sql("UPDATE task_delivery_result SET stage_since='2025-02-05T10:30:00Z' WHERE task_id=$1", task)
	requireRefused(t, acceptOp, accept, offer.ResultId)
	sql("UPDATE task_delivery_result SET stage_since=$2 WHERE task_id=$1", task, installedAt)

	var oldOfferID, newOfferID string
	if !successfulPublisher {
		oldOfferID = offer.ResultId
		var oldRows json.RawMessage
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT requirement_rows FROM task WHERE id=$1", task).Scan(&oldRows); err != nil {
			t.Fatal(err)
		}
		sql(`UPDATE task SET requirement_rows=jsonb_set(requirement_rows,'{0,disposition}','"satisfied"') WHERE id=$1`, task)
		requireRefused(t, offerOp, selected, oldOfferID)
		sql("UPDATE task SET requirement_rows=$2 WHERE id=$1", task, oldRows)

		admissionBefore := workSnapshot(false)
		var freshCheck contract.TaskDetail
		e.opInto(t, "task_live_check_attach", doc{
			"taskId": task, "observed": "Fixture later independent readback confirms the same scheduled proof and installation.",
			"checkedAt": "2025-02-05T11:00:00Z", "installedVersion": "v1.250203.7 (verified fixture revision)",
			"outcome": "affirmative", "complete": true, "requirementIds": []string{requirement},
		}, e.ownerHeaders(), &freshCheck)
		i := slices.IndexFunc(freshCheck.LiveCheckAttestations, func(a contract.TaskLiveCheckAttestation) bool {
			return a.Counted && a.Id != attestation
		})
		if i < 0 || len(freshCheck.Requirements) != 1 || freshCheck.Requirements[0].Id != requirement ||
			freshCheck.Requirements[0].Disposition != reqSatisfied {
			t.Fatalf("fresh attestation must satisfy the same requirement: checks=%+v requirements=%+v",
				freshCheck.LiveCheckAttestations, freshCheck.Requirements)
		}
		attestation = freshCheck.LiveCheckAttestations[i].Id
		if after := workSnapshot(false); after != admissionBefore {
			t.Fatalf("attaching fresh proof changed admission or budget: before %s, after %s", admissionBefore, after)
		}
		// Attaching fresh proof schedules a task wake. No offer or settlement may add one.
		before = workSnapshot(true)
		requireRefused(t, acceptOp, accept, oldOfferID)
		sql("UPDATE task SET expected_outcome=$2 WHERE id=$1", task, strings.Join([]string{"- " + check, "- Verify a separate fixture target."}, "\n"))
		requireRefused(t, offerOp, selected, oldOfferID)
		sql("UPDATE task SET expected_outcome=$2 WHERE id=$1", task, "- "+check)
		var refreshed contract.TaskDetail
		e.opInto(t, offerOp, selected, machine, &refreshed)
		offer = refreshed.DeliveredResult
		if offer == nil || offer.ResultId == "" || offer.ResultId == oldOfferID ||
			deref(offer.ExecutionId) != confirmer || !slices.Equal(offer.ArtifactIds, []string{original}) ||
			refreshed.State != "paused" || refreshed.AcceptedAt != nil {
			t.Fatalf("expected fresh offer for the same result after a new live proof: %+v", offer)
		}
		newOfferID = offer.ResultId
		requireNoWork()
		requireRefused(t, acceptOp, accept, newOfferID)
		accept = doc{"taskId": task, "resultId": newOfferID}
	}

	var accepted contract.TaskDetail
	e.opInto(t, acceptOp, accept, e.ownerHeaders(), &accepted)
	if accepted.State != "completed" || accepted.AcceptedAt == nil || deref(accepted.AcceptedBy) != testOwnerEmail ||
		!slices.Equal(accepted.AcceptedArtifactIds, []string{original}) || accepted.AcceptanceEvidence == nil ||
		accepted.AcceptanceEvidence.Actor != testOwnerEmail || accepted.AcceptanceEvidence.AutomaticBy != nil ||
		deref(accepted.AcceptanceEvidence.ResultId) != offer.ResultId {
		t.Fatalf("acceptance lost exact selection or actor: state=%s at=%v artifacts=%v evidence=%+v",
			accepted.State, accepted.AcceptedAt, accepted.AcceptedArtifactIds, accepted.AcceptanceEvidence)
	}
	for _, source := range []string{producer, publisher, confirmer, finalHead, mergeHead, attestation} {
		if !strings.Contains(strings.Join(accepted.AcceptanceEvidence.Checked, "\n"), source) {
			t.Fatalf("acceptance evidence omits %s: %+v", source, accepted.AcceptanceEvidence)
		}
	}
	requireNoWork()
	var replay contract.TaskDetail
	e.opInto(t, acceptOp, accept, e.ownerHeaders(), &replay)
	if replay.State != "completed" || deref(replay.AcceptedAt) != deref(accepted.AcceptedAt) ||
		!slices.Equal(replay.AcceptedArtifactIds, accepted.AcceptedArtifactIds) {
		t.Fatalf("replay changed accepted result: %+v", replay.AcceptanceEvidence)
	}
	requireNoWork()

	var keptProducer string
	var offers, settlements, reoffers, reopens int
	var replacedID, replacementID string
	var acceptedSources, auditedOffer, auditedSettlement json.RawMessage
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT a.execution_id,
		(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='paused_result_offered'),
		(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='paused_result_accepted'),
		(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='paused_result_reoffered'),
		(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='result_reopened'),
		coalesce((SELECT previous->>'resultId' FROM audit_log WHERE target='task:'||$1 AND field='paused_result_reoffered' ORDER BY seq DESC LIMIT 1),''),
		coalesce((SELECT value->>'resultId' FROM audit_log WHERE target='task:'||$1 AND field='paused_result_reoffered' ORDER BY seq DESC LIMIT 1),''),
		(SELECT acceptance_evidence#>'{pausedAcceptance,sources}' FROM task WHERE id=$1),
		(SELECT value->'pausedSources' FROM audit_log WHERE target='task:'||$1 AND field='paused_result_offered' ORDER BY seq DESC LIMIT 1),
		(SELECT previous->'pausedSources' FROM audit_log WHERE target='task:'||$1 AND field='paused_result_accepted' ORDER BY seq DESC LIMIT 1)
		FROM artifact a WHERE a.id=$2 AND a.content_hash=$3 AND a.state='stored'`,
		task, original, originalHash).Scan(&keptProducer, &offers, &settlements, &reoffers, &reopens, &replacedID, &replacementID,
		&acceptedSources, &auditedOffer, &auditedSettlement); err != nil || keptProducer != producer || offers != 1 || settlements != 1 {
		t.Fatalf("after replay original producer=%s offer audits=%d settlement audits=%d err=%v", keptProducer, offers, settlements, err)
	}
	wantReoffers := 0
	if oldOfferID != "" {
		wantReoffers = 1
	}
	if reoffers != wantReoffers || reopens != 0 || replacedID != oldOfferID || replacementID != newOfferID {
		t.Fatalf("refresh audit mismatch: reoffers=%d reopens=%d old=%q new=%q", reoffers, reopens, replacedID, replacementID)
	}
	requireSources("stored acceptance", acceptedSources)
	requireSources("offer audit", auditedOffer)
	requireSources("settlement audit", auditedSettlement)
}
