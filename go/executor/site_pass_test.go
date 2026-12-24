package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
)

// sitePassFollowsNoRedirect: the saved session opens its own host only, also when that host redirects elsewhere, and a
// script that asks before every run gets a renewed pass before the old one ends.
func sitePassFollowsNoRedirect(t *testing.T) {
	var strangerSaw []string
	stranger := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		strangerSaw = append(strangerSaw, r.Header.Get("Cookie"))
	}))
	defer stranger.Close()
	signedIn := 0
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("CF_Authorization"); err == nil && c.Value == "invented-session" {
			signedIn++
		}
		http.Redirect(w, r, stranger.URL+"/login", http.StatusFound)
	}))
	defer site.Close()

	status, life, edge := 200, 24*time.Hour, false
	var asked atomic.Int32
	var silent atomic.Bool
	fleet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if silent.Load() {
			_, _ = io.Copy(io.Discard, r.Body) // the server notices a client that left only after the body
			<-r.Context().Done()
			return
		}
		if edge {
			http.Error(w, "<html>invented edge page</html>", http.StatusForbidden)
			return
		}
		if status != 200 {
			w.WriteHeader(status)
			w.Write([]byte(`{"message":"No pass for project cs, target dev: invented cause. Next: invented step."}`))
			return
		}
		now := time.Now()
		_ = json.NewEncoder(w).Encode(M{"clientId": "", "clientSecret": "", "pass": contract.SitePass{Cookie: "invented-session", IssuedAt: now.UnixMilli(),
			Origin: strings.Replace(site.URL, "127.0.0.1", "localhost", 1), RenewAfter: now.Add(life - 12*time.Hour).UnixMilli(), ValidUntil: now.Add(life).UnixMilli()}})
	}))
	defer fleet.Close()
	dir := t.TempDir()
	h := passHost{url: fleet.URL, patience: 100 * time.Millisecond, keep: filepath.Join(dir, "keep"), secretFile: mustWriteCleanup(t, filepath.Join(dir, "secret"), strings.Repeat("s", 40))}
	out := filepath.Join(dir, "state")
	run := func(wantAsked int, args ...string) (string, error) {
		t.Helper()
		asked.Store(0)
		var said strings.Builder
		err := h.run(t.Context(), append([]string{"cs", "dev", "--out", out}, args...), &said)
		if asked := asked.Load(); int(asked) != wantAsked {
			t.Errorf("%v asked Fleet %d times, want %d", args, asked, wantAsked)
		}
		if strings.Contains(said.String(), "invented-session") {
			t.Error("the command printed the session")
		}
		return said.String(), err
	}
	said, err := run(1)
	noErr(t, err)
	if !strings.Contains(said, "signed in until ") {
		t.Errorf("answer: %s", said)
	}
	if st, err := os.Stat(out); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("saved file: %v %v", st, err)
	}
	raw, _ := os.ReadFile(out)
	if c := jArr(decM(string(raw)), "cookies"); len(c) != 1 || jStr(c[0], "domain") != "localhost" || jStr(c[0], "name") != "CF_Authorization" {
		t.Errorf("storage state names %d cookies", len(c))
	}
	_, err = run(0, "--curl") // the kept pass
	noErr(t, err)
	if b, err := exec.Command("curl", "-skL", "-b", out, strings.Replace(site.URL, "127.0.0.1", "localhost", 1)).CombinedOutput(); err != nil {
		t.Fatalf("curl: %v %s", err, b)
	}
	if signedIn != 1 || len(strangerSaw) != 1 || strangerSaw[0] != "" {
		t.Errorf("the site saw the session %d times, the other host %q", signedIn, strangerSaw)
	}

	// An hour later Fleet confirms the pass, so a changed site does not wait for the renewal.
	keep := filepath.Join(dir, "keep", "cs+dev.json")
	due := func(in time.Duration) { // as if that much time had passed
		t.Helper()
		st, err := os.Stat(keep)
		noErr(t, err)
		noErr(t, os.Chtimes(keep, st.ModTime().Add(-in), st.ModTime().Add(-in)))
	}
	due(61 * time.Minute)
	_, err = run(1)
	noErr(t, err)
	_, err = run(0)
	noErr(t, err)

	// Fleet accepts the connection and never answers: one short wait, then the kept pass at once.
	silent.Store(true)
	due(61 * time.Minute)
	if said, err = run(1); err != nil || !strings.Contains(said, "the kept pass goes on") {
		t.Errorf("Fleet is silent and the pass is valid: %q %v", said, err)
	}
	_, err = run(0)
	noErr(t, err)
	silent.Store(false)
	due(6 * time.Minute)
	_, err = run(1)
	noErr(t, err)

	life = 12 * time.Hour
	_, err = run(1, "--renew")
	noErr(t, err)
	_, err = run(1) // half of its life is over
	noErr(t, err)
	status = 503
	if said, err = run(1); err != nil || !strings.Contains(said, "the kept pass goes on") {
		t.Errorf("Fleet is away and the pass is valid: %q %v", said, err)
	}
	due(6 * time.Minute)
	status, edge = 200, true // not Fleet's answer: no reason to drop a valid pass
	if said, err = run(1); err != nil || !strings.Contains(said, "the kept pass goes on") {
		t.Errorf("an edge page answers and the pass is valid: %q %v", said, err)
	}
	due(6 * time.Minute)
	status, edge = 409, false
	if _, err = run(1); err == nil || err.Error() != "No pass for project cs, target dev: invented cause. Next: invented step." {
		t.Errorf("refused: %v", err)
	}
	status = 503
	if _, err = run(1); err == nil {
		t.Error("a refused pass was used again")
	}
}
