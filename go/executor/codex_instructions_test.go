package main

import (
	"os/exec"
	"strings"
	"testing"
)

// Requirement: Codex starts with developer instructions of any size; they travel over the app-server protocol, and the
// process arguments stay small.
// Risk: 2026-11-30 bot DAM PM (project dam): its memory grew the instructions past Linux's 128 KiB limit for one
// argument, and every launch failed with `fork/exec codex: argument list too long` (207 runs in 8.5 hours).
func TestCodexLargeInstructionsStayOutOfArgv(t *testing.T) {
	bin, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no `true` executable to spawn")
	}
	text := strings.Repeat("memory line\n", 2<<20/12) // 2 MiB: over one argument's limit on Linux and all of argv on macOS
	cmd := exec.Command(bin, "exec", "--json", "-c", "project_doc_max_bytes=0", "prompt")
	runtime, _ := prepareInstructions("codex", M{"agentConfig": M{"instructions": text}, "text": "task"}, "", attemptContext{}, nil)
	h := harness{"codex"}
	h.WireMCP(cmd, runtime, M{"fleet": M{"command": "fleet", "args": []any{"mcp"}}}, nil)
	launch, sess := h.Protocol(cmd, "/work", "", runtime, nil)
	if err := launch.Run(); err != nil {
		t.Fatalf("spawn with %d bytes of instructions: %v", len(text), err)
	}
	frames, _, _, err := sess.Receive(M{"id": 1, "result": M{}})
	if err != nil || len(frames) != 2 || jAt(frames[1], "params", "developerInstructions") != jStr(runtime, "agentConfig", "instructions") {
		t.Fatal("protocol does not carry the instructions", err)
	}
}

// Requirement: a resumed Codex thread receives Fleet's developer instructions once; the same text is not appended
// again on the next resume, changed text is.
// Risk: 2026-11-25 HAL0 (C-FLT-592) appended the same ~46 KB instructions on every 5-minute wake; each copy stayed in
// the native history, so context grew ~10k tokens per turn to ~400k tokens per "no changes" reply.
func TestCodexResumeInjectsInstructionsOnce(t *testing.T) {
	marks := t.TempDir()
	open := func(native, text string) (first string, s *codexSession) {
		t.Helper()
		s = &codexSession{profile: M{"agentConfig": M{"instructions": text}, "text": "task"}, root: "/work", resume: native, marks: marks}
		if _, _, _, err := s.Receive(M{"id": 1, "result": M{}}); err != nil {
			t.Fatal(err)
		}
		thread := native
		if thread == "" {
			thread = "th-1"
		}
		frames, _, _, err := s.Receive(M{"id": 2, "result": M{"thread": M{"id": thread}}})
		if err != nil || len(frames) != 1 {
			t.Fatal(frames, err)
		}
		if m, _ := frames[0]["method"].(string); m == "thread/inject_items" {
			if _, _, _, err := s.Receive(M{"id": 4, "result": M{}}); err != nil {
				t.Fatal(err)
			}
		}
		m, _ := frames[0]["method"].(string)
		return m, s
	}
	if m, _ := open("", "rules A"); m != "turn/start" {
		t.Fatalf("new thread first frame = %s, want turn/start", m)
	}
	if m, _ := open("th-1", "rules A"); m != "turn/start" {
		t.Fatalf("resume with the same instructions sends %s, want turn/start without a second copy", m)
	}
	if m, _ := open("th-1", "rules B"); m != "thread/inject_items" {
		t.Fatalf("resume with changed instructions sends %s, want thread/inject_items", m)
	}
	if m, _ := open("th-1", "rules B"); m != "turn/start" {
		t.Fatalf("resume after the injection sends %s, want turn/start", m)
	}
	// A thread with no mark (from before marks, or another executor root) still gets the instructions.
	if m, _ := open("th-unknown", "rules B"); m != "thread/inject_items" {
		t.Fatalf("resume of an unmarked thread sends %s, want thread/inject_items", m)
	}
}
