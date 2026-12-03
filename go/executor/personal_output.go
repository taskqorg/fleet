package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"fleet/contract"
	"fleet/obs"
)

// The trace ID is the workspace pseudonym. Keep the Windows directory
// pseudonyms and personal output workspace pseudonyms in separate namespaces.
func personalOutputKey(secret []byte, host, worktree string) string {
	return inventoryPathKey(secret, host+"\x00personal-output", worktree)[:32]
}

func (e *executor) recordPersonalOutput(c contract.Command, dir, trigger, outcome string) {
	if e.url == "" || c.ExecutionId() == "" {
		return
	}
	secret, err := inventorySecret(e.root)
	if err != nil {
		return
	}
	ctx := obs.WithRun(context.Background(), obs.Run{ExecutionID: c.ExecutionId()})
	_, span := obs.Start(ctx, "personal-output.cleanup", obs.KindCheck)
	span.TraceID = personalOutputKey(secret, e.host, filepath.Join(dir, "worktree"))
	span.HostID = e.host
	span.Set("fleet.cleanup.trigger", trigger)
	span.Set("fleet.cleanup.outcome", outcome)
	span.End(nil)
}

func personalAgentRun(c contract.Command) bool {
	return c.Start != nil && c.Start.Payload != nil && projectPersonal(c.Start.Payload.Project)
}

func (e *executor) cleanPreparationOutput(c contract.Command, dir, output string, created os.FileInfo) {
	outcome := "unknown"
	if e.insideDirs(filepath.Dir(output)) {
		current, err := os.Lstat(output)
		switch {
		case os.IsNotExist(err):
			outcome = "absent"
		case err != nil:
		case created == nil || !current.IsDir() || !os.SameFile(created, current):
			outcome = "skipped"
		default:
			// rmdir preserves populated staging and refuses a replacement file or symlink.
			err := syscall.Rmdir(output)
			switch {
			case err == nil || os.IsNotExist(err):
				outcome = "absent"
			case errors.Is(err, syscall.ENOTEMPTY), errors.Is(err, syscall.EEXIST):
				outcome = "skipped"
			default:
				outcome = "failed"
			}
		}
	}
	e.recordPersonalOutput(c, dir, "preparation", outcome)
}

func (e *executor) personalOutputCollectionSkipped(c contract.Command, dir string) {
	if personalAgentRun(c) {
		e.recordPersonalOutput(c, dir, "run-end", "skipped")
	}
}

// Keep the existing run-end deletion and staging selection. The diagnostic
// checks the worktree output that inventory measures, even when the selected
// staging directory was outside the worktree.
func (e *executor) dropPersonalOutput(c contract.Command, dir string, output []string) {
	err := removeTree(filepath.Join(append([]string{dir}, output...)...))
	_ = removeTree(filepath.Join(dir, "input"))
	if e.url == "" {
		return
	}
	present := "skipped"
	if len(output) == 2 {
		present = "failed"
		if err == nil {
			// The path can be recreated after a successful removal.
			present = "unknown"
		}
	}
	e.recordPersonalOutput(c, dir, "run-end", e.observePersonalOutput(dir, present))
}

func (e *executor) observePersonalOutput(dir, present string) string {
	if !e.insideDirs(dir) {
		return "unknown"
	}
	worktree := filepath.Join(dir, "worktree")
	info, err := os.Lstat(worktree)
	switch {
	case os.IsNotExist(err):
		return "absent"
	case err != nil || !info.IsDir():
		return "unknown"
	}
	_, err = os.Lstat(filepath.Join(worktree, "output"))
	switch {
	case os.IsNotExist(err):
		return "absent"
	case err != nil:
		return "unknown"
	default:
		return present
	}
}

func (e *executor) recordPersonalTeardown(c contract.Command, dir string, result contract.Teardown, probe bool) {
	outcome := "skipped"
	if probe {
		switch str0(result.Reason) {
		case "worktree-remove-failed", "teardown-failed":
			outcome = "failed"
		case "output-unverified":
			// The legacy result combines failed proof and removal errors.
			outcome = "unknown"
		default:
			if result.Removed {
				outcome = "unknown"
			}
		}
		outcome = e.observePersonalOutput(dir, outcome)
	}
	e.recordPersonalOutput(c, dir, "teardown", outcome)
}
