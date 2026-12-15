package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// FLT-72: a Claude worker must spawn with 2 MiB of resolved instructions. Passing the
// prompt in argv exceeds Linux's per-argument limit and macOS's total argument limit.
func TestClaudeLargeInstructionsStayOutOfArgv(t *testing.T) {
	e, root := scriptExecutor(t)
	defer e.db.Close()
	const execution, cid, sid = "claude-large-prompt", "start", "session"
	dir := e.commandDir(sid, "")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("α\r\n", (2<<20)/4)
	harness := filepath.Join(dir, "fake-claude")
	const fixture = `#!/bin/sh
prompt=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --system-prompt) exit 1 ;;
    --system-prompt-file) shift; prompt=$1 ;;
  esac
  shift
done
case "$prompt" in "$TMPDIR/"*) ;; *) exit 1 ;; esac
cmp -s "$prompt" expected-prompt || exit 1
read -r user || exit 1
[ "$user" = task ] || exit 1
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"ok"}'
`
	if err := os.WriteFile(harness, []byte(fixture), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "expected-prompt"), []byte(text+workerFileRules), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := newCmd(harness, dir)
	runtime, _ := prepareInstructions("claude", M{"agentConfig": M{"instructions": text}, "text": "task"}, "", attemptContext{}, nil)
	command := typedCommand(M{"id": cid, "executionId": execution, "sessionId": sid, "kind": "start", "payload": M{"harness": "claude"}})
	if err := e.launch(execution, cid, sid); err != nil {
		t.Fatal(err)
	}
	l, err := e.spawnWorker(command, workerSpec{
		Kind: "harness", Execution: execution, CommandId: cid, Session: sid,
		DataDir: root, Dir: dir, Work: dir, Root: dir, Harness: "claude", NativeInput: "task\n",
		CmdPath: cmd.Path, CmdArgs: cmd.Args, CmdDir: cmd.Dir, Profile: runtime,
	}, nil)
	if err != nil {
		t.Fatalf("spawn with %d bytes of instructions: %v", len(text), err)
	}
	e.live[execution] = l
	t.Cleanup(func() { _ = workerStop(l.worker.sock, "") })
	settle(t, e, execution)
	if got := lastReceipt(e, cid); got != "completed" {
		t.Fatalf("receipt = %q, want completed", got)
	}
	if _, err := os.Stat(runTempDir(root, execution)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("run temporary directory survived cleanup: %v", err)
	}
}
