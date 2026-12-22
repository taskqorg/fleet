package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The host publishes a run from the worktree of that run's own commands, and refuses when they name two.
func TestPublishingSourceWorktree(t *testing.T) {
	e, _ := scriptExecutor(t)
	add := func(id, execution, session, kind, key string) string {
		_, err := e.db.Exec("INSERT INTO commands(id,body,terminal) VALUES(?,?,1)", id,
			enc(M{"id": id, "executionId": execution, "sessionId": session, "kind": kind, "payload": M{"workspaceKey": key}}))
		noErr(t, err)
		dir := filepath.Join(e.commandDir(session, key), "worktree")
		noErr(t, os.MkdirAll(dir, 0o700))
		write(t, filepath.Join(dir, ".git"), "gitdir: /invented/metadata\n")
		return dir
	}
	want := map[string]string{"plain": add("1", "plain", "s1", "start", ""), "workspace": add("2", "workspace", "s1", "input", "key"), "two": ""}
	add("3", "two", "s1", "start", "")
	add("4", "two", "s2", "input", "")
	for execution, dir := range want {
		if got, err := e.publishingSourceWorktree(execution); got != dir || (err == nil) != (dir != "") {
			t.Errorf("%s: %q, %v, want %q", execution, got, err, dir)
		}
	}
}
