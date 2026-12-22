package main

import (
	"context"
	"testing"
	"time"

	"fleet/projectpublisher"
)

func seedReviewRound(t *testing.T, e *testCoordEnv, taskID, writerSessionID, writerExecID, head, verdict, summary string, finishedAt time.Time, storeArtifact bool) (execID, artifactID string) {
	t.Helper()
	revSessionID := newID()
	execID = newID()
	if storeArtifact {
		artifactID = newID()
	}
	payload := jsonBytes(doc{
		"access": "read", "branch": false, "role": "reviewer", "preset": "review",
		"reviewHead": head, "agentConfig": doc{"id": claudeReviewProfile},
	})
	lifecycleSQL(t, e, `INSERT INTO session(id, project_id, task_id, payload, created_by_session_id, created_by_execution_id, created_at)
		VALUES ($1, 'fleet', $2, $3::jsonb, NULLIF($4, ''), NULLIF($5, ''), $6)`,
		revSessionID, taskID, string(payload), writerSessionID, writerExecID, finishedAt.Add(-time.Second))
	lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, task_id, session_id, started_at, ended_at, updated_at)
		VALUES ($1, 'agent_run', 'succeeded', 'confirmed', 'fleet', $2, $3, $4, $4, $4)`,
		execID, taskID, revSessionID, finishedAt)
	if storeArtifact {
		lifecycleSQL(t, e, `INSERT INTO artifact(id, project_id, scope, content_hash, size, media_type, name, execution_id, task_id, required, role, state)
			VALUES ($1, 'fleet', 'prod', $2, 120, 'text/markdown; charset=utf-8', 'review-reply.md', $3, $4, false, 'original', 'stored')`,
			artifactID, sha256hex([]byte(artifactID)), execID, taskID)
	}
	lifecycleSQL(t, e, `INSERT INTO review_result_work(execution_id, status, artifact_id, delivered_at, review_head, verdict, verdict_summary)
		VALUES ($1, 'completed', NULLIF($2, ''), $3, NULLIF($4, ''), NULLIF($5, ''), NULLIF($6, ''))`,
		execID, artifactID, finishedAt, head, verdict, summary)
	return execID, artifactID
}

func seedFleetReviewProject(t *testing.T, e *testCoordEnv) {
	t.Helper()
	e.app.fenceTaskPublishing = func(context.Context, string) error { return nil }
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "review-conv-project", "id": fleetReviewProject, "content": doc{
		"settings": doc{
			"id": fleetReviewProject, "name": "Fleet",
			"roles":        doc{"worker": "coding-worker", "reviewer": claudeReviewProfile},
			"contextFiles": []string{"rules.md"},
			"execution":    doc{"forge": true},
			"integration":  doc{"mode": "pr", "mergeMethod": "squash"},
			"repos":        []doc{{"id": "main", "remote": "https://github.com/" + projectpublisher.Repo}},
		},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented review convergence fixture."}},
	}}, e.ownerHeaders(), &project)
}

func seedWriterTask(t *testing.T, e *testCoordEnv, title, outcome string) (taskID, writerSessionID, writerExecID string) {
	t.Helper()
	taskID = newID()
	writerSessionID = newID()
	writerExecID = newID()
	lifecycleSQL(t, e, `INSERT INTO task(id, project_id, title, expected_outcome, state, directed_by)
		VALUES ($1, 'fleet', $2, $3, 'in_progress', $4)`, taskID, title, outcome, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO session(id, project_id, task_id, directed_by, payload)
		VALUES ($1, 'fleet', $2, $3, '{"access":"write","branch":true,"role":"worker","agentConfig":{"id":"coding-worker"}}'::jsonb)`,
		writerSessionID, taskID, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, task_id, session_id, directed_by)
		VALUES ($1, 'agent_run', 'running', 'confirmed', 'fleet', $2, $3, $4)`,
		writerExecID, taskID, writerSessionID, testOwnerEmail)
	return taskID, writerSessionID, writerExecID
}

func isHTTPError(err error, code int, target **HTTPError) bool {
	if err == nil {
		return false
	}
	var he *HTTPError
	if ok := func() bool {
		he, _ = err.(*HTTPError)
		return he != nil
	}(); ok && he.Code == code {
		*target = he
		return true
	}
	return false
}
