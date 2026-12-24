package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"fleet/contract"
)

// codingTool checks the same clean HOME and PATH used by a managed native command.
func codingTool(tool, home string) error {
	return codingToolContext(context.Background(), tool, home)
}

func codingToolContext(ctx context.Context, tool, home string) error {
	var c *exec.Cmd
	switch tool {
	case "node", "pnpm":
		c = exec.Command(tool, "--version")
	case "podman": // rootless storage is the executor user's own, never the harness HOME
		c = exec.Command("podman", "info", "--format", "{{.Host.Security.Rootless}}")
		c.Env = podmanEnv(os.Getenv("HOME"), os.Getenv("XDG_RUNTIME_DIR"), os.Getenv("PATH"))
		c.Dir = os.Getenv("HOME")
		return toolProbe(ctx, c)
	default:
		return os.ErrInvalid
	}
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + os.TempDir()}
	c.Dir = filepath.Dir(home)
	return toolProbe(ctx, c)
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
