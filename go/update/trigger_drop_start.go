package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"fleet/obs"
	"fleet/updatedrain"
)

// The updater answers the pending migration during this restart attempt only.
// The coordinator remains unprivileged and cannot read the proof, archive or
// credentials through this admission exchange.
func (u *updater) listenTriggerDropStart(p *part, guard triggerDropGuard, ver string) (func(), error) {
	account, err := user.Lookup("fleet")
	if err != nil {
		return nil, err
	}
	uid, err := strconv.Atoi(account.Uid)
	if err != nil || uid <= 0 {
		return nil, errors.New("guarded migration has no unprivileged fleet service user")
	}
	return updatedrain.ListenTriggerDropStart(func(pid, peerUID int) (bool, time.Time) {
		if peerUID != uid || !triggerDropServicePID(pid) {
			return false, time.Time{}
		}
		until, err := u.approveTriggerDropStart(p, guard, ver, pid)
		if err != nil {
			log.Printf("%s: guarded trigger migration startup: %v", ver, err)
		}
		return true, until
	})
}

func triggerDropServicePID(pid int) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := obs.CommandContext(ctx, "/usr/bin/systemctl", "--user", "-M", "fleet@", "show",
		"--property=MainPID", "--value", "fleet.service")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	out, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(out)) == strconv.Itoa(pid)
}

func (u *updater) approveTriggerDropStart(p *part, guard triggerDropGuard, ver string, pid int) (time.Time, error) {
	if current, err := p.r.Readlink("current"); err != nil || current != ver {
		return time.Time{}, errors.New("guarded coordinator is no longer current")
	}
	previous, err := p.r.Readlink("previous")
	if err != nil || !verRe.MatchString(previous) || previous == ver {
		return time.Time{}, errors.New("guarded coordinator has no verified rollback release")
	}
	proof, err := u.triggerDropProof()
	if err != nil {
		return time.Time{}, fmt.Errorf("guarded coordinator has no live proof: %w", err)
	}
	peerPath := fmt.Sprintf("/proc/%d/exe", pid)
	peer, err := os.Open(peerPath)
	if err != nil {
		return time.Time{}, err
	}
	actual, err := peer.Stat()
	if err != nil {
		peer.Close()
		return time.Time{}, err
	}
	digest, err := hashCoordinator(peer)
	if err != nil || digest != proof.Candidate.CoordinatorSHA256 {
		return time.Time{}, errors.New("guarded coordinator executable does not match the live proof")
	}
	if _, err := guard.checkPair(u, p, ver, previous, true); err != nil {
		return time.Time{}, err
	}
	installed, err := p.r.Stat(ver + "/fleet-coordinator")
	if err != nil || !os.SameFile(actual, installed) {
		return time.Time{}, errors.New("guarded coordinator is not the installed executable")
	}
	if current, err := p.r.Readlink("current"); err != nil || current != ver {
		return time.Time{}, errors.New("guarded coordinator changed during first-start verification")
	}
	if target, err := p.r.Readlink("previous"); err != nil || target != previous {
		return time.Time{}, errors.New("guarded rollback target changed during first-start verification")
	}
	restoreUntil, err := u.triggerDropRestoreExpiry(ver)
	if err != nil {
		return time.Time{}, err
	}
	if latest, err := u.triggerDropProof(); err != nil || latest != proof {
		return time.Time{}, errors.New("guarded trigger migration proof was revoked or changed")
	}
	now := u.now()
	until := now.Add(time.Second)
	if restoreUntil.Before(until) {
		until = restoreUntil
	}
	if !now.Before(until) {
		return time.Time{}, errors.New("guarded restore proof expired before first-start approval")
	}
	return until, nil
}

// triggerDropRestoreExpiry returns a deadline for the same file proved by its
// restore marker. Only metadata and the marker are read, never archive data.
func (u *updater) triggerDropRestoreExpiry(ver string) (time.Time, error) {
	archive := recentVerifiedDump(u.backupDir, ver, u.now())
	if archive == "" {
		return time.Time{}, errors.New("guarded coordinator has no recent verified restore")
	}
	root, err := openCheckedDir(filepath.Join(u.backupDir, filepath.Dir(archive)))
	if err != nil {
		return time.Time{}, err
	}
	defer root.Close()
	name := filepath.Base(archive)
	before, err := root.Lstat(name)
	if err != nil || !before.Mode().IsRegular() || before.Size() == 0 || !holdsIdentity(root, name, ".verified") {
		return time.Time{}, errors.New("guarded restore archive changed during first-start verification")
	}
	after, err := root.Lstat(name)
	if err != nil || !after.Mode().IsRegular() || archiveIdentity(before) != archiveIdentity(after) || before.ModTime().After(u.now()) {
		return time.Time{}, errors.New("guarded restore archive changed during first-start verification")
	}
	return before.ModTime().Add(24 * time.Hour), nil
}
