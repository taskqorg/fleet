package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/obs"
)

const replayMemoryMax = "67108864"

type replayRecord struct {
	Release, Commit, ArchiveTarget, ArchiveSHA256, Platform, Kernel, Host, BootID, WSLDistro string
	VerifierVersion, Mode, Outcome, Reason                                                   string
	StartedAt, FinishedAt                                                                    time.Time
	Startup                                                                                  *contract.UpdateSignal `json:",omitempty"`
	Poll                                                                                     *replayPoll            `json:",omitempty"`
	Receipt                                                                                  *contract.Receipt      `json:",omitempty"`
	Scope                                                                                    json.RawMessage        `json:",omitempty"`
	SwapBefore, SwapAfter                                                                    []string               `json:",omitempty"`
	SwapUsedBeforeKiB, SwapUsedAfterKiB                                                      *map[string]uint64     `json:",omitempty"`
	StartupAt                                                                                *time.Time             `json:",omitempty"`
}

type replayPoll struct {
	HostID, Version string
	Platform        contract.Platform
	At              time.Time
}

func replayExecutor(args []string) (err error) {
	if len(args) != 4 || !slices.Contains([]string{"verify-artifact", "startup", "disposable"}, args[0]) ||
		!slices.Contains([]string{"linux", "win32"}, args[3]) {
		return errors.New("usage: fleet-update replay-executor <verify-artifact|startup|disposable> <vTAG> <commit> <linux|win32>")
	}
	mode, tag, commit, platform := args[0], args[1], args[2], args[3]
	record := replayRecord{Release: tag, Commit: commit, Platform: platform, Mode: mode,
		VerifierVersion: version, StartedAt: time.Now().UTC()}
	defer func() {
		record.FinishedAt = time.Now().UTC()
		if err != nil {
			if record.Outcome != "failed" {
				record.Outcome = "unavailable_evidence"
			}
			record.Reason = err.Error()
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		err = errors.Join(err, enc.Encode(record))
	}()
	ver, tagged := strings.CutPrefix(tag, "v")
	if !tagged || !verRe.MatchString(ver) || len(commit) != 40 || strings.Trim(commit, "0123456789abcdef") != "" {
		return errors.New("release requires a vTAG and full lowercase Git commit")
	}
	if runtime.GOOS != "linux" {
		return errors.New("platform unavailable: replay requires Linux or Windows WSL2")
	}
	kernel, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return fmt.Errorf("platform unavailable: %w", err)
	}
	record.Kernel = strings.TrimSpace(string(kernel))
	wsl := strings.Contains(strings.ToLower(record.Kernel), "microsoft")
	if (platform == "win32") != wsl || wsl && !strings.Contains(strings.ToLower(record.Kernel), "wsl2") {
		return fmt.Errorf("platform unavailable: requested %s, observed kernel %s", platform, record.Kernel)
	}
	record.Host, err = os.Hostname()
	if err != nil {
		return err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return fmt.Errorf("environment identity unavailable: %w", err)
	}
	record.BootID, record.WSLDistro = strings.TrimSpace(string(boot)), os.Getenv("WSL_DISTRO_NAME")
	key, err := publicKey()
	if err != nil {
		return err
	}
	u := newUpdater(key)
	record.ArchiveTarget = u.target
	root, err := os.MkdirTemp("", "fleet-executor-replay-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(root)) }()
	release := filepath.Join(root, "release")
	_, record.ArchiveSHA256, err = u.fetchUncached(&part{}, ver, release)
	if err != nil {
		return fmt.Errorf("release artifact unavailable for %s/%s: %w", tag, u.target, err)
	}
	var manifest struct{ Commit, Target string }
	if !readJSON(filepath.Join(release, "release.json"), &manifest) {
		return errors.New("signed release provenance unavailable: unreadable release.json")
	}
	if manifest.Commit != commit || manifest.Target != u.target {
		return fmt.Errorf("signed release provenance mismatch: observed commit %q and target %q", manifest.Commit, manifest.Target)
	}
	if mode == "verify-artifact" {
		record.Outcome = "artifact_verified"
		return nil
	}
	return record.runReplay(root, release, ver)
}

func (r *replayRecord) runReplay(root, release, ver string) error {
	pressure := r.Mode == "disposable"
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// Startup-only replay supplies no commands and cannot contact the real user manager.
	runtimeDir := root
	if pressure {
		if os.Getuid() == 0 || os.Getenv("FLEET_INPUT_DIR") != "" || os.Getenv("FLEET_EXECUTION_ID") != "" {
			return errors.New("runtime authorization unavailable: use an authorized disposable VM outside an active Fleet run as a non-root user")
		}
		if err := authorizeReplayPressure(r.BootID); err != nil {
			return fmt.Errorf("runtime authorization unavailable: %w", err)
		}
		runtimeDir = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	bus := "DBUS_SESSION_BUS_ADDRESS=unix:path=" + runtimeDir + "/bus"
	if pressure {
		systemd := obs.CommandContext(ctx, "/usr/bin/systemctl", "--user", "show", "--property=Version", "--value")
		systemd.Env = []string{"XDG_RUNTIME_DIR=" + runtimeDir, bus}
		if out, err := systemd.CombinedOutput(); err != nil {
			return fmt.Errorf("runtime unavailable: systemd user manager: %v: %s", err, strings.TrimSpace(string(out)))
		}
		if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
			return fmt.Errorf("runtime unavailable: cgroup v2: %w", err)
		}
		if _, err := os.Stat("/usr/bin/python3"); err != nil {
			return fmt.Errorf("runtime unavailable: fixture interpreter: %w", err)
		}
		var err error
		r.SwapBefore, r.SwapUsedBeforeKiB, err = replaySwap()
		if err != nil {
			return fmt.Errorf("host swap before unavailable: %w", err)
		}
	}

	token := rand.Text() + rand.Text()
	secret := filepath.Join(root, "secret")
	if err := os.WriteFile(secret, []byte(token), 0o600); err != nil {
		return err
	}
	command := contract.Command{Script: &contract.ScriptCommand{
		Id: "scope-check", ExecutionId: "scope-check", Kind: "script",
		Payload: &contract.ScriptPayload{Command: replayPressure, TimeoutMs: new(int64(15000))},
	}}
	receipts := make(chan contract.Receipt, 1)
	var startupOnly chan struct{}
	if !pressure {
		startupOnly = make(chan struct{})
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	var mu sync.Mutex
	closed := false
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != "POST" || req.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		if closed {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 8<<20))
		switch req.URL.Path {
		case contract.RoutePollStartup.Path:
			var p contract.StartupPollRequest
			if dec.Decode(&p) != nil || p.HostId != "executor-replay" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if r.StartupAt == nil {
				r.StartupAt = new(time.Now().UTC())
			}
			_ = json.NewEncoder(w).Encode(contract.PollReply{Commands: []contract.Command{}})
		case contract.RoutePoll.Path:
			var p contract.PollRequest
			if dec.Decode(&p) != nil || p.HostId != "executor-replay" || p.Version == nil ||
				*p.Version != ver || string(p.Platform) != r.Platform || r.StartupAt == nil {
				w.WriteHeader(http.StatusConflict)
				return
			}
			if r.Poll == nil {
				data := filepath.Join(root, "state", "update", "update.json")
				var signal contract.UpdateSignal
				readJSON(data, &signal)
				if !signal.PollOk || signal.Running != ver || signal.HostId != p.HostId || signal.ExecutorStartedAt == nil {
					w.WriteHeader(http.StatusConflict)
					return
				}
				r.Poll, r.Startup = &replayPoll{p.HostId, *p.Version, p.Platform, time.Now().UTC()}, &signal
				if startupOnly != nil {
					close(startupOnly)
				}
			}
			commands := []contract.Command{}
			if pressure && req.URL.Query().Get("report") == "" {
				commands = append(commands, command)
			}
			_ = json.NewEncoder(w).Encode(contract.PollReply{Commands: commands})
		case contract.RouteReceipts.Path:
			var receipt contract.Receipt
			if dec.Decode(&receipt) != nil || receipt.HostId != "executor-replay" ||
				receipt.CommandId != "scope-check" || receipt.ExecutionId != "scope-check" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch receipt.Status {
			case contract.ReceiptStatusCompleted, contract.ReceiptStatusFailed, contract.ReceiptStatusStopped,
				contract.ReceiptStatusUnknown:
				select {
				case receipts <- receipt:
				default:
				}
			}
			_ = json.NewEncoder(w).Encode(contract.ReceiptReply{Ok: true})
		case contract.RouteEvents.Path, contract.RouteArtifactsDeclare.Path, contract.RouteSpans.Path:
			_ = json.NewEncoder(w).Encode(contract.OkReply{Ok: true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	err = r.driveReplay(ctx, root, release, runtimeDir, bus, server, listener, receipts, startupOnly)
	mu.Lock()
	closed = true
	mu.Unlock()
	shutdown, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	err = errors.Join(err, server.Shutdown(shutdown))
	if err != nil && r.Startup == nil {
		return fmt.Errorf("exact-release startup unavailable: %w", err)
	}
	return err
}

// The VM provisioner authorizes this boot. A replay caller cannot opt a host in.
func authorizeReplayPressure(bootID string) error {
	const permit = "/run/fleet-executor-replay"
	info, err := os.Lstat(permit)
	if err != nil {
		return fmt.Errorf("disposable VM permit: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		return errors.New("disposable VM permit must be a root-owned regular file with no group or other write access")
	}
	data, err := os.ReadFile(permit)
	if err != nil {
		return fmt.Errorf("read disposable VM permit: %w", err)
	}
	if bootID == "" || strings.TrimSpace(string(data)) != bootID {
		return errors.New("disposable VM permit does not authorize the current boot")
	}
	return nil
}

func replaySwap() ([]string, *map[string]uint64, error) {
	swaps, err := os.ReadFile("/proc/swaps")
	if err != nil {
		return nil, nil, err
	}
	swappiness, err := os.ReadFile("/proc/sys/vm/swappiness")
	if err != nil {
		return nil, nil, err
	}
	config := []string{"vm.swappiness=" + strings.TrimSpace(string(swappiness))}
	usedKiB := map[string]uint64{}
	lines := strings.Split(strings.TrimSpace(string(swaps)), "\n")
	if !slices.Equal(strings.Fields(lines[0]), []string{"Filename", "Type", "Size", "Used", "Priority"}) {
		return nil, nil, errors.New("malformed /proc/swaps header")
	}
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) != 5 {
			return nil, nil, errors.New("malformed /proc/swaps row")
		}
		used, err := strconv.ParseUint(fields[3], 10, 64)
		if err != nil {
			return nil, nil, fmt.Errorf("malformed /proc/swaps Used value: %w", err)
		}
		usedKiB[fields[0]] = used
		config = append(config, strings.Join([]string{fields[0], fields[1], fields[2], fields[4]}, "\t"))
	}
	slices.Sort(config)
	return config, &usedKiB, nil
}

// The fixed command checks the actual child cgroup before touching any memory.
// Six 16 MiB blocks are sufficient to cross the 64 MiB scope cap.
const replayPressure = `exec /usr/bin/python3 -I - <<'PY'
import json
import os
from pathlib import Path

line = next(line for line in Path("/proc/self/cgroup").read_text().splitlines() if line.startswith("0::"))
group = Path("/sys/fs/cgroup") / line[3:].lstrip("/")
if group.parent.name != "fleetwork.slice" or not group.name.startswith("fleet-run-"):
    raise SystemExit("missing replay worker scope")
controls = {name: (group / name).read_text().strip() for name in
            ("memory.max", "memory.swap.max", "memory.oom.group")}
if controls != {"memory.max": "67108864", "memory.swap.max": "0", "memory.oom.group": "1"}:
    raise SystemExit("missing replay worker memory controls")
blocks = []
for index in range(6):
    block = bytearray(16 * 1024 * 1024)
    for offset in range(0, len(block), 4096):
        block[offset] = 1
    blocks.append(block)
    if index == 0:
        used = int((group / "memory.swap.current").read_text())
        (Path(os.environ["FLEET_OUTPUT_DIR"]) / "scope.json").write_text(json.dumps({
            "cgroup": str(group), **controls, "memory.swap.current": used,
        }))
raise SystemExit("pressure finished without a scope OOM")
PY
`

func (r *replayRecord) driveReplay(ctx context.Context, root, release, runtimeDir, bus string, server *http.Server,
	listener net.Listener, receipts <-chan contract.Receipt, startupOnly <-chan struct{}) (err error) {
	errtrack.Go("replay.loopback", func() { _ = server.Serve(listener) })

	placement := "linux-server"
	if r.Platform == "win32" {
		placement = "windows-wsl"
	}
	state := filepath.Join(root, "state")
	cmd := obs.CommandContext(ctx, filepath.Join(release, "fleet-executor"))
	cmd.Dir = root
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + root, "XDG_RUNTIME_DIR=" + runtimeDir, bus,
		"FLEET_DATA_DIR=" + state, "FLEET_HOST_SECRET_FILE=" + filepath.Join(root, "secret"),
		"FLEET_HOST_ID=executor-replay", "FLEET_COORDINATOR_URL=http://" + listener.Addr().String(),
		"FLEET_CLAUDE_PLACEMENT=" + placement, "FLEET_WORKER_MEMORY_MAX=" + replayMemoryMax}
	log, err := os.Create(filepath.Join(root, "executor.log"))
	if err != nil {
		return err
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start verified executor: %w", err)
	}
	exit := make(chan error, 1)
	errtrack.Go("replay.executor", func() { exit <- cmd.Wait() })
	if startupOnly != nil {
		select {
		case <-startupOnly:
			_ = cmd.Process.Kill()
			<-exit
			r.Outcome = "startup_verified"
			return nil
		case exitErr := <-exit:
			return fmt.Errorf("verified executor exited before startup evidence: %v", exitErr)
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			<-exit
			return errors.New("no matching startup signal and command poll before replay deadline")
		}
	}
	defer func() {
		// The detached worker can outlive the poller. Stop only the unit named by this private run directory.
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		unit := fmt.Sprintf("fleet-run-%x.scope", sha256.Sum256([]byte(filepath.Join(state, "workers", "scope-check"))))
		stop := obs.CommandContext(cleanup, "/usr/bin/systemctl", "--user", "stop", "--", unit)
		stop.Env = []string{"XDG_RUNTIME_DIR=" + runtimeDir, bus}
		// It normally disappeared after the terminal receipt. A timeout is separately visible.
		if out, stopErr := stop.CombinedOutput(); stopErr != nil && !strings.Contains(string(out), "not loaded") {
			err = errors.Join(err, fmt.Errorf("replay scope cleanup: %v: %s", stopErr, strings.TrimSpace(string(out))))
		}
		var stopErr error
		r.SwapAfter, r.SwapUsedAfterKiB, stopErr = replaySwap()
		if stopErr != nil {
			err = errors.Join(err, fmt.Errorf("host swap after unavailable: %w", stopErr))
		} else if !slices.Equal(r.SwapBefore, r.SwapAfter) {
			r.Outcome = "failed"
			err = errors.Join(err, errors.New("host swap configuration changed during replay"))
		}
	}()
	select {
	case receipt := <-receipts:
		r.Receipt = &receipt
	case exitErr := <-exit:
		return fmt.Errorf("verified executor exited before terminal receipt: %v", exitErr)
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		<-exit
		return errors.New("no terminal receipt from verified executor before replay deadline")
	}
	_ = cmd.Process.Kill()
	<-exit
	data, readErr := os.ReadFile(filepath.Join(state, "sessions", "scope-check", "output", "scope.json"))
	if readErr != nil || !json.Valid(data) {
		detail, _ := os.ReadFile(filepath.Join(state, "sessions", "scope-check", "output", "script.stderr"))
		if len(detail) > 2048 {
			detail = detail[:2048]
		}
		return fmt.Errorf("scope-local pressure unavailable: worker did not record its cgroup memory controls: %s", strings.TrimSpace(string(detail)))
	}
	r.Scope = data
	if r.Receipt.Status != contract.ReceiptStatusFailed || r.Receipt.Error == nil || *r.Receipt.Error != contract.RunOutOfMemory {
		r.Outcome = "failed"
		return errors.New("executor receipt did not classify the scoped run as out of memory")
	}
	r.Outcome = "passed"
	return nil
}
