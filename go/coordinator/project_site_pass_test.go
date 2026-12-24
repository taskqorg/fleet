package main

import (
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// sitePassKeepsTheKey: a host gets a site's session and never its key, the key reaches the declared origin only, and a
// session is signed in to again before it ends and as soon as its grant changes.
func sitePassKeepsTheKey(t *testing.T, e *testCoordEnv) {
	const project, host, key = "site-pass-project", "site-pass-host", "invented-site-key"
	strangers := 0
	stranger := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { strangers++ }))
	defer stranger.Close()
	var signIns []string // the key of each sign-in
	life, redirect := [2]time.Duration{0, 24 * time.Hour}, false
	openProbe, rootSignIn, rootStatus := false, false, 0
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if redirect {
			http.Redirect(w, r, stranger.URL+"/login", http.StatusFound)
			return
		}
		if openProbe && r.URL.Path != "/" { // Access lets the readiness page through and signs nobody in
			w.Write([]byte(`{"status":"ok"}`))
			return
		}
		if rootSignIn {
			http.Redirect(w, r, "https://invented.cloudflareaccess.com/login", http.StatusFound)
			return
		}
		if rootStatus != 0 {
			w.WriteHeader(rootStatus)
			return
		}
		signIns = append(signIns, r.Header.Get("CF-Access-Client-Secret"))
		now := time.Now()
		claims := jsonBytes(doc{"iat": now.Add(life[0]).Unix(), "exp": now.Add(life[1]).Unix(), "n": len(signIns)})
		http.SetCookie(w, &http.Cookie{Name: siteSessionCookie, Value: "invented." + base64.RawURLEncoding.EncodeToString(claims) + ".session", Path: "/", HttpOnly: true, Secure: true})
		if openProbe {
			w.WriteHeader(http.StatusNotFound)
		}
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer site.Close()
	client := *site.Client()
	client.CheckRedirect = siteSignInClient.CheckRedirect
	shipped := siteSignInClient
	siteSignInClient = &client
	defer func() { siteSignInClient = shipped }()

	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	lifecycleSQL(t, e, `UPDATE host SET holder=$2 WHERE host_id=$1`, host, testOwnerEmail)
	target := func(id, kind string) doc {
		out := doc{"id": id, "origin": site.URL, "scope": "operator", "roles": []string{"worker"}, "authKind": kind,
			"probe": doc{"path": "/api/health", "method": "GET", "expectedStatus": 200}}
		if kind != "none" {
			out["expectedIdentity"] = "ok"
			out["probe"].(doc)["identityField"] = "status"
		}
		return out
	}
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{"id": project, "name": "Site fixture", "contextFiles": []string{"rules.md"}, "roles": doc{"worker": "coding-worker"},
			"agentSiteAccess": doc{"mode": "web", "targets": []doc{target("dev", "cloudflare_access"), target("open", "none"), target("header", "verification_header")}},
			"execution":       doc{"tools": []string{"browser"}},
			"environments":    []doc{{"hostId": host, "checkoutPath": "/invented/checkout"}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented rules."}}}}, e.ownerHeaders(), &doc{})
	root := t.TempDir()
	t.Setenv("FLEET_SECRET_DIR", root)
	install := func(value string) {
		t.Helper()
		dir := filepath.Join(root, "project-browser")
		grant := func(id, kind string, names doc) []byte {
			return jsonBytes(doc{"target": target(id, kind), "profiles": doc{"worker": "coding-worker"}, "generation": strings.Repeat("g", 32), "accessFile": "site.env", "headers": names})
		}
		if err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, "site.env"), []byte("ID=invented-id\nKEY="+value+"\n"), 0o600),
			os.WriteFile(filepath.Join(dir, project+".dev.grant.json"), grant("dev", "cloudflare_access", doc{"CF-Access-Client-Id": "ID", "CF-Access-Client-Secret": "KEY"}), 0o600),
			os.WriteFile(filepath.Join(dir, project+".header.grant.json"), grant("header", "verification_header", doc{"X-Invented": "KEY"}), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	install(key)
	ask := func(id string, more doc) (int, contract.BrowserAccessReply, string) {
		t.Helper()
		body := doc{"managed": true, "projectId": project, "targetId": id}
		for k, v := range more {
			body[k] = v
		}
		code, raw := e.callJSON(t, "POST", contract.RouteBrowserAccess.Path, body, headers)
		text := string(jsonBytes(raw))
		if strings.Contains(text, "invented-site-key") || strings.Contains(text, "invented-id") {
			t.Errorf("target %s %v: the answer carries the site's key", id, more)
		}
		return code, agentView[contract.BrowserAccessReply](raw), rawText(jsonBytes(raw["message"]))
	}
	pass := func(more doc) string {
		t.Helper()
		body := doc{"pass": true}
		for k, v := range more {
			body[k] = v
		}
		code, reply, message := ask("dev", body)
		if code != 200 || reply.Pass == nil || reply.Pass.Origin != site.URL || reply.Production != nil {
			t.Fatalf("pass: %d %s", code, message)
		}
		if left := reply.Pass.ValidUntil - nowMs(); life[1] == 24*time.Hour && left < (12*time.Hour-time.Minute).Milliseconds() {
			t.Errorf("a pass with %d ms left", left)
		}
		return reply.Pass.Cookie
	}

	// The executor's own check learns the outcome only.
	for _, id := range []string{"dev", "header"} {
		if code, reply, message := ask(id, nil); code != 200 || deref(reply.ReasonCode) != "verified" || reply.Production != nil {
			t.Errorf("check of %s: %d %v %s", id, code, deref(reply.ReasonCode), message)
		}
	}
	signIns = nil
	first := pass(nil)
	if pass(nil) != first || pass(doc{"renew": true}) != first || len(signIns) != 1 {
		t.Errorf("a new pass was not kept: %d sign-ins", len(signIns))
	}
	var recorded string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT string_agg(value::text || payload::text, ' ') FROM audit_log WHERE target=$1 AND field='pass'`,
		"site:"+project+"/dev").Scan(&recorded); err != nil || !strings.Contains(recorded, host) || strings.Contains(recorded, first) {
		t.Errorf("the record of a pass: %s, err %v", recorded, err)
	}
	install("invented-site-key-2")
	second := pass(nil)
	if second == first || !slices.Equal(signIns, []string{key, "invented-site-key-2"}) {
		t.Errorf("a changed credential kept the old pass: %d sign-ins", len(signIns))
	}
	// More than half of its life is over: still valid, renewed anyway.
	life = [2]time.Duration{-13 * time.Hour, 11 * time.Hour}
	install("invented-site-key-3")
	old := pass(nil)
	life = [2]time.Duration{0, 24 * time.Hour}
	if pass(nil) == old {
		t.Error("a pass in the second half of its life was handed out")
	}

	// The readiness page is open: the protected root gives the session, its status aside.
	openProbe = true
	install("invented-site-key-open")
	signIns = nil
	if pass(nil) == "" || !slices.Equal(signIns, []string{"invented-site-key-open"}) {
		t.Errorf("an open readiness page: %d sign-ins at the root", len(signIns))
	}
	// The check of an Access target needs that sign-in too; a header target has none to prove.
	checks := func(id, want string) {
		t.Helper()
		if code, reply, message := ask(id, nil); code != 200 || deref(reply.ReasonCode) != want {
			t.Errorf("check of %s with an open readiness page: %d %q %s, want %s", id, code, deref(reply.ReasonCode), message, want)
		}
	}
	checks("dev", "verified")
	rootStatus = http.StatusForbidden
	checks("dev", "auth_rejected")
	checks("header", "verified")
	// A busy or failing root says nothing about the credential: the host keeps its pass and asks later.
	install("invented-site-key-busy")
	for _, rootStatus = range []int{http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable} {
		checks("dev", "unexpected_status")
		if code, _, message := ask("dev", doc{"pass": true}); code != 503 {
			t.Errorf("a root that answers %d: %d %s", rootStatus, code, message)
		}
	}
	rootStatus, rootSignIn = 0, true
	checks("dev", "auth_rejected")
	install("invented-site-key-refused")
	if code, _, message := ask("dev", doc{"pass": true}); code != 409 || !strings.Contains(message, "refused the credential") {
		t.Errorf("a root that asks to sign in: %d %s", code, message)
	}
	openProbe, rootSignIn = false, false

	redirect = true
	install("invented-site-key-4")
	if code, _, message := ask("dev", doc{"pass": true}); code != 503 || !strings.Contains(message, "did not answer its check as declared") {
		t.Errorf("a redirecting site: %d %s", code, message)
	}
	if strangers != 0 {
		t.Error("the sign-in followed a redirect to another host")
	}
	redirect = false
	if err := os.Remove(filepath.Join(root, "project-browser", project+".dev.grant.json")); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{
		"dev":    "the owner has not installed a grant for this site. Next: ",
		"open":   "needs no sign-in. Next: open it without a pass.",
		"header": "gives no session",
		"absent": "it declares dev, open, header. Next: use one of these.",
	} {
		if code, _, message := ask(id, doc{"pass": true}); code < 400 || code >= 500 || !strings.HasPrefix(message, "No pass for project "+project+", target "+id+": ") || !strings.Contains(message, want) {
			t.Errorf("refusal for %s: %d %s", id, code, message)
		}
	}
	// One approval by the owner, asked from another project's Problem, installs the grants Fleet can write itself. They
	// read the key from Fleet's own account file, so replacing that file replaces their key.
	account := func(value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, "project-browser", siteAgentsFile), jsonBytes(doc{"clientId": "invented-id", "clientSecret": value}), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	account("invented-site-key-5")
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data) VALUES ('site-problem','problem:invented:site','direct','fleet','Invented','{}')`)
	code, asked := e.callJSON(t, "POST", "/api/ops/problem_escalate", doc{"id": "site-problem", "kind": "authority", "text": "Invented reason",
		"siteAccessTargets": []string{project + "/dev", project + "/open", project + "/header"}}, e.ownerHeaders())
	if code != 200 {
		t.Fatalf("one question for the sites of another project: %d %v", code, asked)
	}
	grantFile := filepath.Join(root, "project-browser", project+".dev.grant.json")
	if _, err := os.Stat(grantFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a grant before the owner's answer: %v", err)
	}
	if code, reply := e.callJSON(t, "POST", "/api/ops/question_answer", doc{"questionId": asked["questionId"], "answer": approveSiteAccess}, e.ownerHeaders()); code != 200 {
		t.Fatalf("the owner's approval: %d %v", code, reply)
	}
	signIns = nil
	pass(nil)
	account("invented-site-key-6")
	pass(nil)
	if !slices.Equal(signIns, []string{"invented-site-key-5", "invented-site-key-6"}) {
		t.Errorf("an approved grant signed in %d times", len(signIns))
	}
	if code, reply, message := ask("open", nil); code != 200 || reply.Generation == nil {
		t.Errorf("an approved open site: %d %s", code, message)
	}
	if err := os.Remove(grantFile); err != nil {
		t.Fatal(err)
	}
	if code, _, message := ask("dev", doc{"pass": true}); code != 409 {
		t.Errorf("a removed grant still opens the site: %d %s", code, message)
	}

	headers = map[string]string{"Authorization": "Bearer " + e.registerHost(t, "site-pass-guest")}
	lifecycleSQL(t, e, `UPDATE host SET holder='agents@trial.test' WHERE host_id='site-pass-guest'`)
	if code, _, message := ask("dev", doc{"pass": true}); code != 403 || !strings.Contains(message, "not held by the Fleet owner") {
		t.Errorf("a host of another person: %d %s", code, message)
	}
}
