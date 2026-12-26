package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/obs"
)

// codingTool checks the same clean HOME and PATH used by a managed native command.
func codingTool(tool, home string) error {
	return codingToolContext(context.Background(), tool, home)
}

func codingToolContext(ctx context.Context, tool, home string) error {
	var c *exec.Cmd
	switch tool {
	case "node", "pnpm":
		c = obs.Command(tool, "--version").Cmd
	case "podman": // rootless storage is the executor user's own, never the harness HOME
		return podmanReady(ctx, podmanEnv(os.Getenv("HOME"), os.Getenv("XDG_RUNTIME_DIR"), os.Getenv("PATH")), os.Getenv("HOME"))
	default:
		return os.ErrInvalid
	}
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + os.TempDir()}
	c.Dir = filepath.Dir(home)
	return toolProbe(ctx, c)
}

// podmanReady is `podman info` as the executor user. Under the executor's NoNewPrivileges, newuidmap cannot work, so
// rootless Podman there only joins an existing pause process. When the check fails on Linux (after a boot, or the pause
// process was lost), the user's systemd manager, which has no such limit, starts one and the check runs once more.
func podmanReady(ctx context.Context, env []string, dir string) error {
	podman := podmanPath(env)
	if !filepath.IsAbs(podman) { // no podman on this host: nothing to run, so no failed exec.podman call
		return &exec.Error{Name: podman, Err: exec.ErrNotFound}
	}
	info := func() error {
		c := obs.Command(podman, "info", "--format", "{{.Host.Security.Rootless}}").Cmd
		c.Env, c.Dir = env, dir
		return toolProbe(ctx, c)
	}
	err := info()
	if err == nil || ctx.Err() != nil || runtime.GOOS != "linux" {
		return err
	}
	// KillMode=process: the pause process outlives the transient unit that made it.
	start := obs.Command("/usr/bin/systemd-run", "--user", "--wait", "--collect", "--quiet", "--no-ask-password",
		"--property=KillMode=process", "--", podman, "unshare", "/bin/true").Cmd
	start.Env, start.Dir = slices.Clone(env), dir
	systemdUserEnv(start)
	if startErr := toolProbe(ctx, start); startErr != nil {
		return fmt.Errorf("%w; pause process not started: %v", err, startErr)
	}
	return info()
}

// podmanPath finds podman on the PATH of the command's own environment. A run worker's process has no PATH, and
// exec.Command searches the process's PATH, not the command's. The bare name is returned when podman is not there.
func podmanPath(env []string) string {
	for _, v := range env {
		path, ok := strings.CutPrefix(v, "PATH=")
		if !ok {
			continue
		}
		for _, dir := range filepath.SplitList(path) {
			if p, err := exec.LookPath(filepath.Join(dir, "podman")); err == nil && filepath.IsAbs(p) {
				return p
			}
		}
	}
	return "podman"
}

const toolErrorMax = 500

// toolProbe runs a tool check. Its failure keeps why: the exit status, timeout or start error, and the end of stderr
// on one line, with credentials redacted before the cut so that a cut never splits one.
func toolProbe(ctx context.Context, c *exec.Cmd) error {
	var stderr bytes.Buffer
	c.Stderr = &stderr
	_, err := boundedOutputContext(ctx, c, probeWait)
	if err == nil {
		return nil
	}
	detail := strings.Join(strings.Fields(contract.RedactSecrets(stderr.String())), " ")
	if len(detail) > toolErrorMax {
		detail = strings.ToValidUTF8(detail[len(detail)-toolErrorMax:], "")
	}
	if detail == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, detail)
}

func commandHome(c *exec.Cmd) string {
	for _, v := range c.Env {
		if strings.HasPrefix(v, "HOME=") {
			return strings.TrimPrefix(v, "HOME=")
		}
	}
	return ""
}
