package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"

	"fleet/contract"
)

var checkoutProjectID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,79}$`)

func (e *executor) runProjectCheckout(cmd contract.Command) error {
	checkout, reason := prepareCheckout(e.baseCtx(), cmd.PrepareCheckout.Payload, cmd.Id(), cmd.ExecutionId(), e.forbidden())
	status := contract.ReceiptStatusCompleted
	receipt := contract.Receipt{HostId: e.host, CommandId: cmd.Id(), ExecutionId: cmd.ExecutionId(), Status: status}
	if reason == "" {
		receipt.PreparedCheckout = &checkout
	} else {
		receipt.Status, receipt.Error = contract.ReceiptStatusFailed, &reason
	}
	return e.inTx(func() error {
		if err := queueTo(e.ex, contract.RouteReceipts, receipt); err != nil {
			return err
		}
		_, err := e.ex.Exec("UPDATE commands SET terminal=1 WHERE id=?", cmd.Id())
		return err
	})
}

func prepareCheckout(ctx context.Context, payload contract.PrepareCheckoutPayload, commandID, execution string, forbidden []string) (string, string) {
	if !checkoutProjectID.MatchString(payload.ProjectId) || !contract.ValidCheckoutRemote(payload.Repo) {
		return "", "checkout-invalid-project-or-remote"
	}
	if _, err := checkedID(commandID); err != nil {
		return "", "checkout-invalid-command"
	}
	bound := str0(payload.CheckoutPath)

	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		if bound != "" {
			return bound, existingCheckout(bound, payload.Repo, forbidden)
		}
		return "", "checkout-home-unavailable"
	}
	home, err = canon(home)
	if err != nil {
		if bound != "" {
			return bound, existingCheckout(bound, payload.Repo, forbidden)
		}
		return "", checkoutFileReason("checkout-home-unavailable", err)
	}
	root := projectCheckoutRoot(home)
	target := filepath.Join(root, payload.ProjectId)
	if bound != "" && target != bound {
		// Existing bindings may be repaired in the standard location only.
		return bound, existingCheckout(bound, payload.Repo, forbidden)
	}
	if overlaps(root, forbidden) {
		return "", "checkout-root-forbidden"
	}
	if err := os.Mkdir(root, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return "", checkoutFileReason("checkout-root-create-failed", err)
	}
	if real, err := canon(root); err != nil || real != root {
		// A configured checkout can live on another volume. Only new
		// staging requires the unsymlinked standard root.
		if bound != "" {
			return bound, existingCheckout(bound, payload.Repo, forbidden)
		}
		return "", "checkout-root-invalid"
	}
	rootDir, err := os.OpenRoot(root)
	if err != nil {
		return "", checkoutFileReason("checkout-root-unavailable", err)
	}
	defer rootDir.Close()
	stageName := ".fleet-checkout-" + commandID
	// The durable command owns this stage name, so startup replay can remove its
	// interrupted clone before checking or creating the final checkout.
	if err := rootDir.RemoveAll(stageName); err != nil {
		return "", checkoutFileReason("checkout-stage-cleanup-failed", err)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		return target, existingCheckout(target, payload.Repo, forbidden)
	}

	access, err := gitEnv(gitReadsFor(contract.ProjectContext{}, payload.ProjectId, execution), &payload.Repo, connectionsDir())
	if err != nil {
		return "", err.Error()
	}
	if payload.Repo.Connection == nil {
		access = append(access, "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	}
	if err := rootDir.Mkdir(stageName, 0700); err != nil {
		return "", checkoutFileReason("checkout-stage-failed", err)
	}
	defer rootDir.RemoveAll(stageName)
	stage, err := os.MkdirTemp(filepath.Join(root, stageName), "attempt-")
	if err != nil {
		return "", checkoutFileReason("checkout-stage-failed", err)
	}
	checkout := filepath.Join(stage, "checkout")
	git := cleanCmdContext(ctx, "git", "-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "protocol.ssh.allow=always",
		"clone", "--", *payload.Repo.Remote, checkout)
	git.Dir = stage
	gitApply(git.Cmd, access)
	var diagnostic tailBuf
	git.Stderr = &diagnostic
	if err := git.Run(); err != nil {
		var exit *exec.ExitError
		switch {
		case ctx.Err() != nil:
			return "", "checkout-interrupted"
		case !errors.As(err, &exit):
			return "", checkoutFileReason("checkout-git-unavailable", err)
		case anyIn(strings.ToLower(diagnostic.String()), "no space left on device", "disk quota exceeded", "not enough space"):
			return "", "checkout-disk-full"
		default:
			return "", "checkout-clone-" + strings.TrimPrefix(gitReason("ls-remote", exit.ExitCode(), diagnostic.String()), "ls-remote-")
		}
	}
	if err := markFleetCheckout(checkout, payload.ProjectId, commandID); err != nil {
		return "", "checkout-ownership-marker-failed"
	}
	if err := installCheckout(checkout, target); err != nil {
		if errors.Is(err, os.ErrExist) {
			return target, existingCheckout(target, payload.Repo, forbidden)
		}
		return "", checkoutFileReason("checkout-install-failed", err)
	}
	return target, ""
}

func projectCheckoutRoot(home string) string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Projects")
	}
	return filepath.Join(home, "projects")
}

func existingCheckout(target string, repo contract.ProjectRepo, forbidden []string) string {
	if !filepath.IsAbs(target) || filepath.Clean(target) != target {
		return "checkout-path-invalid"
	}
	info, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return "checkout-missing"
	}
	if err != nil {
		return checkoutFileReason("checkout-path-unavailable", err)
	}
	real, err := canon(target)
	if err != nil || !info.IsDir() || syncAllowed(target, []string{real}, forbidden) == "" {
		return "checkout-path-occupied"
	}
	origin, err := hardenedGit("-C", real, "config", "--local", "--no-includes", "--get", "remote.origin.url").Output()
	if err != nil {
		return "checkout-origin-missing"
	}
	want, _ := contract.ParseRepoRemote(str0(repo.Remote), str0(repo.Forge), str0(repo.Host))
	got, ok := contract.ParseRepoRemote(strings.TrimSpace(string(origin)), want.Provider, want.Host)
	if !ok || got != want {
		return "checkout-origin-mismatch"
	}
	return ""
}

func checkoutFileReason(fallback string, err error) string {
	switch {
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return "checkout-disk-full"
	case errors.Is(err, os.ErrPermission):
		return "checkout-path-permission-denied"
	default:
		return fallback
	}
}
