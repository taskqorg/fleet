package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"fleet/contract"
)

// A finished, taskless Review has a native reply and no artifact. Recover it
// under its initiating writer's task, including when called from a later task.
func TestRetainDetachedReview(t *testing.T) {
	env := openTestCoordinator(t, false)
	const project, store, host = "hello-world", "review-store", "pds18"
	env.registerHost(t, host)
	var mu sync.Mutex
	objects := map[string][]byte{}
	writes := 0
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			object, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			objects[r.URL.Path] = object
			writes++
		case http.MethodHead, http.MethodGet:
			object := objects[r.URL.Path]
			if object == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(object)))
			if r.Method == http.MethodGet {
				_, _ = w.Write(object)
			}
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(s3.Close)
	secrets := storeSecretsDir
	storeSecretsDir = t.TempDir()
	t.Cleanup(func() { storeSecretsDir = secrets })
	if err := os.WriteFile(filepath.Join(storeSecretsDir, store+".key"), []byte(`{"accessKeyId":"invented","secretAccessKey":"invented"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := env.ownerStore.pool.Exec(env.ctx,
		`INSERT INTO store (id,host_id,bucket,endpoint,state) VALUES ($1,$2,'fleet',$3,'reachable')`, store, host, s3.URL); err != nil {
		t.Fatal(err)
	}
	owner := env.ownerHeaders()
	var task, other contract.TaskDetail
	env.opInto(t, "task_create", doc{"title": "Invented reviewed work", "projectId": project}, owner, &task)
	env.opInto(t, "task_create", doc{"title": "Invented recovery work", "projectId": project}, owner, &other)

	writer := agentExecution{ID: newID(), SessionID: newID(), State: "running", ProjectID: project, TaskID: task.Id, DirectedBy: testOwnerEmail}
	caller := agentExecution{ID: newID(), SessionID: newID(), State: "running", ProjectID: project, TaskID: other.Id, DirectedBy: testOwnerEmail}
	reviewer := agentExecution{ID: newID(), SessionID: newID(), State: "succeeded", Observation: "confirmed", ProjectID: project,
		DirectedBy: testOwnerEmail, AgentConfig: jsonBytes(agentProfile{ID: codexReviewProfile, Harness: reviewCodex})}
	head, stale := strings.Repeat("a", 40), strings.Repeat("b", 40)
	report := "# Review\r\n\r\nhead_sha: " + head + "  \r\n\r\n## Verdict\r\n\r\nPass. Exact UTF-8 — retained.  \r\n"
	alternate := "# Review\n\nhead_sha: " + stale + "\n\n## Verdict\n\nPass.\n"
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	recordReply := func(execution agentExecution, seq int, phase, text string, archive bool) {
		t.Helper()
		payload := jsonBytes(doc{"data": doc{
			"item":            doc{"type": "agent_message", "phase": phase, "text": text},
			"fleetNormalized": doc{"blocks": []doc{{"kind": "text", "role": "agent", "markdown": text}}},
		}})
		var archiveStore, archiveDigest *string
		if archive {
			digest := payloadSHA(payload)
			archiveStore, archiveDigest = ptr(store), &digest
			mu.Lock()
			objects["/fleet/"+eventArchiveKey(digest)] = payload
			mu.Unlock()
			payload = eventArchiveSummary("item.completed", payload)
		}
		_, err := env.ownerStore.pool.Exec(env.ctx, `INSERT INTO event
			(id,execution_id,session_id,project_id,delta,type,event_seq,at,payload,archive_store,archive_sha256)
			VALUES ($1,$2,$3,$4,false,'item.completed',$5,now(),$6,$7,$8)`,
			fmt.Sprintf("event:%s:%d", execution.ID, seq), execution.ID, execution.SessionID, project, seq, payload, archiveStore, archiveDigest)
		if err != nil {
			t.Fatal(err)
		}
	}
	write(func(q *Request) error {
		for _, run := range []agentExecution{writer, caller} {
			session := agentSession{ID: run.SessionID, ProjectID: project, TaskID: run.TaskID, DirectedBy: testOwnerEmail, Access: "write", Branch: ptr(true)}
			if err := sessionPut(q, &session); err != nil {
				return err
			}
			if err := executionWrite(q, &run); err != nil {
				return err
			}
		}
		session := agentSession{ID: reviewer.SessionID, ProjectID: project, DirectedBy: testOwnerEmail, Role: "reviewer", Access: "read",
			Branch: ptr(false), ReviewChoice: reviewCodex, ReviewRequestHash: "invented", StartRequest: project + ":review",
			CreatedByExecutionID: writer.ID, CreatedBySessionID: writer.SessionID}
		if err := sessionPut(q, &session); err != nil {
			return err
		}
		native := agentView[rawObject](reviewer)
		native["parentExecutionId"] = jsonBytes(writer.ID)
		if err := executionPutRaw(q, native); err != nil {
			return err
		}
		return messagePut(q, &agentMessage{ID: newID(), SessionID: reviewer.SessionID, ExecutionID: reviewer.ID, ProjectID: project,
			RequestID: "start:review", Text: "Review head_sha: " + head, SentBy: testOwnerEmail})
	})
	req := contract.ArtifactRetainReviewRequest{ExecutionId: reviewer.ID, TaskId: task.Id, ExpectedHeadSha: head}
	recordReply(reviewer, 1, "commentary", report, false)
	if status, reply := env.callJSON(t, "POST", "/api/ops/artifact_retain_review", req, owner); status != 409 {
		t.Fatalf("commentary without a native final reply = %d, %v", status, reply)
	}
	recordReply(reviewer, 2, "final_answer", report, true)
	recordReply(reviewer, 3, "commentary", alternate, false)
	recordReply(writer, 1, "final_answer", report, false)

	for _, tc := range []struct {
		name string
		req  contract.ArtifactRetainReviewRequest
		code int
	}{
		{"head", contract.ArtifactRetainReviewRequest{ExecutionId: reviewer.ID, TaskId: task.Id, ExpectedHeadSha: stale}, 409},
		{"task", contract.ArtifactRetainReviewRequest{ExecutionId: reviewer.ID, TaskId: other.Id, ExpectedHeadSha: head}, 403},
		{"writer transcript", contract.ArtifactRetainReviewRequest{ExecutionId: writer.ID, TaskId: task.Id, ExpectedHeadSha: head}, 403},
	} {
		status, reply := env.callJSON(t, "POST", "/api/ops/artifact_retain_review", tc.req, owner)
		if status != tc.code {
			t.Fatalf("%s = %d, %v", tc.name, status, reply)
		}
	}
	outsider := env.ownerHeaders()
	outsider["X-Fleet-Person"] = "outsider@trial.test"
	if status, reply := env.callJSON(t, "POST", "/api/ops/artifact_retain_review", req, outsider); status != 404 {
		t.Fatalf("project fence = %d, %v", status, reply)
	}
	otherDirector := env.ownerHeaders()
	otherDirector["X-Fleet-Person"] = "agents@trial.test"
	if status, reply := env.callJSON(t, "POST", "/api/ops/artifact_retain_review", req, otherDirector); status != 403 {
		t.Fatalf("director fence = %d, %v", status, reply)
	}

	q := &Request{app: env.app, person: env.app.peopleSnapshot().person(testOwnerEmail), agent: "execution:" + caller.ID}
	var first contract.ArtifactRetainReviewReply
	if err := env.app.store.Write(env.ctx, q, []string{"task:" + task.Id}, func(q *Request) error {
		var err error
		first, err = retainDetachedReview(q, &req)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var replay contract.ArtifactRetainReviewReply
	env.opInto(t, "artifact_retain_review", req, owner, &replay)
	art := replay.Artifact
	mu.Lock()
	gotBytes, puts := string(objects["/fleet/"+project+"/prod/"+art.Sha256]), writes
	mu.Unlock()
	if art.Id != first.Artifact.Id || deref(art.ExecutionId) != reviewer.ID || deref(art.TaskId) != task.Id ||
		art.Sha256 != sha256hex([]byte(report)) || gotBytes != report || puts != 1 || replay.HeadSha != head || !replay.PublishingEligible || art.Required {
		t.Fatalf("original or replay differs: %+v, %q, %d writes", replay, gotBytes, puts)
	}
	write(func(q *Request) error {
		original, err := artifactRow(q.ctx(), q.app, art.Id)
		if err != nil {
			return err
		}
		if independent, err := verifyIndependentReviewEvidence(q, original, reviewer, writer, task.Id, head, []byte(report)); err != nil || !independent {
			t.Fatalf("original is ineligible: %v", err)
		}
		copy := *original
		copy.ID, copy.ExecutionID = newID(), &caller.ID
		if independent, err := verifyIndependentReviewEvidence(q, &copy, caller, writer, task.Id, head, []byte(report)); err != nil || independent {
			t.Fatalf("writer-origin copy is independent: %v", err)
		}
		if independent, err := verifyIndependentReviewEvidence(q, original, reviewer, writer, task.Id, head, []byte(alternate)); err == nil || independent {
			t.Fatal("changed bytes passed")
		}
		return nil
	})

	q.agent = "execution:" + reviewer.ID
	err := env.app.store.Write(env.ctx, q, []string{"task:" + task.Id}, func(q *Request) error {
		_, err := retainDetachedReview(q, &req)
		return err
	})
	var refused *HTTPError
	if !errors.As(err, &refused) || refused.Code != 403 {
		t.Fatalf("reviewer cannot retain through the writer route: %v", err)
	}

	write(func(q *Request) error {
		return commandPut(q, &agentCommand{ID: newID(), SessionID: reviewer.SessionID, ExecutionID: reviewer.ID,
			ProjectID: project, HostID: host, Kind: "steer", Status: "completed", Payload: jsonBytes(doc{"text": "Invented steering"})})
	})
	if status, reply := env.callJSON(t, "POST", "/api/ops/artifact_retain_review", req, owner); status != 409 {
		t.Fatalf("steered reply = %d, %v", status, reply)
	}
}

func TestDetachedReviewReport(t *testing.T) {
	head, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	report := "# Review\n\nhead_sha: " + head + "\n\n## Verdict\n\nPass.\n"
	failing := strings.Replace(report, "Pass.", "Fail.", 1)
	structured := func(verdict, report string) string {
		return string(jsonBytes(pipelineReview{pipelineReviewSummary{Verdict: verdict, Findings: []string{}}, report}))
	}
	for _, tc := range []struct {
		reply, report string
		passed        bool
	}{
		{report, report, true},
		{structured("pass", report), report, true},
		{structured("fail", failing), failing, false},
		{structured("fail", report), "", false},
		{"The following is a report example:\n```markdown\n" + report + "```", "", false},
		{"head_sha: " + other + "\n" + report, "", false},
		{"No verdict for " + head, "", false},
	} {
		got, err := detachedReviewReport(tc.reply, head)
		if (err == nil) != (tc.report != "") || got.report != tc.report || got.passed != tc.passed {
			t.Errorf("unexpected verdict or bytes for %q: %+v %v", tc.reply, got, err)
		}
	}
}
