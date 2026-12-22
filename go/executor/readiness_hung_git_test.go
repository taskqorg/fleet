package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func readinessHungGitFixture(t *testing.T) (string, string, string, M) {
	t.Helper()
	path, _, _, cmd := pendingReadinessFixture(t, false)
	gitPath, entered, release := filepath.Join(filepath.Dir(path), "bin"), filepath.Join(filepath.Dir(path), "git-entered"), filepath.Join(filepath.Dir(path), "git-release")
	noErr(t, os.Mkdir(gitPath, 0o700))
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$$\" > %q\nwhile [ ! -f %q ]; do /bin/sleep 0.02; done\n", entered, release)
	noErr(t, os.WriteFile(filepath.Join(gitPath, "git"), []byte(script), 0o700))
	t.Setenv("PATH", gitPath+string(os.PathListSeparator)+os.Getenv("PATH"))
	payload := cmd["payload"].(M)
	project := payload["project"].(M)
	project["repos"] = []any{M{"id": "fixture", "remote": "https://git.example.invalid/example/fixture"}}
	return path, entered, release, cmd
}

func TestReadinessHungGitKeepsOwnerLoopResponsive(t *testing.T) {
	path, entered, release, cmd := readinessHungGitFixture(t)
	host, _ := openReadinessExecutor(t, path)
	done := make(chan error, 1)
	go func() {
		if err := host.run(cmd); err != nil {
			done <- err
			return
		}
		done <- host.tick()
	}()
	finished := false
	defer func() {
		noErr(t, os.WriteFile(release, nil, 0o600))
		if !finished {
			noErr(t, <-done)
		}
	}()
	waitReadiness(t, func() bool { _, err := os.Stat(entered); return err == nil })
	select {
	case err := <-done:
		finished = true
		noErr(t, err)
	case <-time.After(300 * time.Millisecond):
		t.Fatal("hung git ls-remote blocked the readiness owner loop")
	}
}
