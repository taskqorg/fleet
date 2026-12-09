package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/errtrack"
)

const (
	antigravityWriteRecheck = 10 * time.Minute
	antigravityProbeSandbox = true
	gitfileFailure          = "fatal: gitfile does not point to a valid repository"
)

type antigravityProbeKey struct {
	executable, version, account string
	sandbox                      bool
}

type antigravityWriteCache struct {
	mu      sync.Mutex
	key     antigravityProbeKey
	epoch   uint64
	busy    bool
	checked time.Time
	proof   *contract.AntigravitySandboxProbe
}

func (c *antigravityWriteCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
	c.proof = nil
}

func (c *antigravityWriteCache) observe(key antigravityProbeKey, now time.Time, probe func() error) *contract.AntigravitySandboxProbe {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.key != key {
		c.key = key
		c.epoch++
		c.proof = nil
	}
	if key.version != "" && !c.busy && (c.proof == nil || now.Sub(c.checked) >= antigravityWriteRecheck) {
		c.busy = true
		epoch := c.epoch
		errtrack.Go("antigravity.sandbox-write", func() {
			err := probe()
			c.mu.Lock()
			defer c.mu.Unlock()
			c.busy = false
			if c.epoch != epoch {
				return
			}
			c.checked = time.Now()
			c.proof = &contract.AntigravitySandboxProbe{CheckedAt: c.checked.UnixMilli(), Ok: err == nil}
			if err != nil {
				c.proof.Detail = new(err.Error())
			}
		})
	}
	return c.proof
}

func (e *executor) antigravitySandboxProbe(versions []contract.HarnessVersion) *contract.AntigravitySandboxProbe {
	var key antigravityProbeKey
	if e.root != "" && e.sessions != "" {
		key = localAntigravityProbeKey(versions)
	}
	return e.antigravityWrite.observe(key, time.Now(), func() error {
		return runAntigravitySandboxProbe(e.baseCtx(), e.root, e.sessions, key)
	})
}

func localAntigravityProbeKey(versions []contract.HarnessVersion) antigravityProbeKey {
	registry, _ := readRegistry()
	accounts := make([]string, 0, len(registry))
	for account, binding := range registry {
		if binding.Harness == "antigravity" && binding.Readiness == "ready" {
			accounts = append(accounts, account)
		}
	}
	slices.Sort(accounts)
	for _, account := range accounts {
		binding := registry[account]
		executable, managed, err := managedExecutable(binding.Harness, binding.Executable, "")
		if err != nil || !filepath.IsAbs(executable) {
			continue
		}
		var observed *string
		if managed {
			for _, v := range versions {
				if v.Harness == binding.Harness {
					observed = v.Observed
					break
				}
			}
		} else {
			cliObservationsMu.Lock()
			observed = observeCLIVersion(executable)
			cliObservationsMu.Unlock()
		}
		if observed != nil {
			return antigravityProbeKey{executable: executable, version: *observed, sandbox: antigravityProbeSandbox, account: account}
		}
	}
	return antigravityProbeKey{}
}

const antigravityProbeCommand = "printf 'fleet-probe\\n' > fleet-probe.txt && " +
	"git status --short --untracked-files=all > output/status && " +
	"git add -- fleet-probe.txt output/status && " +
	"git -c user.name=Fleet -c user.email=fleet@localhost -c commit.gpgSign=false -c core.hooksPath=/dev/null commit -m fleet-sandbox-probe"

func runAntigravitySandboxProbe(ctx context.Context, root, sessions string, key antigravityProbeKey) error {
	repo, err := os.MkdirTemp(root, ".antigravity-probe-repo-")
	if err != nil {
		return errors.New("could not create the probe repository")
	}
	defer os.RemoveAll(repo)
	if err := os.MkdirAll(sessions, 0700); err != nil {
		return errors.New("could not prepare the session root for the probe")
	}
	session, err := os.MkdirTemp(sessions, ".antigravity-probe-session-")
	if err != nil {
		return errors.New("could not create the probe session")
	}
	defer os.RemoveAll(session)
	work := filepath.Join(session, "worktree")
	for _, args := range [][]string{
		{"init", "--template=", "-q"},
		{"-c", "user.name=Fleet", "-c", "user.email=fleet@localhost", "-c", "commit.gpgSign=false", "commit", "-q", "--allow-empty", "-m", "base"},
		{"worktree", "add", "-q", "-b", "fleet/antigravity-probe", work},
	} {
		if _, err := antigravityProbeGit(repo, args...); err != nil {
			return err
		}
	}
	base, err := antigravityProbeGit(repo, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(work, "output"), 0755); err != nil {
		return errors.New("could not provision the probe output directory")
	}
	profile := M{
		"harness": "antigravity", "account": key.account,
		"settings": M{"mode": "accept-edits", "sandbox": key.sandbox},
		"text":     "This is a disposable Fleet capability probe. Run exactly this command once in the current working directory using run_command. If it fails, stop. Do not retry or change any other files.\n" + antigravityProbeCommand,
	}
	cmd, _, err := commandRegistry(work, "", profile, os.Getenv("FLEET_NATIVE_ACCOUNTS"), true)
	if err != nil {
		return errors.New("could not launch Antigravity with the ready local binding")
	}
	if cmd.Path != key.executable {
		return errors.New("Antigravity executable changed before the probe")
	}
	setEnv(cmd, "FLEET_OUTPUT_DIR", filepath.Join(work, "output"))
	protocol := newACPSession(work, "", profile, nil)
	protocol.useDefaultModel = true
	if err := antigravityProbeTurn(ctx, cmd, protocol); err != nil {
		return err
	}
	parent, err := antigravityProbeGit(work, "rev-parse", "HEAD^")
	if err != nil || parent != base {
		return errors.New("the probe turn did not create one commit on the scratch branch")
	}
	written, err := antigravityProbeGit(work, "show", "HEAD:fleet-probe.txt")
	if err != nil || written != "fleet-probe\n" {
		return errors.New("the probe commit did not contain the expected file")
	}
	status, err := antigravityProbeGit(work, "show", "HEAD:output/status")
	if err != nil || !slices.Contains(strings.Split(status, "\n"), "?? fleet-probe.txt") {
		return errors.New("the probe commit did not contain Git status evidence")
	}
	return nil
}

func antigravityProbeGit(dir string, args ...string) (string, error) {
	out, err := boundedOutput(hardenedGit(append([]string{"-C", dir}, args...)...), probeWait)
	if err != nil {
		return "", fmt.Errorf("probe Git check failed (%s): %w", args[0], err)
	}
	return string(out), nil
}

func antigravityProbeTurn(ctx context.Context, cmd *exec.Cmd, session *acpSession) error {
	_, err := rpcConversation(ctx, cmd, []M{session.Initialize()}, func(frame M) ([]M, bool, error) {
		next, event, done, err := session.Receive(frame)
		if err != nil {
			response := typed[rpcFrame](frame)
			if response.Error.Set {
				if code, parseErr := strconv.Atoi(response.errorCode()); parseErr == nil {
					return nil, false, fmt.Errorf("ACP sandbox probe request failed (code %d)", code)
				}
				return nil, false, errors.New("ACP sandbox probe request failed")
			}
			return nil, false, err
		}
		if status, detail := antigravityToolResult(event); status == "failed" || (status == "completed" && antigravityProvisionedFailure(detail, session.root)) {
			return nil, false, errors.New(antigravityFailureLine(detail))
		}
		if done && event["type"] != "turn.completed" {
			return nil, false, errors.New("Antigravity did not complete the sandbox probe turn")
		}
		return next, done, nil
	})
	return err
}

// Failed tool output may contain arbitrary text. Retain only the known diagnostic
// or a fixed failure reason in the host Problem, never raw account or model data.
func antigravityFailureLine(detail string) string {
	for _, line := range []string{gitfileFailure, "Read-only file system", "Permission denied", "Operation not permitted"} {
		if strings.Contains(strings.ToLower(detail), strings.ToLower(line)) {
			return line
		}
	}
	return "Antigravity reported a failed tool during the sandbox probe"
}

func antigravityToolResult(event M) (status, detail string) {
	ev := typed[harnessEvent](event)
	if kind, _ := valStr(ev.Type); kind != "acp.update" {
		return "", ""
	}
	u := typed[acpUpdate](ev.Update)
	if u.SessionUpdate != "tool_call" && u.SessionUpdate != "tool_call_update" {
		return "", ""
	}
	status, _ = u.Status.(string)
	return status, enc([]any{u.Title.V, u.RawOutput, u.Content.V})
}

func antigravityProvisionedFailure(detail, work string) bool {
	if strings.Contains(detail, gitfileFailure) {
		return true // Git resolves the linked worktree's provisioned .git file.
	}
	detail = strings.ToLower(detail)
	if antigravityFailureLine(detail) == "Antigravity reported a failed tool during the sandbox probe" {
		return false
	}
	for _, path := range []string{filepath.Join(work, ".git"), filepath.Join(work, "output"), "output/", ".git/"} {
		if strings.Contains(detail, strings.ToLower(path)) {
			return true
		}
	}
	return false
}

func (e *executor) observeAntigravityOpeningTool(command contract.Command, event M) bool {
	status, detail := antigravityToolResult(event)
	if status != "completed" && status != "failed" {
		return false
	}
	session, err := workOf(command)
	if err != nil {
		return false
	}
	work := filepath.Join(e.commandDir(session, workspaceKey(command)), "worktree")
	if !isFile(filepath.Join(work, ".git")) || !antigravityProvisionedFailure(detail, work) {
		return false
	}
	// A shell command can fail even when ACP marks the tool call completed.
	files, err := os.ReadDir(filepath.Join(work, "output"))
	if err != nil || len(files) != 0 {
		return false
	}
	e.antigravityWrite.invalidate()
	return true
}
