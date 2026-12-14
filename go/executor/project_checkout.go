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
	checkout, reason := prepareCheckout(e.baseCtx(), cmd.PrepareCheckout.Payload, e.forbidden())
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

func prepareCheckout(ctx context.Context, payload contract.PrepareCheckoutPayload, forbidden []string) (string, string) {
	if !checkoutProjectID.MatchString(payload.ProjectId) || !contract.ValidCheckoutRemote(payload.Repo) {
		return "", "checkout-invalid-project-or-remote"
	}
	if target := str0(payload.CheckoutPath); target != "" {
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			return target, existingCheckout(target, payload.Repo, forbidden)
		}
		// Existing bindings may be repaired in the standard location only.
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", "checkout-home-unavailable"
	}
	home, err = canon(home)
	if err != nil {
		return "", checkoutFileReason("checkout-home-unavailable", err)
	}
	dir := "projects"
	if runtime.GOOS == "darwin" {
		dir = "Projects"
	}
	root := filepath.Join(home, dir)
	target := filepath.Join(root, payload.ProjectId)
	if bound := str0(payload.CheckoutPath); bound != "" && target != bound {
		return "", "bound-checkout-missing"
	}
	if overlaps(root, forbidden) {
		return "", "checkout-root-forbidden"
	}
	if err := os.Mkdir(root, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return "", checkoutFileReason("checkout-root-create-failed", err)
	}
	if real, err := canon(root); err != nil || real != root {
		return "", "checkout-root-invalid"
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		return target, existingCheckout(target, payload.Repo, forbidden)
	}

	access, err := gitEnv(contract.ProjectContext{}, &payload.Repo, connectionsDir())
	if err != nil {
		return "", err.Error()
	}
	if payload.Repo.Connection == nil {
		access = append(access, "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	}
	stage, err := os.MkdirTemp(root, ".fleet-checkout-")
	if err != nil {
		return "", checkoutFileReason("checkout-stage-failed", err)
	}
	defer os.RemoveAll(stage) // only this command's private stage
	checkout := filepath.Join(stage, "checkout")
	git := cleanCmdContext(ctx, "git", "-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "protocol.ssh.allow=always",
		"clone", "--", *payload.Repo.Remote, checkout)
	git.Dir = stage
	gitApply(git, access)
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
			return "", "checkout-clone-" + strings.TrimPrefix(lsRemoteReason(exit.ExitCode(), diagnostic.String()), "ls-remote-")
		}
	}
	if err := installCheckout(checkout, target); err != nil {
		if errors.Is(err, os.ErrExist) {
			return target, existingCheckout(target, payload.Repo, forbidden)
		}
		return "", checkoutFileReason("checkout-install-failed", err)
	}
	return target, ""
}

func existingCheckout(target string, repo contract.ProjectRepo, forbidden []string) string {
	if !filepath.IsAbs(target) || filepath.Clean(target) != target {
		return "checkout-path-invalid"
	}
	info, err := os.Lstat(target)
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
