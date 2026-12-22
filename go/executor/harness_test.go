package main

import (
	"encoding/json"
	"testing"
)

func j(s string) M {
	var v M
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		panic(s)
	}
	return v
}

func eq(t *testing.T, got any, want string) {
	t.Helper()
	var w any
	json.Unmarshal([]byte(want), &w)
	if enc(jClone(got)) != enc(jClone(w)) {
		t.Fatalf("got %s want %s", enc(got), want)
	}
}

// Risk: codex handshake order, resume identity, developer-role injection, approval refusal and steer correlation drift.
func TestCodexSession(t *testing.T) {
	for _, resume := range []string{"", "thread"} {
		s := &codexSession{root: "/w", resume: resume, profile: j(`{"model":"m","effort":"low","instructions":"dev","text":"task"}`), nextID: 100}
		r, _, _, _ := s.Receive(j(`{"id":1,"result":{"userAgent":"codex/9"}}`))
		want := map[bool]string{true: "thread/resume", false: "thread/start"}[resume != ""]
		if len(r) != 2 || r[1]["method"] != want || jAt(r[1], "params", "developerInstructions") != "dev" {
			t.Fatal(r)
		}
		if r, _, _, _ := s.Receive(j(`{"id":1,"result":{}}`)); len(r) != 0 {
			t.Fatal("repeated initialize answered")
		}
		next, ev, _, _ := s.Receive(j(`{"id":2,"result":{"thread":{"id":"thread"}}}`))
		if ev["harnessVersion"] != "codex/9" {
			t.Fatal(ev)
		}
		if resume != "" {
			if next[0]["method"] != "thread/inject_items" {
				t.Fatal(next)
			}
			if next, _, _, _ = s.Receive(j(`{"id":4,"result":{}}`)); next[0]["method"] != "turn/start" {
				t.Fatal(next)
			}
		}
		if s.Steer("x", "c") != nil {
			t.Fatal("steer before turn")
		}
		if project("codex", ev)["session"] != nil {
			t.Fatal("thread allocation published a reusable native identity")
		}
		_, started, _, err := s.Receive(j(`{"id":3,"result":{"turn":{"id":"turn"}}}`))
		if err != nil || project("codex", started)["session"] != "thread" {
			t.Fatalf("accepted turn did not publish the thread: %v, %v", started, err)
		}
		if r, _, _, _ := s.Receive(j(`{"id":42,"method":"item/commandExecution/requestApproval","params":{}}`)); !has(r[0], "error") {
			t.Fatal("approval granted")
		}
		f := s.Steer("more", "cmd")
		if jAt(f, "params", "expectedTurnId") != "turn" {
			t.Fatal(f)
		}
		_, ev, done, _ := s.Receive(M{"id": f["id"], "error": M{"code": -1}})
		if ev["type"] != "steer.result" || ev["ok"] != false || done {
			t.Fatal(ev)
		}
		_, ev, _, _ = s.Receive(j(`{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"collabAgentToolCall","tool":"spawnAgent","receiverThreadIds":["c"],"agentsStates":{"c":{"status":"running"}}}}}`))
		if ch := ev["children"].([]any)[0]; jAt(ch, "parentThreadId") != "thread" || jAt(ch, "binding", "model") != "m" {
			t.Fatal(ev)
		}
		if _, _, done, _ := s.Receive(j(`{"method":"turn/completed","params":{"threadId":"foreign","turn":{"id":"turn","status":"completed"}}}`)); done {
			t.Fatal("foreign thread completed the turn")
		}
		if _, _, done, _ := s.Receive(j(`{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"turn","status":"completed"}}}`)); !done {
			t.Fatal("turn not completed")
		}
	}
	s := &codexSession{resume: "saved", profile: j(`{"model":"m"}`)}
	s.Receive(j(`{"id":1,"result":{}}`))
	if _, _, _, err := s.Receive(j(`{"id":2,"result":{"thread":{"id":"other"}}}`)); err == nil {
		t.Fatal("resume identity mismatch accepted")
	}
	_, ev, _, _ := s.Receive(j(`{"method":"account/rateLimits/updated","params":{"rateLimits":{"primary":{"usedPercent":92,"windowDurationMins":10080,"resetsAt":1794400000}}}}`))
	eq(t, ev["readings"], `[{"period":"weekly","pct":92,"resetsAt":1794400000000}]`)
	eq(t, claudeLimitReading(j(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","resetsAt":1794330000,"rateLimitType":"five_hour"}}`))["readings"],
		`[{"period":"5h","status":"allowed_warning","resetsAt":1794330000000}]`)
	eq(t, claudeLimitReading(j(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","utilization":0.29,"resetsAt":1794330000,"rateLimitType":"seven_day"}}`))["readings"],
		`[{"period":"weekly","pct":29,"resetsAt":1794330000000,"status":"allowed"}]`)
}
