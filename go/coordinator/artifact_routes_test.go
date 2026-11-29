package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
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
		if r.Method == http.MethodPut {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			objects.Store(r.URL.Path, body)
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

	run := &runRecord{ID: "raw-result-test", ProjectID: ptr("hello-world"), Steps: []runStep{{}}}
	const report = "Привет, мир!"
	review := &pipelineReview{Report: report}
	if _, _, err := pipelineAgentOutput(e.ctx, e.app, run, 0, nil, review); err != nil {
		t.Fatal(err)
	}
	var reportID, hash string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT id, content_hash FROM artifact WHERE execution_id=$1 AND name='review.md'`, run.row(0)).Scan(&reportID, &hash); err != nil {
		t.Fatal(err)
	}
	if hash != sha256hex([]byte(report)) {
		t.Fatalf("stored report SHA-256 = %s", hash)
	}

	const legacyType = "text/markdown; charset=windows-1251; variant=CommonMark"
	const csp = "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:; media-src 'self'"
	for _, fixture := range []struct {
		name, id, given, want, body, disposition string
	}{
		{name: "review.md", id: reportID, want: "text/markdown; charset=utf-8", body: report},
		{name: "legacy.md", given: legacyType, want: legacyType, body: "\xcf\xf0\xe8\xe2\xe5\xf2, \xec\xe8\xf0!"},
		{name: "unknown.md", given: "text/markdown", want: "text/markdown", body: report},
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
}
