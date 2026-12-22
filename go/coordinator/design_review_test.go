package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
	"github.com/jackc/pgx/v5/pgconn"
)

// Requirement: a designer offers retained originals and only the owner chooses an active revision.
// A missing photo, concurrent replacement or retry must never turn a different option into an approval.
func TestDesignReviewOwnerRoundTrip(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	const project = "fleet"
	var publicationSettings projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "design-publisher-project", "id": project, "content": doc{
		"settings": doc{"id": project, "name": "Fleet", "contextFiles": []string{"rules.md"}, "execution": doc{"forge": true},
			"repos": []doc{{"id": "main", "remote": "https://github.com/" + projectpublisher.Repo}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented design publishing fixture."}},
	}}, e.ownerHeaders(), &publicationSettings)
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Compare a design", "projectId": project, "completionRequirements": doc{"acceptance": "human", "visualImpact": "nonvisual"}}, e.ownerHeaders(), &task)
	e.opInto(t, "task_update", doc{"taskId": task.Id, "visualImpact": "unknown"}, e.ownerHeaders(), &task)
	checkStage := func(want contract.TaskVisualStage) {
		t.Helper()
		var got contract.TaskDetail
		e.opInto(t, "task_get", doc{"taskId": task.Id}, e.ownerHeaders(), &got)
		if got.VisualStage == nil || *got.VisualStage != want {
			t.Fatalf("visual stage: got %v, want %q", got.VisualStage, want)
		}
	}
	checkStage(contract.TaskVisualStageDesign)
	if designImpactOf(task.CompletionRequirements) != "unknown" || jsonPathString(task.CompletionRequirements, "acceptance") != "human" {
		t.Fatalf("enrollment did not preserve the existing task requirements: %s", task.CompletionRequirements)
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": task.Id, "visualImpact": "nonvisual"}, e.ownerHeaders()); code != 409 {
		t.Fatalf("design enrollment weakened: %d", code)
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": task.Id, "visualImpact": "minor-ui"}, e.ownerHeaders()); code != 409 {
		t.Fatalf("full design switched to fast-track: %d", code)
	}
	eid, sid := newID(), newID()
	e.registerHost(t, "design-host")
	exec("INSERT INTO session (id,project_id,task_id,directed_by) VALUES ($1,$2,$3,$4)", sid, project, task.Id, testOwnerEmail)
	payload := doc{"taskId": task.Id, "agentConfig": doc{"id": "codex-designer"}, "projectSnapshot": doc{"settings": doc{"repos": []doc{{"id": "fleet", "remote": "https://github.com/taskqorg/fleet.git"}}}}}
	exec("INSERT INTO execution (id,kind,state,host_id,project_id,session_id,task_id,harness,started_at,data,observation,config_ref) VALUES ($1,'agent_run','running','design-host',$2,$3,$4,'codex',now(),$5,'confirmed','{}')", eid, project, sid, task.Id, jsonBytes(payload))
	objects := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := objects[filepath.Base(r.URL.Path)]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	old := storeSecretsDir
	storeSecretsDir = t.TempDir()
	t.Cleanup(func() { storeSecretsDir = old })
	if err := os.WriteFile(filepath.Join(storeSecretsDir, "design-store.key"), []byte(`{"accessKeyId":"test","secretAccessKey":"test"}`), 0600); err != nil {
		t.Fatal(err)
	}
	exec("INSERT INTO store (id,host_id,bucket,endpoint,state) VALUES ('design-store','design-host','fleet',$1,'reachable')", srv.URL)
	retain := func(mime string, b []byte) string {
		id := newID()
		hash := sha256hex(b)
		objects[hash] = b
		exec("INSERT INTO artifact (id,project_id,scope,content_hash,size,media_type,name,task_id,execution_id,state) VALUES ($1,$2,'prod',$3,$4,$5,$1,$6,$7,'stored')", id, project, hash, len(b), mime, task.Id, eid)
		exec("INSERT INTO artifact_copy (artifact_id,store_id,project_id,state) VALUES ($1,'design-store',$2,'verified')", id, project)
		return id
	}
	recipe := doc{"version": 1, "scene": "pages/history/events", "state": "default", "path": "/history", "landmark": "main", "clock": 123, "timeZone": "UTC", "locale": "en-US", "dpr": 1, "reducedMotion": true, "css": strings.Repeat("c", 64), "inputs": []doc{{"path": "source.tsx", "sha256": strings.Repeat("d", 64)}}}
	var matrix []doc
	for _, m := range designMatrix {
		matrix = append(matrix, doc{"viewport": m.viewport, "theme": m.theme, "width": m.width, "height": m.height})
	}
	recipe["matrix"] = matrix
	var binding designRecipe
	if err := json.Unmarshal(jsonBytes(recipe), &binding); err != nil {
		t.Fatal(err)
	}
	digest := binding.Digest()
	recipe["digest"] = digest
	recipe["html"] = strings.Repeat("b", 64)
	c := contract.DesignReviewCase{ScopeKey: "pages/history/events:default", Recipe: digest, RecipeArtifactId: retain("application/json", jsonBytes(recipe))}
	for i, m := range designMatrix {
		img := image.NewPaletted(image.Rect(0, 0, m.width, m.height), color.Palette{color.Gray{Y: uint8(i)}})
		var b bytes.Buffer
		if err := png.Encode(&b, img); err != nil {
			t.Fatal(err)
		}
		c.Frames = append(c.Frames, contract.DesignReviewFrame{Viewport: m.viewport, Theme: m.theme, ArtifactId: retain("image/png", b.Bytes()), Sha256: sha256hex(b.Bytes()), Critique: "The event rows and filters are visible."})
	}
	// A publisher must wait for a first in-flight design offer even before a prior question exists.
	hold, err := e.ownerStore.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback(e.ctx)
	if _, err := hold.Exec(e.ctx, "SELECT 1 FROM task WHERE id=$1 FOR UPDATE", task.Id); err != nil {
		t.Fatal(err)
	}
	err = e.appStore.Write(e.ctx, &Request{app: e.app}, nil, func(q *Request) error {
		if _, err := q.tx.Exec(q.ctx(), "SET LOCAL lock_timeout='75ms'"); err != nil {
			return err
		}
		_, _, err := activeDesignOffer(q, task.Id)
		return err
	})
	var locked *pgconn.PgError
	if !errors.As(err, &locked) || locked.Code != "55P03" {
		t.Fatalf("admission did not wait for enrollment: %v", err)
	}
	if err := hold.Rollback(e.ctx); err != nil {
		t.Fatal(err)
	}
	err = e.appStore.Write(e.ctx, &Request{app: e.app}, nil, func(q *Request) error {
		_, _, err := claimDesignInputs(q, task.Id, newID(), newID(), "github.com/taskqorg/fleet")
		return err
	})
	var pending *designBuildWait
	if !errors.As(err, &pending) {
		t.Fatalf("writer admitted before the first offer: %v", err)
	}
	r := contract.DesignOfferRequest{Repository: "github.com/taskqorg/fleet", RequestId: "first", WalkArtifactId: retain("text/markdown", []byte("Observed task filter")), Options: []contract.DesignReviewOption{{Key: "A", Label: "Shared history", SourceArtifactId: retain("application/zip", []byte("test source object")), Cases: []contract.DesignReviewCase{c}}}}
	var offer contract.DesignOfferReply
	submit := func() error {
		return e.appStore.Write(e.ctx, &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail), agent: "execution:" + eid}, nil, func(q *Request) error { var err error; offer, err = createDesignOffer(q, &r); return err })
	}
	if err := submit(); err != nil {
		t.Fatal(err)
	}
	checkStage(contract.TaskVisualStageDesignReview)
	var review contract.DesignOfferReply
	e.opInto(t, "design_review_get", doc{"taskId": task.Id}, e.ownerHeaders(), &review)
	if review.State != "open" || review.QuestionId != offer.QuestionId || review.Digest != offer.Digest || review.Selected != nil {
		t.Fatalf("unanswered sealed offer read back as %+v", review)
	}
	id := offer.QuestionId
	checkEligibility := func(want string) {
		t.Helper()
		var list contract.QuestionsListReply
		e.opInto(t, "questions_list", doc{"questionId": id}, e.ownerHeaders(), &list)
		if len(list.Questions) != 1 || deref(list.Questions[0].AnswerEligibility) != want {
			t.Fatalf("design decision eligibility: got %+v, want %q", list.Questions, want)
		}
	}
	checkEligibility("eligible")
	observedFrame := c.Frames[0]
	exec("UPDATE artifact SET content_hash=$1 WHERE id=$2", strings.Repeat("e", 64), observedFrame.ArtifactId)
	checkEligibility("rework-only")
	exec("UPDATE artifact SET content_hash=$1 WHERE id=$2", observedFrame.Sha256, observedFrame.ArtifactId)
	checkEligibility("eligible")
	if err := submit(); err != nil || offer.QuestionId != id {
		t.Fatalf("retry: %v %s", err, offer.QuestionId)
	}
	r.RequestId = "second"
	r.Replaces = &id
	if err := submit(); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/questions_answer", doc{"questionId": id, "answer": "A"}, e.ownerHeaders()); code != 409 {
		t.Fatalf("old question %d", code)
	}
	id = offer.QuestionId
	bad := func(actor *Person, agent, answer string) error {
		return e.appStore.Write(e.ctx, &Request{app: e.app, person: actor, agent: agent}, nil, func(q *Request) error { _, err := answerQuestion(q, id, answer, "bot", nil); return err })
	}
	if err := bad(e.app.peopleSnapshot().person(testOwnerEmail), "execution:"+eid, "A"); err == nil {
		t.Fatal("designer selected an option")
	}
	if err := bad(&Person{Email: "writer@trial.test", Grants: []personGrant{{"project", "elsewhere"}}}, "", "A"); err == nil {
		t.Fatal("actor without a project grant selected an option")
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/questions_answer", doc{"questionId": id, "answer": "accepted"}, e.ownerHeaders()); code != 400 {
		t.Fatalf("task acceptance %d", code)
	}
	builder, builderSession := newID(), newID()
	const builderHost = projectpublisher.Executor
	const native = "invented-native-writer"
	e.registerHost(t, builderHost)
	exec("INSERT INTO session (id,project_id,task_id,directed_by,payload) VALUES ($1,$2,$3,$4,$5)", builderSession, project, task.Id, testOwnerEmail, jsonBytes(doc{"nativeSessionId": native}))
	addBuilder := func(id string) {
		exec("INSERT INTO execution (id,kind,state,host_id,project_id,session_id,task_id,harness,started_at,data,observation,config_ref) VALUES ($1,'agent_run','running',$5,$2,$3,$4,'codex',now(),'{}','confirmed','{}')", id, project, builderSession, task.Id, builderHost)
	}
	addBuilder(builder)
	write := func(fn func(q *Request) error) error {
		return e.appStore.Write(e.ctx, &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail)}, nil, fn)
	}
	claim := func(id string) error {
		return write(func(q *Request) error {
			_, _, err := claimDesignInputs(q, task.Id, id, newID(), r.Repository)
			return err
		})
	}
	if err := claim(builder); err == nil {
		t.Fatal("writer started before selection")
	}
	if code, body := e.callJSON(t, "POST", "/api/ops/questions_answer", doc{"questionId": id, "answer": "A"}, e.ownerHeaders()); code != 200 {
		t.Fatalf("owner choice %d %v", code, body)
	}
	checkStage(contract.TaskVisualStageImplement)
	exec("UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1", builder)
	if err := write(func(q *Request) error {
		_, err := acceptanceResult(q, task.Id, false, false, false)
		return err
	}); err == nil {
		t.Fatal("successful run without design admission became an eligible result")
	}
	checkStage(contract.TaskVisualStageImplement)
	exec("UPDATE execution SET state='running', ended_at=NULL WHERE id=$1", builder)
	e.opInto(t, "design_review_get", doc{"taskId": task.Id}, e.ownerHeaders(), &review)
	if review.State != "selected" || deref(review.Selected) != "A" || deref(review.Owner) != testOwnerEmail || review.Digest != offer.Digest {
		t.Fatal("different selection")
	}
	ordinary := contract.InputArtifact{ArtifactId: "invented-ordinary-input", Path: "upstream/empty"}
	seenPaths := map[string]bool{}
	start := func(id string) {
		t.Helper()
		const requestText = "Continue implementing the selected design."
		var command dispatchStartCommand
		if err := write(func(q *Request) error {
			run, err := executionGetAs[dispatchExecution](q, id)
			if err != nil {
				return err
			}
			run.Dispatch = &dispatchSpec{ProjectID: ptr(project), Last: ptr(builderHost), Input: ptr(requestText),
				Payload: jsonBytes(dispatchPayload{Inputs: jsonBytes([]contract.InputArtifact{ordinary})})}
			command, err = e.app.startCommand(q, &run, builderHost, nil)
			if err != nil {
				return err
			}
			stored, err := commandGet(q, command.ID)
			if err != nil {
				return err
			}
			sent, retained := agentView[contract.StartPayload](command.Payload), agentView[contract.StartPayload](stored.Payload)
			if !slices.Equal(sent.Inputs, retained.Inputs) || deref(sent.Text) != deref(retained.Text) {
				return errors.New("stored start changed its paths or turn text")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		p := agentView[contract.StartPayload](command.Payload)
		if command.SessionID != builderSession || deref(p.NativeSessionId) != native {
			t.Fatalf("writer start did not resume the native session: %+v", command)
		}
		if len(p.Inputs) != 3 || p.Inputs[0] != ordinary || !strings.Contains(deref(p.Text), requestText) ||
			p.Inputs[1].ArtifactId != r.Options[0].SourceArtifactId || p.Inputs[2].ArtifactId != c.RecipeArtifactId {
			t.Fatalf("writer start did not carry the expected inputs and request: %+v", p.Inputs)
		}
		for _, file := range p.Inputs[1:] {
			if !strings.HasPrefix(file.Path, "design-review/"+id+"/"+command.ID+"/") || seenPaths[file.Path] ||
				!strings.Contains(deref(p.Text), "`$FLEET_INPUT_DIR/"+file.Path+"`") {
				t.Fatalf("writer input path collided or was not announced: %q in %q", file.Path, deref(p.Text))
			}
			seenPaths[file.Path] = true
		}
	}
	start(builder)
	start(builder) // A newly issued start for the same claim has its own exclusive targets.
	if err := claim(newID()); err == nil {
		t.Fatal("two simultaneous writers")
	}
	if err := write(func(q *Request) error {
		return checkDesignPublication(q, task.Id, builder, r.Repository, "publish_draft", "")
	}); err != nil {
		t.Fatal(err)
	}
	if err := write(func(q *Request) error {
		return checkDesignPublication(q, task.Id, eid, r.Repository, "publish_draft", "")
	}); err == nil {
		t.Fatal("designer published")
	}
	// The new App route must allow the selected writer in the normal task-linked flow.
	command := newID()
	if err := write(func(q *Request) error {
		now := time.Now()
		if err := q.db().HostObservationPut(q.ctx(), db.HostObservationPutParams{ID: builderHost, Holder: ptr(testOwnerEmail),
			LastSeenAt: &now, Payload: jsonBytes(hostPollObservationPayload{Capabilities: &[]string{projectpublisher.Capability}})}); err != nil {
			return err
		}
		return commandPut(q, &agentCommand{ID: command, ExecutionID: builder, SessionID: builderSession, HostID: builderHost,
			Kind: "start", Status: "accepted", Payload: jsonBytes(contract.StartPayload{ProjectId: ptr(project), Branch: ptr(true),
				Project: rawObject{"execution": jsonBytes(contract.ProjectExecution{Forge: ptr(true)})}})})
	}); err != nil {
		t.Fatal(err)
	}
	scope := &Request{app: e.app, host: &authHost{HostID: builderHost, Holder: testOwnerEmail}}
	req := contract.PublishingAppRequest{HostId: builderHost, CommandId: command, ExecutionId: builder, Action: "publish_draft",
		AgentToolKey: "invented-design-app-publish", ExpectedHeadSha: ptr(strings.Repeat("a", 40))}
	got, err := publishApp(scope, &req, func(_ context.Context, op projectpublisher.Operation) (projectpublisher.Reply, error) {
		if op.Branch != "fleet/"+builderSession {
			t.Fatalf("wrong design writer branch: %+v", op)
		}
		return projectpublisher.Reply{Ticket: "invented-design-push-ticket"}, nil
	})
	if err != nil || deref(got.Ticket) != "invented-design-push-ticket" {
		t.Fatalf("admitted design writer could not publish: %+v, %v", got, err)
	}
	const prNumber = 181
	head := strings.Repeat("a", 40)
	branch := "fleet/" + builderSession
	if err := write(func(q *Request) error {
		return audit(q, "publishing:taskqorg/fleet", "publish_draft", nil, doc{"sourceExecutionId": builder,
			"commandId": "invented-command", "baseBranch": "main", "provider": "github", "host": "github.com",
			"state": "OPEN", "kind": "pull_request", "branch": branch, "number": prNumber, "headSha": head}, auditExtra{ProjectID: ptr(project)})
	}); err != nil {
		t.Fatal(err)
	}
	var evidence contract.DesignVerifierEvidenceReply
	exact := doc{"number": prNumber, "head": head, "branch": branch}
	verifier := verifierTestHeaders(t, e)
	e.opInto(t, "design_verifier_evidence", exact, verifier, &evidence)
	if evidence.Writer != builder || evidence.Review.Digest != offer.Digest || len(evidence.Recipes) != 1 ||
		len(evidence.Recipes[0].Inputs) != 1 || evidence.Recipes[0].Inputs[0].Path != "source.tsx" ||
		deref(evidence.Recipes[0].Sha256) != sha256hex(jsonBytes(recipe)) ||
		deref(evidence.SourceSha256) != sha256hex([]byte("test source object")) || evidence.Original != nil {
		t.Fatalf("wrong exact-head evidence: %+v", evidence)
	}
	frame := c.Frames[0]
	original := doc{"decision": offer.Digest, "artifactId": frame.ArtifactId, "sha256": frame.Sha256}
	exact["original"] = original
	e.opInto(t, "design_verifier_evidence", exact, verifier, &evidence)
	if evidence.Original == nil || evidence.Original.ArtifactId != frame.ArtifactId ||
		evidence.Original.Base64 != base64.StdEncoding.EncodeToString(objects[frame.Sha256]) {
		t.Fatal("the verifier did not receive the selected original bytes")
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/design_verifier_evidence", exact, e.ownerHeaders()); code != 403 {
		t.Fatalf("original bytes operation accepted a caller outside the protected service: %d", code)
	}
	original["decision"] = strings.Repeat("e", 64)
	if code, _ := e.callJSON(t, "POST", "/api/ops/design_verifier_evidence", exact, verifier); code != 409 {
		t.Fatalf("an obsolete decision obtained original bytes: %d", code)
	}
	original["decision"], original["artifactId"] = offer.Digest, c.RecipeArtifactId
	if code, _ := e.callJSON(t, "POST", "/api/ops/design_verifier_evidence", exact, verifier); code != 409 {
		t.Fatalf("a non-PNG artifact obtained original bytes: %d", code)
	}
	delete(exact, "original")
	if code, _ := e.callJSON(t, "POST", "/api/ops/design_verifier_evidence", doc{"number": prNumber, "head": strings.Repeat("b", 40), "branch": branch}, e.ownerHeaders()); code != 404 {
		t.Fatalf("new head inherited the former admission: %d", code)
	}
	exec("UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1", builder)
	checkStage(contract.TaskVisualStageDeliver)
	published := deliveryMergedPR{Repo: githubPublicRepo, Number: prNumber, Branch: branch, HeadSHA: head}
	deliveredRun := func(pr deliveryMergedPR) (string, error) {
		var selected taskAcceptanceResult
		err := write(func(q *Request) error {
			t, err := taskLoad(q, task.Id)
			if err != nil {
				return err
			}
			selected, err = visualDeliveredResult(q, t, pr, false)
			return err
		})
		return selected.id, err
	}
	resumed := newID()
	addBuilder(resumed)
	start(resumed)
	exec("UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1", resumed)
	if got, err := deliveredRun(published); err != nil || got != builder {
		t.Fatalf("writer turnover lost the exact result within the active selection: %s, %v", got, err)
	}
	exec("UPDATE artifact SET state='failed' WHERE id=$1", c.Frames[0].ArtifactId)
	if code, _ := e.callJSON(t, "POST", "/api/ops/design_review_get", doc{"taskId": task.Id}, e.ownerHeaders()); code != 409 {
		t.Fatalf("missing evidence %d", code)
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/design_verifier_evidence", exact, e.ownerHeaders()); code != 409 {
		t.Fatalf("unavailable originals were still attested: %d", code)
	}
	exec("UPDATE artifact SET state='stored' WHERE id=$1", c.Frames[0].ArtifactId)
	r.RequestId, r.Replaces = "third", &id
	if err := submit(); err != nil {
		t.Fatal(err)
	}
	if code, body := e.callJSON(t, "POST", "/api/ops/questions_answer", doc{"questionId": offer.QuestionId, "answer": "A"}, e.ownerHeaders()); code != 200 {
		t.Fatalf("replacement choice %d %v", code, body)
	}
	replacement := newID()
	addBuilder(replacement)
	start(replacement)
	exec("UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1", replacement)
	var conflict *HTTPError
	if got, err := deliveredRun(published); !errors.As(err, &conflict) || conflict.Code != 409 {
		t.Fatalf("old head was accepted under the replacement selection: %s, %v", got, err)
	}
}

func TestDesignOriginalDimensionsAndRecipe(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 390, 844))); err != nil {
		t.Fatal(err)
	}
	if checkDesignPNG(buf.Bytes(), designMatrix[1]) != nil || checkDesignPNG(buf.Bytes(), designMatrix[0]) == nil || checkDesignPNG(buf.Bytes()[:48], designMatrix[1]) == nil {
		t.Fatal("wrong or truncated matrix PNG")
	}
	var req contract.DesignOfferRequest
	_ = json.Unmarshal([]byte(`{"repository":"repo","requestId":"r","options":[]}`), &req)
	if designEvidence(&req, nil) == nil {
		t.Fatal("empty options")
	}
}

// A minor fix starts without a design decision. Proof from the actual implementation
// is required for readiness, merge and acceptance. Preview work can never supply a result.
func TestMinorUIFastTrack(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "minor-ui-project", "id": "fleet", "content": doc{
		"settings": doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"}, "repos": []doc{{"remote": "https://github.com/taskqorg/fleet.git"}},
			"roles": doc{"worker": "coding-worker"}, "execution": doc{"tools": []string{"browser"}},
			"agentSiteAccess": doc{"mode": "web", "targets": []doc{siteTestTarget()}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented minor UI fixture."}},
	}}, e.ownerHeaders(), &project)
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": "fleet", "title": "Fix a local label", "completionRequirements": doc{"visualImpact": "minor-ui", "acceptance": "human"}}, e.ownerHeaders(), &task)
	id, sid, designer := newID(), newID(), newID()
	exec("INSERT INTO session (id,project_id,task_id,directed_by) VALUES ($1,'fleet',$2,$3)", sid, task.Id, testOwnerEmail)
	addRun := func(id string, data doc) {
		exec("INSERT INTO execution (id,kind,state,project_id,session_id,task_id,started_at,ended_at,data,observation,config_ref) VALUES ($1,'agent_run','succeeded','fleet',$2,$3,now(),now(),$4,'confirmed','{}')", id, sid, task.Id, jsonBytes(data))
	}
	write := func(fn func(q *Request) error) error {
		return e.appStore.Write(e.ctx, &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail)}, nil, fn)
	}
	assertStatus := func(err error, want int) {
		t.Helper()
		var conflict *HTTPError
		if want == 0 && err == nil || errors.As(err, &conflict) && conflict.Code == want {
			return
		}
		t.Fatalf("expected status %d, got %v", want, err)
	}
	checkResult := func(q *Request) error {
		_, err := acceptanceResult(q, task.Id, false, false, true)
		return err
	}
	assertStatus(write(checkResult), 409) // External results cannot stand in for implementation.
	addRun(designer, doc{"agentConfig": doc{"id": designProfileID}, "report": doc{"outcome": "succeeded"}})
	assertStatus(write(checkResult), 409)
	addRun(id, doc{"report": doc{"outcome": "succeeded"}})
	assertStatus(write(func(q *Request) error {
		_, _, err := claimDesignInputs(q, task.Id, id, newID(), fleetDesignRepository)
		return err
	}), 0)
	head := strings.Repeat("a", 40)
	checkPublishing := func(action, candidate string) error {
		return write(func(q *Request) error {
			return checkPublishingDesign(q, "fleet", agentExecution{ID: id, SessionID: sid}, action, candidate, contract.RepoRef{Host: "github.com", Slug: "taskqorg/fleet"})
		})
	}
	retain := func(run, name, mime string) string {
		artifact := newID()
		exec("INSERT INTO artifact (id,project_id,scope,content_hash,size,media_type,name,task_id,execution_id,state) VALUES ($1,'fleet','prod',$2,9,$3,$4,$5,$6,'stored')",
			artifact, sha256hex([]byte(artifact)), mime, name, task.Id, run)
		return artifact
	}
	retain(designer, "ui-after-"+head+".png", "image/png")
	retain(id, "ui-before-"+head+".png", "image/png")
	retain(id, "ui-after-"+head+".png", "text/plain")
	retain(id, "ui-regression-"+head+".md", "text/markdown; charset=utf-8")
	e.opInto(t, "task_get", doc{"taskId": task.Id}, e.ownerHeaders(), &task)
	if task.VisualStage == nil || *task.VisualStage != contract.TaskVisualStageImplement {
		t.Fatalf("incomplete fast-track advanced to %v", task.VisualStage)
	}
	assertStatus(write(checkResult), 409)
	assertStatus(checkPublishing("mark_ready", head), 409)
	assertStatus(checkPublishing("request_merge", head), 409)
	after := retain(id, "ui-after-"+head+".png", "image/png")
	assertStatus(write(checkResult), 0)
	assertStatus(checkPublishing("mark_ready", head), 0)
	assertStatus(checkPublishing("request_merge", head), 0)
	assertStatus(checkPublishing("request_merge", strings.Repeat("b", 40)), 409)
	assertStatus(checkPublishing("mark_ready", ""), 409)
	e.opInto(t, "task_get", doc{"taskId": task.Id}, e.ownerHeaders(), &task)
	if task.VisualStage == nil || *task.VisualStage != contract.TaskVisualStageDeliver {
		t.Fatalf("complete fast-track stayed at %v", task.VisualStage)
	}
	exec("UPDATE artifact SET state='failed' WHERE id=$1", after)
	assertStatus(write(checkResult), 409)
	exec("UPDATE artifact SET state='stored' WHERE id=$1", after)
	exec("UPDATE task SET state='in_progress' WHERE id=$1", task.Id)
	landed := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	pr := deliveryMergedPR{Repo: githubPublicRepo, Number: 182, URL: "https://github.com/taskqorg/fleet/pull/182",
		Branch: "fleet/" + sid, HeadSHA: head, MergeSHA: strings.Repeat("b", 40), MergedAt: landed, DeliveredAt: landed,
		Delivered: true, Stage: "installed", Release: "v1.261202.1", ReleaseCovered: true,
		ReleaseTarget: strings.Repeat("b", 40), InstalledOn: []taskDeliveryHostProof{{Target: "coordinator", Version: "1.261202.1"}}}
	recordPublication := func(candidate string) {
		t.Helper()
		assertStatus(write(func(q *Request) error {
			return audit(q, "publishing:"+githubPublicRepo, "publish_draft", nil, doc{"sourceExecutionId": id,
				"commandId": "invented-publish", "baseBranch": "main", "provider": "github", "host": "github.com",
				"state": "OPEN", "kind": "pull_request", "branch": pr.Branch, "number": pr.Number, "headSha": candidate}, auditExtra{ProjectID: ptr("fleet")})
		}), 0)
	}
	ordinaryResult := func(q *Request) error {
		result, err := eligibleTaskResult(q, task.Id, false, false, false, nil)
		if err == nil && (result.id != id || result.delivery == nil || result.delivery.HeadSHA != head) {
			t.Fatalf("ordinary acceptance did not bind the implementation to the current publication: %+v", result)
		}
		return err
	}
	recordPublication(head)
	assertStatus(write(ordinaryResult), 409)
	assertStatus(write(func(q *Request) error {
		t, err := taskLoad(q, task.Id)
		if err != nil {
			return err
		}
		return retainTaskDelivery(q, t, pr)
	}), 0)
	assertStatus(write(ordinaryResult), 0)
	recordPublication(strings.Repeat("c", 40))
	assertStatus(write(ordinaryResult), 409) // An earlier retained release cannot verify a newer draft.
	gapID := newID()
	gapKey := deliveryCheckKey(task.Id, "Verify the corrected label", pr)
	addRun(gapID, doc{"report": doc{"outcome": "failed", "liveCheck": gapKey, "liveCheckGap": "missing_fixture", "summary": "Synthetic fixture was unavailable"}})
	exec(`INSERT INTO task_delivery_verification (verification_key,task_id,project_id,execution_id,deadline,attempt)
		VALUES ($1,$2,'fleet',$3,now(),1)`, gapKey, task.Id, gapID)
	// siteCheck: the task also asks for a page of the declared site target, and the run holds no browser-session proof.
	gapProbe := func(want, siteCheck bool) {
		t.Helper()
		rollback := errors.New("roll back successful recovery probe")
		err := write(func(q *Request) error {
			current, err := taskLoad(q, task.Id)
			if err != nil {
				return err
			}
			current.CompletionRequirements = jsonBytes(doc{"visualImpact": "minor-ui"})
			if siteCheck {
				current.ExpectedOutcome = ptr("Open /admin/orders on site.example in the browser.")
				current.CompletionRequirements = jsonBytes(doc{"visualImpact": "minor-ui", "requiredCapabilities": []string{"browser"}})
			}
			policy := deliveryPolicyForProject(q, deref(current.ProjectID))
			policy.autoAccept = true
			attempts, err := q.db().TaskDeliveryVerificationAttempts(q.ctx(), gapKey)
			if err != nil {
				return err
			}
			completed, err := autoCompleteDeliveredWithGap(q, current, pr, "Verify the corrected label", gapKey, policy, attempts)
			if err != nil {
				return err
			}
			if completed != want {
				t.Fatalf("delivery gap accepted %t, want %t", completed, want)
			}
			// A site check without proof only records the gap; the result waits for a person.
			after, err := taskLoad(q, task.Id)
			if err != nil {
				return err
			}
			if accepted := after.AcceptedAt != nil; accepted != (want && !siteCheck) {
				t.Fatalf("delivery gap accepted the result %t (site check %t)", accepted, siteCheck)
			}
			return rollback
		})
		if !errors.Is(err, rollback) {
			t.Fatal(err)
		}
	}
	gapProbe(false, false)
	recordPublication(head)
	gapProbe(true, false)
	gapProbe(true, true) // the same gap without site proof is recorded and waits for a person

	exec(`UPDATE task SET completion_requirements=completion_requirements || '{"liveCheck":"Verify the corrected label"}'::jsonb WHERE id=$1`, task.Id)

	assertStatus(write(func(q *Request) error {
		_, err := reconcileTaskDelivery(q, task.Id, pr)
		return err
	}), 409)
	// The observer rekeys retained evidence to the current check before verification.
	assertStatus(write(func(q *Request) error {
		t, err := taskLoad(q, task.Id)
		if err != nil {
			return err
		}
		return retainTaskDelivery(q, t, pr)
	}), 0)
	verify := newID()
	addRun(verify, doc{"report": doc{"outcome": "succeeded", "liveCheck": deliveryCheckKey(task.Id, "Verify the corrected label", pr)}})
	// Only an admitted retry verifies the check and supersedes the failed gap attempt.
	exec(`INSERT INTO task_delivery_verification (verification_key,task_id,project_id,execution_id,deadline,attempt)
		VALUES ($1,$2,'fleet',$3,now()+interval '1 hour',2)`, gapKey, task.Id, verify)
	assertStatus(write(func(q *Request) error {
		_, err := reconcileTaskDelivery(q, task.Id, pr)
		return err
	}), 0)
	offer := deliveredResultFixture(t, e, task.Id)
	if offer == nil || deref(offer.ExecutionId) != id || !slices.Contains(offer.ArtifactIds, after) {
		t.Fatalf("offer lost the implementation evidence after the live check: %+v", offer)
	}
	e.opInto(t, "task_accept", doc{"taskId": task.Id, "resultId": offer.ResultId}, e.ownerHeaders(), &contract.TaskDetail{})
	e.opInto(t, "task_get", doc{"taskId": task.Id}, e.ownerHeaders(), &task)
	if task.State != contract.TaskStateCompleted {
		t.Fatalf("verified fast-track result was not accepted: %s", task.State)
	}
}

// The dispatcher gives the Fleet design stage a writable draft and no forge publication path.
func TestDesignStageDoesNotPublish(t *testing.T) {
	run := dispatchExecution{AgentConfig: jsonBytes(doc{"id": designProfileID}), Dispatch: &dispatchSpec{ProjectID: ptr("fleet")}}
	if publishes(&run) {
		t.Fatal("Fleet designer received publishing access")
	}
	run.AgentConfig = jsonBytes(doc{"id": "coding-worker"})
	if !publishes(&run) {
		t.Fatal("build profile lost its existing access")
	}
	ps, _, err := presetsOf(nil, "fleet")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.ID == "design" && (p.Role != "designer" || p.Profile != "" || p.Branch) {
			t.Fatalf("unexpected preview preset: %+v", p)
		}
	}
	project := rawObject{
		"repos": jsonBytes([]doc{
			{"id": "main", "remote": "https://github.com/taskqorg/fleet.git", "connection": "invented-secret"},
			{"id": "docs", "remote": "https://github.com/taskqorg/specq.git", "connection": "invented-context-connection"},
			{"id": "other", "remote": "https://github.com/taskqorg/other.git"},
		}),
		"environments": jsonBytes([]doc{
			{"hostId": "preview-host", "repo": "docs", "checkoutPath": "/invented/docs"},
			{"hostId": "preview-host", "repo": "main", "checkoutPath": "/invented/fleet"},
			{"hostId": "preview-host", "repo": "other", "checkoutPath": "/invented/other"},
		}),
		"contextSources": jsonBytes([]contract.ContextSource{{
			Repo: "docs", Revision: strings.Repeat("a", 40),
			Core: []contract.ContextSourceFile{{Path: "rules.md", Sha256: strings.Repeat("b", 64)}},
		}}),
		"execution": jsonBytes(doc{"forge": true, "tools": []string{"browser"}}),
		"worktree":  jsonBytes(doc{"linkPaths": []string{"shared-path"}}),
	}
	start := &contract.StartPayload{Harness: ptr("codex"), Project: project, WorkingDirectory: ptr("/invented/override")}
	profile := rawObject{"settings": jsonBytes(doc{"sandbox": false})}
	if err := restrictFleetDesignStart(start, profile, "preview-host"); err != nil {
		t.Fatal(err)
	}
	var parsed contract.ProjectContext
	if err := json.Unmarshal(jsonBytes(start.Project), &parsed); err != nil {
		t.Fatal(err)
	}
	if start.WorkingDirectory != nil || start.Branch == nil || *start.Branch || isTrue(start.GitNetwork) ||
		parsed.Execution == nil || isTrue(parsed.Execution.Forge) || !slices.Equal(parsed.Execution.Tools, []string{"node", "pnpm", "browser"}) ||
		len(parsed.Environments) != 2 || deref(parsed.Environments[0].CheckoutPath) != "/invented/fleet" ||
		len(parsed.Repos) != 2 || parsed.Repos[0].Connection != nil || len(parsed.Worktree.LinkPaths) != 0 ||
		!bytes.Equal(profile["settings"], []byte(`{"sandbox":true}`)) {
		t.Fatalf("preview start has incorrect bindings: %d repositories, %d checkouts", len(parsed.Repos), len(parsed.Environments))
	}
	if deref(parsed.Repos[1].Id) != "docs" || parsed.Repos[1].Connection != nil ||
		deref(parsed.Environments[1].Repo) != "docs" || deref(parsed.Environments[1].CheckoutPath) != "/invented/docs" ||
		len(parsed.ContextSources) != 1 {
		t.Fatal("the executor needs the pinned context repository and local host binding without a Git connection")
	}
}

// An installed visual result keeps its publishing execution and the required originals
// named by its exact native verification, even when publishing finished without a report.
func TestVisualInstalledResultWithNativeVerification(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	write := func(fn func(q *Request) error) error {
		return e.appStore.Write(e.ctx, &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail)}, nil, fn)
	}
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "visual-installed-project", "id": "fleet", "content": doc{
		"settings": doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"},
			"repos": []doc{{"remote": "https://github.com/taskqorg/fleet.git"}}, "integration": doc{"autoAccept": true}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented installed visual result fixture."}},
	}}, e.ownerHeaders(), &project)
	const check = "Landing: wait — live check: verify the installed views in Chromium"
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": "fleet", "title": "Build the approved view", "expectedOutcome": check,
		"resultDestination":      "Fleet task and merged PR on taskqorg/fleet, with exact installed-release live check retained on the task",
		"completionRequirements": doc{"visualImpact": "visual"}}, e.ownerHeaders(), &task)
	exec("UPDATE task SET state='waiting',wait_reason='awaiting result' WHERE id=$1", task.Id)
	sid, publisher, evidence, verification := newID(), newID(), newID(), newID()
	exec("INSERT INTO session (id,project_id,task_id,directed_by) VALUES ($1,'fleet',$2,$3)", sid, task.Id, testOwnerEmail)
	landed := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	addRun := func(id string, start, end time.Time, data doc) {
		exec("INSERT INTO execution (id,kind,state,project_id,session_id,task_id,started_at,ended_at,data,observation,config_ref) VALUES ($1,'agent_run','succeeded','fleet',$2,$3,$4,$5,$6,'confirmed','{}')",
			id, sid, task.Id, start, end, jsonBytes(data))
	}
	addRun(publisher, landed.Add(-time.Hour), landed.Add(-time.Minute), doc{})
	addRun(evidence, landed.Add(time.Minute), landed.Add(2*time.Minute), doc{})
	addRun(newID(), landed.Add(2*time.Minute), landed.Add(3*time.Minute), doc{})
	pr := deliveryMergedPR{Repo: githubPublicRepo, Number: 182, URL: "https://github.com/taskqorg/fleet/pull/182",
		Branch: "fleet/" + sid, HeadSHA: strings.Repeat("a", 40), MergeSHA: strings.Repeat("b", 40),
		MergedAt: landed.Add(-time.Minute).Format(time.RFC3339), DeliveredAt: landed.Format(time.RFC3339),
		Delivered: true, Stage: "installed", Release: "v1.261202.1", ReleaseCovered: true,
		ReleaseTarget: strings.Repeat("b", 40), InstalledOn: []taskDeliveryHostProof{{Target: "coordinator", Version: "1.261202.1"}}}
	key := deliveryCheckKey(task.Id, check, pr)
	var liveCode string
	report := func(outcome, liveCheck string) []byte {
		return jsonBytes(doc{"report": doc{"outcome": outcome, "liveCheck": liveCheck, "summary": "Checked the installed views. Stored evidence " + liveCode + "."}})
	}
	addRun(verification, landed.Add(3*time.Minute), landed.Add(4*time.Minute), doc{})
	exec(`INSERT INTO question (id,kind,project_id,task_id,text,options,state,answer,answered_by,addressed_to,data)
		VALUES ($1,'operator_decision','fleet',$2,'Invented selection','[]','answered',$3,$4,$4,$5)`,
		newID(), task.Id, designUnsealedAnswer, testOwnerEmail, jsonBytes(doc{
			"designUnsealedSelection": doc{"unsealed": true, "revision": 1, "repository": githubPublicRepo},
			"designBuildExecution":    verification, "priorDesignBuildExecutions": []string{publisher, evidence},
		}))
	recordPublication := func(q *Request, action, head string, extra doc) error {
		record := doc{"sourceExecutionId": publisher,
			"commandId": "invented-publish", "baseBranch": "main", "provider": "github", "host": "github.com",
			"state": "OPEN", "kind": "pull_request", "branch": pr.Branch, "number": pr.Number, "headSha": head}
		for key, value := range extra {
			record[key] = value
		}
		return audit(q, "publishing:"+githubPublicRepo, action, nil, record, auditExtra{ProjectID: ptr("fleet")})
	}
	if err := write(func(q *Request) error {
		current, err := taskLoad(q, task.Id)
		if err != nil {
			return err
		}
		if err := retainTaskDelivery(q, current, pr); err != nil {
			return err
		}
		if err := recordPublication(q, "publish_draft", pr.HeadSHA, nil); err != nil {
			return err
		}
		return q.db().TaskDeliveryVerificationAdmit(q.ctx(), db.TaskDeliveryVerificationAdmitParams{
			TaskID: task.Id, ProjectID: ptr("fleet"), ExecutionID: verification, VerificationKey: key, Attempt: 1,
			Deadline: landed.Add(time.Hour),
		})
	}); err != nil {
		t.Fatal(err)
	}
	retain := func(run, name string, at time.Time) (string, string) {
		id := newID()
		var code string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `INSERT INTO artifact (id,project_id,scope,content_hash,size,media_type,name,task_id,execution_id,state,required,created_at)
			VALUES ($1,'fleet','prod',$2,9,'application/gzip',$3,$4,$5,'stored',true,$6) RETURNING code`,
			id, sha256hex([]byte(id)), name, task.Id, run, at).Scan(&code); err != nil {
			t.Fatal(err)
		}
		return id, code
	}
	build, _ := retain(publisher, "build evidence", landed.Add(-2*time.Minute))
	live, liveCode := retain(evidence, "Chromium evidence", landed.Add(time.Minute))
	companion, _ := retain(evidence, "release evidence", landed.Add(time.Minute))
	exec("UPDATE execution SET data=$2 WHERE id=$1", verification, report("succeeded", key))
	if err := write(func(q *Request) error {
		return q.db().TaskWakeFinish(q.ctx(), db.TaskWakeFinishParams{ID: "task:" + task.Id, Disposition: ptr("delivery requires recovery")})
	}); err != nil {
		t.Fatal(err)
	}
	settleStartupTasks(e.ctx, e.app)
	if err := write(func(q *Request) error {
		wake, err := q.db().TaskWakeGet(q.ctx(), "task:"+task.Id)
		if err != nil {
			return err
		}
		if wake.Disposition != nil {
			t.Fatalf("startup left the verified delivery settled as %q", *wake.Disposition)
		}
		disposition, _, err := decideTaskAction(q, time.Now(), wake)
		if err != nil || disposition != "delivered result settled" {
			t.Fatalf("native reconciliation returned %q: %v", disposition, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	request := func(input doc) (int, doc) {
		input["taskId"] = task.Id
		status, body := e.callJSON(t, "POST", "/api/ops/task_request_acceptance", input, e.ownerHeaders())
		return status, body
	}
	status, body := request(doc{})
	if status != 200 {
		t.Fatalf("exact native verification could not offer the earlier published result: %d %v", status, body)
	}
	var detail contract.TaskDetail
	if err := json.Unmarshal(jsonBytes(body), &detail); err != nil {
		t.Fatal(err)
	}
	offer := detail.DeliveredResult
	if offer == nil || deref(offer.ExecutionId) != publisher || !slices.Equal(offer.ArtifactIds, []string{build, live, companion}) {
		t.Fatalf("offer lost publisher or required originals: %+v", offer)
	}
	if err := write(func(q *Request) error {
		q.agent = "execution:" + verification
		_, err := e.app.runOp(q, "task_accept", jsonBytes(doc{"taskId": task.Id, "resultId": offer.ResultId}), nil)
		return err
	}); !isHTTPError(err, 403, new(*HTTPError)) {
		t.Fatalf("reportless visual result accepted an execution's answer: %v", err)
	}
	expectConflict := func(input doc) {
		t.Helper()
		if status, body := request(input); status != 409 {
			t.Fatalf("expected ineligible result, got %d %v", status, body)
		}
	}
	expectConflict(doc{"artifactIds": []string{build, companion}})
	for _, source := range []struct{ name, executionID string }{
		{"verifier", verification},
		{"evidence source", evidence},
	} {
		t.Run("mandatory refusal on "+source.name, func(t *testing.T) {
			exec(`UPDATE execution SET data=data||'{
				"requiredArtifacts":["invented-required.txt"],
				"refusedArtifacts":[{"name":"invented-required.txt","error":"Invented upload refusal"}]
			}'::jsonb WHERE id=$1`, source.executionID)
			defer exec("UPDATE execution SET data=data-'requiredArtifacts'-'refusedArtifacts' WHERE id=$1", source.executionID)

			expectConflict(doc{})
		})
	}
	for _, tc := range []struct {
		name, sql string
		args      []any
		restore   []any
	}{
		{"wrong check key", "UPDATE execution SET data=$2 WHERE id=$1", []any{verification, report("succeeded", strings.Repeat("c", 64))}, []any{verification, report("succeeded", key)}},
		{"failed check", "UPDATE execution SET data=$2 WHERE id=$1", []any{verification, report("failed", key)}, []any{verification, report("succeeded", key)}},
		{"failed publisher report", "UPDATE execution SET data=$2 WHERE id=$1", []any{publisher, report("failed", key)}, []any{publisher, jsonBytes(doc{})}},
		{"unconfirmed verification", "UPDATE execution SET observation=$2 WHERE id=$1", []any{verification, "unconfirmed"}, []any{verification, "confirmed"}},
		{"unconfirmed evidence source", "UPDATE execution SET observation=$2 WHERE id=$1", []any{evidence, "unconfirmed"}, []any{evidence, "confirmed"}},
		{"stale verification", "UPDATE execution SET started_at=$2 WHERE id=$1", []any{verification, landed.Add(-time.Second)}, []any{verification, landed.Add(3 * time.Minute)}},
		{"stale artifact", "UPDATE artifact SET created_at=$2 WHERE id=$1", []any{live, landed.Add(-time.Second)}, []any{live, landed.Add(time.Minute)}},
		{"failed required original", "UPDATE artifact SET state=$2 WHERE id=$1", []any{companion, "failed"}, []any{companion, "stored"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec(tc.sql, tc.args...)
			defer exec(tc.sql, tc.restore...)
			expectConflict(doc{})
		})
	}
	const updateRequest = "invented-update"
	oldHead := strings.Repeat("d", 40)
	const refusal = "pull request is not open on the reviewed head"
	for _, row := range []struct {
		action, head string
		extra        doc
	}{
		{"publish_draft", oldHead, nil},
		{"publish_draft", pr.HeadSHA, doc{"requestId": updateRequest, "error": refusal}},
		{"status", pr.HeadSHA, nil},
	} {
		if err := write(func(q *Request) error { return recordPublication(q, row.action, row.head, row.extra) }); err != nil {
			t.Fatal(err)
		}
		expectConflict(doc{})
	}
	if err := write(func(q *Request) error {
		return recordPublication(q, "publish_draft", pr.HeadSHA, doc{"requestId": updateRequest,
			"result": doc{"publicationReadback": doc{"branchHeadSha": pr.HeadSHA,
				"initialRefusal": doc{"error": refusal, "headSha": oldHead}}}})
	}); err != nil {
		t.Fatal(err)
	}
	if status, body := request(doc{}); status != 200 {
		t.Fatalf("reconciled exact publication did not restore result eligibility: %d %v", status, body)
	}
	if err := write(func(q *Request) error {
		row, err := taskLoad(q, task.Id)
		if err != nil {
			return err
		}
		data, ok := deliveredTaskResultOf(row)
		if !ok || data.Delivery == nil || !sameDeliveryRef(data.Delivery, &pr) {
			t.Fatalf("want exact delivery binding: %+v", data)
		}
		// Reconciliation reuses the explicit visual result offer.
		if done, err := reconcileTaskDelivery(q, task.Id, pr); err != nil || !done {
			t.Fatalf("existing native offer failed reconciliation: %t %v", done, err)
		}
		current, err := taskLoad(q, task.Id)
		if err == nil && current.AcceptedAt != nil {
			t.Fatal("reconciliation bypassed the visual result offer")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	result := deliveredResultFixture(t, e, task.Id)
	e.opInto(t, "task_accept", doc{"taskId": task.Id, "resultId": result.ResultId}, e.ownerHeaders(), &contract.TaskDetail{})
}

func TestDesignOfferQuestionAndWebCard(t *testing.T) {
	req := contract.DesignOfferRequest{
		Repository: "github.com/taskqorg/fleet",
		Options: []contract.DesignReviewOption{
			{
				Key:   "A",
				Label: "the warning above the evidence",
				Cases: []contract.DesignReviewCase{{
					ScopeKey: "main",
					Frames: []contract.DesignReviewFrame{
						{Viewport: "desktop", Theme: "dark", ArtifactId: "art-1"},
						{Viewport: "mobile", Theme: "light", ArtifactId: "art-2"},
					},
				}},
			},
		},
	}

	// Single option: plain wording and Russian web card.
	cardOne := designOfferCard(telegramDecisionData{DesignOffer: &designSeal{Request: req}}, "ru")
	if cardOne.Decision != say("ru", "designOfferOneDraft", "") {
		t.Fatalf("unexpected single-option Russian decision: %q", cardOne.Decision)
	}
	if len(cardOne.Options) != 2 || cardOne.Options[0].Label != "A: the warning above the evidence" || len(cardOne.Options[0].ImageArtifactIds) != 2 {
		t.Fatalf("unexpected single-option card options: %+v", cardOne.Options)
	}
	if cardOne.Options[1].Value != designRework || cardOne.OnSilence != say("ru", "designOfferWaiting", "") {
		t.Fatalf("unexpected rework/silence on Russian card: %+v", cardOne)
	}

	// Several options: plural wording and both options plus rework.
	req.Options = append(req.Options, contract.DesignReviewOption{
		Key:   "B",
		Label: "the warning beside the status",
	})
	cardMany := designOfferCard(telegramDecisionData{DesignOffer: &designSeal{Request: req}}, "ru")
	if cardMany.Decision != say("ru", "designOfferSeveralDrafts", "") {
		t.Fatalf("unexpected multi-option Russian decision: %q", cardMany.Decision)
	}
	if len(cardMany.Options) != 3 || cardMany.Options[1].Label != "B: the warning beside the status" {
		t.Fatalf("unexpected multi-option card options: %+v", cardMany.Options)
	}
}
