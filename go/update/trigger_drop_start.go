package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/user"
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
	return updatedrain.ListenTriggerDropStart(func(pid, peerUID int) bool {
		return peerUID == uid && triggerDropServicePID(pid)
	}, func(pid int, backendPID uint32) time.Time {
		until, err := u.approveTriggerDropStart(p, guard, ver, pid, backendPID)
		if err != nil {
			log.Printf("%s: guarded trigger migration startup: %v", ver, err)
		}
		return until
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

func (u *updater) approveTriggerDropStart(p *part, guard triggerDropGuard, ver string, pid int, backendPID uint32) (time.Time, error) {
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
	checked, err := guard.checkPairProof(u, p, ver, previous, true, proof)
	if err != nil {
		return time.Time{}, err
	}
	if err := u.checkSwitchedTriggerDropProof(checked); err != nil {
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
	restoreUntil, err := u.triggerDropRestoreExpiry(proof.Backup, false)
	if err != nil {
		return time.Time{}, err
	}
	if latest, err := u.triggerDropProof(); err != nil || latest != proof {
		return time.Time{}, errors.New("guarded trigger migration proof was revoked or changed")
	}
	// PostgreSQL's backend owns the migration connection. Its working directory
	// pins the cluster even if the fixed listener was replaced while SQL waited.
	backendDirectory, err := triggerDropDataDirectory(fmt.Sprintf("/proc/%d/cwd", backendPID))
	if err != nil || backendDirectory != proof.Backup.Source.DataDirectory {
		return time.Time{}, errors.New("guarded trigger migration connection does not match the backup source")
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
