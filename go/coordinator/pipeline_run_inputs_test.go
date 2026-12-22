package main

import (
	"encoding/json"
	"testing"

	"fleet/contract"
)

// pipeline_run inputs: each path is a distinct relative file path outside Fleet's reserved folders, checked before any
// artifact read.
func TestPipelineRunInputPaths(t *testing.T) {
	for _, bad := range [][]contract.PipelineRunInput{
		{{Path: "../passport.jpg", ArtifactId: new("a")}},
		{{Path: "/etc/passwd", ArtifactId: new("a")}},
		{{Path: "__fleet_control/pipeline.json", ArtifactId: new("a")}},
		{{Path: "", ArtifactId: new("a")}},
		{{Path: "a.jpg", ArtifactId: new("a")}, {Path: "a.jpg", ArtifactId: new("b")}},
	} {
		if _, _, err := pipelineRunInputs(&Request{}, "dam", bad); err == nil {
			t.Fatalf("inputs %v must be refused", bad)
		}
	}
	if out, refs, err := pipelineRunInputs(&Request{}, "dam", nil); err != nil || len(out) != 0 || len(refs) != 0 {
		t.Fatalf("no inputs: %v %v %v", out, refs, err)
	}
}

// A promoted method carries its overrides (the Lab variant's profile): pipeline_run reads them from the catalogue.
func TestPipelineCatalogueMethodOverrides(t *testing.T) {
	c := rawObject{"configuredMethod": jsonBytes("m"), "methods": json.RawMessage(`[{"id":"m","capability":"document-recognition","pipeline":"doc-recognize-agent.json","overrides":{"profile":"doc-reader-codex"}}]`)}
	if err := scopeCatalogue(c, "document-recognition"); err != nil {
		t.Fatal(err)
	}
	method := agentView[labMethod](c["recommendedEntry"])
	var o pipelineOverrides
	if err := json.Unmarshal(method.Overrides, &o); err != nil || o.Profile != "doc-reader-codex" {
		t.Fatalf("method overrides lost: %s %v", method.Overrides, err)
	}
}
