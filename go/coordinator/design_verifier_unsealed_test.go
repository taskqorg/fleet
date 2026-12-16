package main

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/projectpublisher"
)

// Requirement (owner decision D1, 2026-12-16): the verifier takes the owner's selection, sealed or unsealed, as the
// original, records which it used with its sha256, and never counts a selection by anyone but the owner.
func TestDesignVerifierReadsUnsealedOwnerSelection(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	const project = "fleet"
	var settings projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "unsealed-verifier-project", "id": project, "content": doc{
		"settings": doc{"id": project, "name": "Fleet", "contextFiles": []string{"rules.md"}, "execution": doc{"forge": true},
			"repos": []doc{{"id": "main", "remote": "https://github.com/" + projectpublisher.Repo}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented unsealed verifier fixture."}},
	}}, e.ownerHeaders(), &settings)
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Verify an unsealed design", "projectId": project, "completionRequirements": doc{"visualImpact": "nonvisual"}}, e.ownerHeaders(), &task)
	e.opInto(t, "task_update", doc{"taskId": task.Id, "visualImpact": "visual"}, e.ownerHeaders(), &task)
	const host = projectpublisher.Executor
	e.registerHost(t, host)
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
	exec("INSERT INTO store (id,host_id,bucket,endpoint,state) VALUES ('design-store',$1,'fleet',$2,'reachable')", host, srv.URL)
	retain := func(name string, shade uint8, w, h int) (string, string) {
		img := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Gray{Y: shade}})
		var b bytes.Buffer
		if err := png.Encode(&b, img); err != nil {
			t.Fatal(err)
		}
		id, hash := newID(), sha256hex(b.Bytes())
		objects[hash] = b.Bytes()
		exec("INSERT INTO artifact (id,project_id,scope,content_hash,size,media_type,name,task_id,state) VALUES ($1,$2,'prod',$3,$4,'image/png',$5,$6,'stored')", id, project, hash, b.Len(), name, task.Id)
		exec("INSERT INTO artifact_copy (artifact_id,store_id,project_id,state) VALUES ($1,'design-store',$2,'verified')", id, project)
		return id, hash
	}
	const scope = "pages/live/app-shell:default"
	var ids, hashes []string
	for i, m := range designMatrix {
		id, hash := retain(scope+"@"+m.viewport+"-"+m.theme+".png", uint8(i), m.width, m.height)
		ids, hashes = append(ids, id), append(hashes, hash)
	}
	var selected contract.DesignUnsealedSelectReply
	e.opInto(t, "design_unsealed_select", doc{"taskId": task.Id, "artifactIds": ids}, e.ownerHeaders(), &selected)

	// The admitted writer published a PR; Fleet's publishing record maps that exact head to the task.
	builder, session := newID(), newID()
	exec("INSERT INTO session (id,project_id,task_id,directed_by) VALUES ($1,$2,$3,$4)", session, project, task.Id, testOwnerEmail)
	exec("INSERT INTO execution (id,kind,state,host_id,project_id,session_id,task_id,harness,started_at,data,observation,config_ref) VALUES ($1,'agent_run','running',$2,$3,$4,$5,'codex',now(),'{}','confirmed','{}')", builder, host, project, session, task.Id)
	exec("UPDATE question SET data = data || jsonb_build_object('designBuildExecution', $1::text) WHERE id=$2", builder, selected.QuestionId)
	const number = 182
	head, branch := strings.Repeat("a", 40), "fleet/"+session
	if err := e.appStore.Write(e.ctx, &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail)}, nil, func(q *Request) error {
		return audit(q, "publishing:taskqorg/fleet", "publish_draft", nil, doc{"sourceExecutionId": builder, "commandId": "invented-command",
			"baseBranch": "main", "provider": "github", "host": "github.com", "state": "OPEN", "kind": "pull_request",
			"branch": branch, "number": number, "headSha": head}, auditExtra{ProjectID: ptr(project)})
	}); err != nil {
		t.Fatal(err)
	}
	verifier := verifierTestHeaders(t, e)
	exact := doc{"number": number, "head": head, "branch": branch}
	var got contract.DesignVerifierEvidenceReply
	e.opInto(t, "design_verifier_evidence", exact, verifier, &got)
	want := sha256hex([]byte("fleet:unsealed-selection:v1\x00" + strings.Join(sortedStrings(func() []string {
		var lines []string
		for i := range ids {
			lines = append(lines, ids[i]+" "+hashes[i])
		}
		return lines
	}()), "\n")))
	if got.Selection == nil || got.Selection.Kind != "unsealed" || got.Selection.Sha256 != want || got.Selection.QuestionId != selected.QuestionId ||
		got.Writer != builder || got.Review.Digest != want || len(got.Recipes) != 1 || got.Recipes[0].ScopeKey != scope ||
		deref(got.Recipes[0].Sha256) == "" || len(got.Review.Options) != 1 || len(got.Review.Options[0].Cases[0].Frames) != len(designMatrix) {
		t.Fatalf("unsealed selection not read as the original: %+v", got)
	}
	// A matching capture: the verifier receives exactly the selected bytes. A picture outside the selection is refused.
	exact["original"] = doc{"decision": want, "artifactId": ids[0], "sha256": hashes[0]}
	e.opInto(t, "design_verifier_evidence", exact, verifier, &got)
	if got.Original == nil || got.Original.Base64 != base64.StdEncoding.EncodeToString(objects[hashes[0]]) {
		t.Fatal("the verifier did not receive the selected original bytes")
	}
	otherID, otherHash := retain("other.png", 9, 1440, 900)
	exact["original"] = doc{"decision": want, "artifactId": otherID, "sha256": otherHash}
	if code, _ := e.callJSON(t, "POST", "/api/ops/design_verifier_evidence", exact, verifier); code != 409 {
		t.Fatalf("a picture outside the selection obtained original bytes: %d", code)
	}
	exact["original"] = doc{"decision": strings.Repeat("e", 64), "artifactId": ids[0], "sha256": hashes[0]}
	if code, _ := e.callJSON(t, "POST", "/api/ops/design_verifier_evidence", exact, verifier); code != 409 {
		t.Fatalf("an obsolete decision obtained original bytes: %d", code)
	}
	delete(exact, "original")
	// A selection by anyone except the owner never counts.
	exec("UPDATE question SET answered_by='builder@example.com', asked_by='builder@example.com' WHERE id=$1", selected.QuestionId)
	if code, _ := e.callJSON(t, "POST", "/api/ops/design_verifier_evidence", exact, verifier); code != 409 {
		t.Fatalf("a non-owner selection was accepted: %d", code)
	}
}

func sortedStrings(s []string) []string {
	for i := range s {
		for j := i + 1; j < len(s); j++ {
			if s[j] < s[i] {
				s[i], s[j] = s[j], s[i]
			}
		}
	}
	return s
}
