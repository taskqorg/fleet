package main

import (
	"bytes"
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
	"time"

	"fleet/contract"
)

// A generated report and a declared legacy encoding must keep their MIME metadata on the raw route,
// even when a byte range splits a UTF-8 character. Unlabeled text and unrelated media retain their types.
func TestRawResultMediaType(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_GATEWAY_DIR", "")
	var objects sync.Map
	var reads []string
	var mu sync.Mutex
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			if r.URL.Query().Has("uploads") {
				io.WriteString(w, "<UploadId>fixture</UploadId>")
			}
			return
		case http.MethodDelete:
			objects.Delete(r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
			return
		case http.MethodPut:
			if src := r.Header.Get("X-Amz-Copy-Source"); src != "" {
				body, ok := objects.Load("/" + strings.TrimPrefix(src, "/"))
				if !ok {
					http.NotFound(w, r)
					return
				}
				objects.Store(r.URL.Path, body)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			objects.Store(r.URL.Path, body)
			w.Header().Set("ETag", `"fixture"`)
			return
		}
		body, ok := objects.Load(r.URL.Path)
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodGet {
			mu.Lock()
			reads = append(reads, r.Header.Get("Range"))
			mu.Unlock()
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body.([]byte)))
	}))
	defer store.Close()
	old, locations := storeSecretsDir, defaultLocations
	storeSecretsDir = t.TempDir()
	defaultLocations = []string{"raw-result-host"}
	t.Cleanup(func() { storeSecretsDir, defaultLocations = old, locations })
	if err := os.WriteFile(filepath.Join(storeSecretsDir, "raw-result.key"), []byte(`{"accessKeyId":"test","secretAccessKey":"test"}`), 0600); err != nil {
		t.Fatal(err)
	}
	e.registerHost(t, "raw-result-host")
	if _, err := e.ownerStore.pool.Exec(e.ctx,
		`INSERT INTO store (id,host_id,bucket,endpoint,state)
		VALUES ('raw-result','raw-result-host','fleet',$1,'reachable')`, store.URL); err != nil {
		t.Fatal(err)
	}

	const nativeReview = "raw-native-review-fixture"
	var task contract.TaskCreateReply
	e.opInto(t, "task_create", doc{"title": "Invented review report", "projectId": "hello-world", "held": true}, e.ownerHeaders(), &task)
	run := &runRecord{ID: "raw-result-test", ProjectID: ptr("hello-world"), TaskID: task.Id, Steps: []runStep{{ExecutionID: nativeReview}}}
	const report = "Привет, мир!"
	review := &pipelineReview{Report: report}
	if _, _, _, err := pipelineAgentOutput(e.ctx, e.app, run, 0, nil, review); err != nil {
		t.Fatal(err)
	}
	var reportID, hash string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT id, content_hash FROM artifact WHERE execution_id=$1 AND task_id=$2 AND name='review.md'`, nativeReview, task.Id).Scan(&reportID, &hash); err != nil {
		t.Fatal(err)
	}
	if hash != sha256hex([]byte(report)) {
		t.Fatalf("stored report SHA-256 = %s", hash)
	}

	const legacyType = "text/markdown; charset=windows-1251; variant=CommonMark"
	const csp = "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:; media-src 'self'"
	uploadFixture := func(name, media, body string) string {
		t.Helper()
		var u contract.ArtifactUploadBeginReply
		e.opInto(t, "artifact_upload_begin", doc{"name": name, "mediaType": media, "size": len(body), "projectId": *run.ProjectID}, e.ownerHeaders(), &u)
		req, err := http.NewRequest(http.MethodPut, e.server.URL+u.Url, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range e.ownerHeaders() {
			req.Header.Set(k, v)
		}
		req.Header.Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(body)-1, len(body)))
		resp, err := e.server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var saved contract.ArtifactView
		if err := json.NewDecoder(resp.Body).Decode(&saved); err != nil || resp.StatusCode != http.StatusOK || saved.Id == "" {
			t.Fatalf("fixture upload status=%d, result=%+v, error=%v", resp.StatusCode, saved, err)
		}
		return saved.Id
	}
	const legacyBody = "\xcf\xf0\xe8\xe2\xe5\xf2, \xec\xe8\xf0!"
	refPath := filepath.Join(t.TempDir(), "unlabeled.txt")
	if err := os.WriteFile(refPath, []byte(legacyBody+" (SFTP)"), 0600); err != nil {
		t.Fatal(err)
	}
	// An older SFTP gateway adds UTF-8 as a default for .txt files without reading their encoding.
	person := e.app.peopleSnapshot().person(testOwnerEmail)
	refID, _, err := pipelineRefStore(scopedRequest(e.ctx, e.app, person), *run.ProjectID, refPath,
		refFile{Name: "unlabeled.txt", MimeType: "text/plain; charset=utf-8"})
	if err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		name, id, given, want, body, disposition string
	}{
		{name: "review.md", id: reportID, want: "text/markdown; charset=utf-8", body: report},
		{name: "legacy.md", id: uploadFixture("legacy.md", legacyType, legacyBody), want: legacyType, body: legacyBody},
		{name: "unlabeled.txt", id: refID, want: "text/plain", body: legacyBody + " (SFTP)"},
		{name: "unknown.md", given: "text/markdown", want: "text/markdown", body: report},
		{name: "invalid.txt", id: uploadFixture("invalid.txt", "text/plain; *=utf-8''x", "bad parameter"),
			want: "text/plain", body: "bad parameter"},
		{name: "declared.xml", id: uploadFixture("declared.xml", "application/xml; charset=windows-1251", "<text>"+legacyBody+"</text>"),
			want: "application/xml; charset=windows-1251", body: "<text>" + legacyBody + "</text>"},
		{name: "binary.dat", given: "application/octet-stream", want: "application/octet-stream", body: "\x00\xff\x01",
			disposition: `attachment; filename="binary.dat"`},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			id := fixture.id
			if id == "" {
				var err error
				media := mediaTypeOf(fixture.name, fixture.given)
				id, _, err = saveObject(e.ctx, e.app, run.ProjectID, run.scope(), run.row(0), fixture.name, []byte(fixture.body), media)
				if err != nil {
					t.Fatal(err)
				}
			}
			check := func(rangeHeader string, status int, media, contentRange, body string) {
				t.Helper()
				req, err := http.NewRequest(http.MethodGet, e.server.URL+"/api/results/"+id, nil)
				if err != nil {
					t.Fatal(err)
				}
				for k, v := range e.ownerHeaders() {
					req.Header.Set(k, v)
				}
				if rangeHeader != "" {
					req.Header.Set("Range", rangeHeader)
				}
				resp, err := e.server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				got, err := io.ReadAll(resp.Body)
				if err != nil || string(got) != body || resp.StatusCode != status || resp.ContentLength != int64(len(body)) {
					t.Errorf("Range %q: status=%d, length=%d, body=%q, error=%v", rangeHeader, resp.StatusCode, resp.ContentLength, got, err)
				}
				for k, want := range map[string]string{
					"Content-Type": media, "Content-Security-Policy": csp, "Content-Disposition": fixture.disposition,
					"Accept-Ranges": "bytes", "Content-Range": contentRange,
				} {
					if got := resp.Header.Get(k); got != want {
						t.Errorf("Range %q: %s = %q, want %q", rangeHeader, k, got, want)
					}
				}
			}
			check("", http.StatusOK, fixture.want, "", fixture.body)
			check("bytes=1-1", http.StatusPartialContent, fixture.want, fmt.Sprintf("bytes 1-1/%d", len(fixture.body)), fixture.body[1:2])
			check("bytes=100-101", http.StatusRequestedRangeNotSatisfiable, "", fmt.Sprintf("bytes */%d", len(fixture.body)), "")
			mu.Lock()
			defer mu.Unlock()
			if len(reads) != 2 || reads[0] != "" || reads[1] != "bytes=1-1" {
				t.Errorf("object GET ranges = %q, want one full GET and one byte-range GET", reads)
			}
			reads = nil
		})
	}
	for _, filter := range []struct {
		media string
		count int64
	}{{"text/markdown", 3}, {legacyType, 1}} {
		var list contract.ArtifactListReply
		e.opInto(t, "artifact_list", doc{"mediaType": filter.media, "projectId": *run.ProjectID, "limit": 1}, e.ownerHeaders(), &list)
		if len(list.Artifacts) != 1 || list.Counts["stored"] != filter.count {
			t.Fatalf("media filter %q returned %d rows and counts %v, want one row and %d stored", filter.media, len(list.Artifacts), list.Counts, filter.count)
		}
	}
}
