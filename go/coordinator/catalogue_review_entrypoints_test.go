package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"fleet/contract"
)

func addReviewCatalogueMethods(t *testing.T, e *testCoordEnv, added ...doc) {
	t.Helper()
	h := e.ownerHeaders()
	var head contract.DefinitionGetReply
	e.opInto(t, "definition_get", doc{"kind": "catalogue", "id": "catalogue"}, h, &head)
	var content doc
	if err := json.Unmarshal([]byte(head.Text), &content); err != nil {
		t.Fatal(err)
	}
	methods := content["methods"].([]any)
	for _, m := range added {
		methods = append(methods, m)
	}
	content["methods"] = methods
	e.opInto(t, "definition_save", doc{"kind": "catalogue", "id": "catalogue", "baseRevision": head.Revision, "content": doc{"catalogue": content}, "message": "Review fixtures"}, h, &doc{})
}

func TestLegacyBlankCapabilityRecommendationStaysRunnable(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	const project, method = "hello-world", "legacy-promoted"
	addReviewCatalogueMethods(t, e, doc{"id": method, "name": "Legacy Promote", "scope": project, "pipeline": "coding-task.json"})
	lifecycleSQL(t, e, `INSERT INTO project_recommendation (id,project_id,method_id,actor) VALUES ($1,$2,$3,'legacy-owner')`, "recommendation:"+project, project, method)
	var legacy, web contract.CatalogueReply
	e.opInto(t, "catalogue", doc{"projectId": project}, h, &legacy)
	e.opInto(t, "catalogue", doc{"projectId": project, "capability": "web-research"}, h, &web)
	if got, _ := jsonString(legacy.RecommendedMethod); got != method {
		t.Errorf("unscoped recommendation = %q, want %q", got, method)
	}
	if got, _ := jsonString(web.RecommendedMethod); got != "search-basic" {
		t.Errorf("scoped search = %q, want search-basic", got)
	}
	var run contract.PipelineRunReply
	e.opInto(t, "pipeline_run", doc{"projectId": project, "requestId": "legacy-promoted-runnable", "query": "fixture", "wait": false}, h, &run)
	if deref(run.SelectedMethod) != method || deref(run.PipelineId) != "coding-task" {
		t.Errorf("unscoped run selected %q / %q", deref(run.SelectedMethod), deref(run.PipelineId))
	}
	status, reply := e.callJSON(t, "POST", "/api/ops/recommendation_set", doc{"projectId": project, "methodId": method}, h)
	if status != 200 || reply["id"] != "recommendation:"+project {
		t.Errorf("legacy write HTTP %d %v", status, reply)
	}
}

func installReviewLabStore(t *testing.T, e *testCoordEnv) {
	t.Helper()
	const host, store = "compare-fixture-host", "compare-fixture-store"
	e.registerHost(t, host)
	var objects sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(400)
				return
			}
			objects.Store(r.URL.Path, b)
			return
		}
		v, ok := objects.Load(r.URL.Path)
		if !ok {
			http.NotFound(w, r)
			return
		}
		b := v.([]byte)
		if r.Header.Get("Range") == "bytes=0-0" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", len(b)))
			w.WriteHeader(206)
			_, _ = w.Write(b[:1])
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(b)
		}
	}))
	t.Cleanup(srv.Close)
	oldSecrets, oldLocations := storeSecretsDir, defaultLocations
	storeSecretsDir, defaultLocations = t.TempDir(), []string{host}
	t.Cleanup(func() { storeSecretsDir, defaultLocations = oldSecrets, oldLocations })
	if err := os.WriteFile(filepath.Join(storeSecretsDir, store+".key"), []byte(`{"accessKeyId":"fixture","secretAccessKey":"fixture"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO store (id,host_id,bucket,endpoint,state) VALUES ($1,$2,'fleet',$3,'reachable')`, store, host, srv.URL)
}

func TestLabCompareAndPromoteKeepsRequestedCapability(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	const project = "hello-world"
	installReviewLabStore(t, e)
	e.opInto(t, "lab_examples_add", doc{"projectId": project, "approved": true, "examples": []doc{{"id": "compare-scope-fixture", "use_case_id": "fleet:UC1", "version": 1, "origin": "synthetic", "prompt": "Never launched.", "checks": []doc{{"id": "noop", "run": "true"}}, "split": "held_out"}}}, h, &contract.LabExamplesAddReply{})
	method := func(id, capability, pipeline string) doc {
		return doc{"id": id, "name": id, "capability": capability, "scope": project, "pipeline": pipeline + ".json"}
	}
	addReviewCatalogueMethods(t, e, method("same-id", "web-research", "search-basic"), method("other-web", "web-research", "search-basic"), method("same-id", "coding", "coding-task"), method("coding-only", "coding", "coding-task"), method("ambiguous-web", "web-research", "search-basic"), method("ambiguous-web", "web-research", "coding-task"))
	request := func(first string) doc {
		return doc{"projectId": project, "capability": "web-research", "methods": []string{first, "other-web"}, "baseline": first, "useCase": "fleet:UC1"}
	}
	var compared contract.LabCompareMethodsReply
	e.opInto(t, "lab_compare_methods", request("same-id"), h, &compared)
	var variantsJSON []byte
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT variants FROM experiment WHERE id=$1`, compared.ExperimentId).Scan(&variantsJSON); err != nil {
		t.Fatal(err)
	}
	var variants []labVariant
	if err := json.Unmarshal(variantsJSON, &variants); err != nil {
		t.Fatal(err)
	}
	if len(variants) != 2 || variants[0].PipelineID != "search-basic" || deref(variants[0].CatalogueCapability) != "web-research" {
		t.Errorf("wrong baseline: %s", variantsJSON)
	}
	var promoted contract.LabPromoteReply
	e.opInto(t, "lab_promote", doc{"experimentId": compared.ExperimentId, "variant": "same-id"}, h, &promoted)
	rec := agentView[contract.RecommendationSetReply](promoted.Recommendation)
	if !strings.HasSuffix(rec.Id, ":web-research") {
		t.Errorf("promotion recommendation: %s", rec.Id)
	}
	for _, tc := range []struct {
		method string
		status int
	}{{"coding-only", 404}, {"ambiguous-web", 400}} {
		status, reply := e.callJSON(t, "POST", "/api/ops/lab_compare_methods", request(tc.method), h)
		if status != tc.status {
			t.Errorf("compare %s HTTP %d %v, want %d", tc.method, status, reply, tc.status)
		}
	}
}

func TestScopedRecommendationWriteLeavesLegacyRow(t *testing.T) {
	e := openTestCoordinator(t, false)
	roleProject(t, e, "fleet", nil)
	h := e.ownerHeaders()
	e.opInto(t, "recommendation_set", doc{"projectId": "fleet", "methodId": "search-basic"}, h, &contract.RecommendationSetReply{})

	body := doc{"projectId": "fleet", "methodId": "fdesign", "capability": "design"}
	if code, reply := e.callJSON(t, "POST", "/api/ops/recommendation_set", body, h); code != 400 {
		t.Fatalf("legacy endpoint received scoped intent: HTTP %d %v", code, reply)
	}
	outsider := e.ownerHeaders()
	outsider["X-Fleet-Person"] = "outsider@trial.test"
	if code, reply := e.callJSON(t, "POST", "/api/ops/recommendation_set_scoped", body, outsider); code != 404 {
		t.Fatalf("outside project scoped write: HTTP %d %v", code, reply)
	}
	var saved contract.RecommendationSetReply
	e.opInto(t, "recommendation_set_scoped", body, h, &saved)
	if saved.Id != "recommendation:fleet:design" {
		t.Fatalf("scoped write returned %q", saved.Id)
	}
	var legacy, scoped string
	err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT method_id FROM project_recommendation WHERE project_id='fleet'),
		(SELECT method_id FROM project_recommendation_by_capability WHERE project_id='fleet' AND capability='design')`).Scan(&legacy, &scoped)
	if err != nil || legacy != "search-basic" || scoped != "fdesign" {
		t.Fatalf("legacy=%q scoped=%q err=%v", legacy, scoped, err)
	}
}

func TestLegacyConfiguredBlankCapabilityStaysRunnableWithoutSavedSelection(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	const project, method = "legacy-blank-setting", "legacy-configured-promotion"
	e.opInto(t, "project_create", doc{"id": project, "requestId": project,
		"content": doc{
			"settings":     doc{"id": project, "name": project, "recommendedMethod": method, "contextFiles": []string{"rules.md"}},
			"contextFiles": []doc{{"path": "rules.md", "text": "Local catalogue fixture."}},
		}}, h, &projectWriteResult{})
	addReviewCatalogueMethods(t, e, doc{"id": method, "name": "Configured historical promotion", "scope": project, "pipeline": "coding-task.json"})

	var saved int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM project_recommendation WHERE project_id=$1`, project).Scan(&saved); err != nil || saved != 0 {
		t.Fatalf("fixture has %d saved recommendations, err %v", saved, err)
	}
	for _, tc := range []struct{ capability, want, source string }{
		{"", method, "project"},
		{"web-research", "search-basic", "shared"},
	} {
		args := doc{"projectId": project}
		if tc.capability != "" {
			args["capability"] = tc.capability
		}
		var reply contract.CatalogueReply
		e.opInto(t, "catalogue", args, h, &reply)
		got, _ := jsonString(reply.RecommendedMethod)
		source, _ := jsonString(reply.RecommendationSource)
		if got != tc.want || source != tc.source {
			t.Errorf("catalogue(%q) chose %q (%s), want %q (%s)", tc.capability, got, source, tc.want, tc.source)
		}
	}
	var run contract.PipelineRunReply
	e.opInto(t, "pipeline_run", doc{"projectId": project, "requestId": "legacy-configured-pipeline", "query": "fixture", "wait": false}, h, &run)
	if deref(run.SelectedMethod) != method || deref(run.PipelineId) != "coding-task" {
		t.Errorf("unscoped pipeline chose %q / %q", deref(run.SelectedMethod), deref(run.PipelineId))
	}
}
