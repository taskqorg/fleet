package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"fleet/contract"
)

// Requirement: the owner records a page the browser loaded (action browser-call) only from the run's own browser
// process, in a generation the run's guardian holds with the granted Chromium, and only while the production
// browser authority is still current; every other caller is refused before the page reaches the run.
func TestBrowserCallOwnerGate(t *testing.T) {
	pid := os.Getpid()
	self, err := identity(pid)
	if err != nil {
		t.Skipf("process identity unavailable: %v", err)
	}
	generation := "g"
	current := true
	coordinator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		answer := "other"
		if current {
			answer = generation
		}
		_, _ = w.Write([]byte(`{"managed":true,"generation":"` + answer + `"}`))
	}))
	defer coordinator.Close()
	const chromium = "/invented/chromium"
	var recorded []string
	record := true
	owner := func() *mcpOwner {
		store := &workerMCPStore{}
		store.setRoot(pid, self)
		o := &mcpOwner{local: store, generations: map[string]*mcpGeneration{"gen": {guardian: pid, guardianID: self,
			targets: map[string]mcpTarget{"fleet-browser-chromium": {path: chromium}}}}}
		o.browser = &browserAuthority{Node: exe(), Config: M{"executable": chromium}, Fence: &siteBrowserFence{
			Coordinator: coordinator.URL, Request: contract.BrowserAccessRequest{ProjectId: "cs", Generation: &generation}}}
		o.onBrowserCall = func(path string) bool {
			recorded = append(recorded, path)
			return record
		}
		return o
	}
	call := func(o *mcpOwner, gen string) (M, error) {
		reply, _, _, err := o.generationRequest(nil, pid, ownerRequest{Action: "browser-call", Generation: gen, Path: "/admin/orders"})
		return reply, err
	}
	if reply, err := call(owner(), "gen"); err != nil || reply["recorded"] != true || len(recorded) != 1 {
		t.Fatalf("granted browser call: %v %v %v", reply, err, recorded)
	}
	record = false
	if reply, err := call(owner(), "gen"); err != nil || reply["recorded"] != false {
		t.Fatalf("an unrecorded page answered %v %v", reply, err)
	}
	record = true
	recorded = nil
	for name, change := range map[string]func(*mcpOwner) string{
		"unknown generation": func(*mcpOwner) string { return "stale" },
		"another executable": func(o *mcpOwner) string { o.browser.Node = "/bin/sh"; return "gen" },
		"no browser":         func(o *mcpOwner) string { o.browser = nil; return "gen" },
		"another chromium":   func(o *mcpOwner) string { o.browser.Config["executable"] = "/invented/other"; return "gen" },
		"guardian lost":      func(o *mcpOwner) string { o.generations["gen"].guardianID = "invented"; return "gen" },
		"fenced execution":   func(o *mcpOwner) string { o.local.fence(); return "gen" },
		"no authority fence": func(o *mcpOwner) string { o.browser.Fence = nil; return "gen" },
		"authority revoked":  func(*mcpOwner) string { current = false; return "gen" },
	} {
		o := owner()
		gen := change(o)
		if reply, err := call(o, gen); err == nil {
			t.Errorf("%s: browser call answered %v", name, reply)
		}
		current = true
	}
	if len(recorded) != 0 {
		t.Fatalf("refused calls recorded %v", recorded)
	}
}
