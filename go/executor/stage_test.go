package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fleet/contract"
)

// A resumed session can stage the same path again. A failed download must
// leave the preceding complete input available for retry.
func TestStageInputsRepeatAndReplace(t *testing.T) {
	input := t.TempDir()
	t.Setenv("FLEET_CF_ACCESS_FILE", filepath.Join(input, "none"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == contract.RouteArtifactsGet.Path {
			var request contract.HostArtifactGetRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			json.NewEncoder(w).Encode(M{"url": "http://" + r.Host + "/blob/" + request.ArtifactId})
			return
		}
		if r.URL.Path == "/blob/short" {
			w.Header().Set("Content-Length", "8")
			w.Write([]byte("partial"))
			return
		}
		w.Write([]byte(strings.TrimPrefix(r.URL.Path, "/blob/")))
	}))
	defer server.Close()
	e := &executor{url: server.URL, token: "t", host: "h"}
	const rel = "nested/input"
	for _, step := range []struct {
		execution, artifact, want string
		fail                      bool
	}{
		{"first", "original", "original", false},
		{"resume", "original", "original", false},
		{"updated", "replaced", "replaced", false},
		{"interrupted", "short", "replaced", true},
		{"retry", "complete", "complete", false},
	} {
		t.Run(step.execution, func(t *testing.T) {
			err := e.stageArtifactInputs([]contract.InputArtifact{{ArtifactId: step.artifact, Path: rel}}, input, step.execution, nil)
			if (err != nil) != step.fail {
				t.Fatalf("staging error = %v, want failure = %v", err, step.fail)
			}
			got, err := os.ReadFile(filepath.Join(input, rel))
			if err != nil || string(got) != step.want {
				t.Fatalf("staged bytes = %q, %v, want %q", got, err, step.want)
			}
		})
	}
}
