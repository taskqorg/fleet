package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"fleet/contract"
	"fleet/executor/supervise"
	"golang.org/x/sys/unix"
)

// Query the volume containing the distribution's virtual disk. Reading the
// guest's Statfs on WSL reports virtual capacity, even if its host volume is full.
const wslVolumeScript = `
$ErrorActionPreference = 'Stop'
$name = $env:FLEET_WSL_VOLUME_DISTRO
if (-not $name) {
    $running = @(& wsl.exe --list --running --quiet | ForEach-Object { ($_ -replace [string][char]0, '').Trim() } | Where-Object { $_ })
    if ($LASTEXITCODE -ne 0 -or $running.Length -ne 1) { exit 1 }
    $name = $running[0]
}
$distro = @(Get-ChildItem 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Lxss' |
    Where-Object { $_.GetValue('DistributionName') -eq $name })
if ($distro.Length -ne 1) { exit 1 }
$name = $distro[0].GetValue('VhdFileName', 'ext4.vhdx')
$base = $distro[0].GetValue('BasePath')
if ($base.Length -gt 5 -and $base.StartsWith('\\?\') -and $base[5] -eq ':') { $base = $base.Substring(4) }
$file = [IO.Path]::Combine($base, $name)
$volume = @(Get-Volume -FilePath $file)
if ($volume.Length -ne 1 -or $null -eq $volume[0].SizeRemaining) { exit 1 }
[Console]::WriteLine(([string]$volume[0].SizeRemaining) + ' ' + ([string]$volume[0].Size))
[Console]::WriteLine([string]$volume[0].UniqueId)
`

func readHostVolume(root string) (free, total *float64) {
	free, total, _ = readHostDisk(root)
	return free, total
}

var (
	wslInit       = "/init"
	hostDiskErrMu sync.Mutex
	hostDiskErr   string
)

// spawnWindowsExe starts a Windows .exe on WSL. When binfmt_misc has lost its WSLInterop
// registration (ENOEXEC), it retries once through /init with the kernel's P-flag argv
// layout: [/init, <full-path>, <original argv[0]>, <original argv[1:]...>].
func spawnWindowsExe(spec supervise.Spec) (*supervise.Proc, error) {
	proc, err := supervise.Spawn(spec)
	if !errors.Is(err, syscall.ENOEXEC) {
		return proc, err
	}
	orig := spec.Cmd
	exe, absErr := filepath.Abs(orig.Path)
	if absErr != nil {
		exe = orig.Path
	}
	args := orig.Args
	if len(args) == 0 {
		args = []string{exe}
	}
	fallback := newCmd(wslInit, orig.Dir)
	fallback.Args = append([]string{wslInit, exe}, args...)
	fallback.Env = orig.Env
	fallback.Stdout, fallback.Stderr, fallback.Stdin = orig.Stdout, orig.Stderr, orig.Stdin
	spec.Cmd = fallback
	proc, err2 := supervise.Spawn(spec)
	if err2 != nil {
		return nil, fmt.Errorf("%w; %s fallback: %w", err, wslInit, err2)
	}
	return proc, nil
}

func noteHostDiskState(err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	hostDiskErrMu.Lock()
	changed := msg != hostDiskErr
	hostDiskErr = msg
	hostDiskErrMu.Unlock()
	if changed && msg != "" {
		log.Printf("host volume: %s", msg)
	}
}

func readHostDisk(root string) (free, total *float64, source string) {
	if platform() == string(contract.PlatformWin32) {
		distro := envOr("FLEET_WSL_DISTRO_NAME", os.Getenv("WSL_DISTRO_NAME"))
		powershell, err := exec.LookPath("powershell.exe")
		if err != nil {
			powershell = "/mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe"
		}
		cmd := newCmd(powershell, "")
		cmd.Args = append(cmd.Args, "-NoProfile", "-NonInteractive", "-Command", wslVolumeScript)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "WSLENV=FLEET_WSL_VOLUME_DISTRO", "FLEET_WSL_VOLUME_DISTRO=" + distro}
		var out bytes.Buffer
		cmd.Stdout = &out
		proc, err := spawnWindowsExe(supervise.Spec{Cmd: cmd, Deadline: 4 * time.Second, KillLeftovers: true})
		if err != nil {
			noteHostDiskState(err)
			return nil, nil, ""
		}
		if err := proc.Wait(); err != nil {
			noteHostDiskState(err)
			return nil, nil, ""
		}
		sizes, id, _ := strings.Cut(out.String(), "\n")
		free, total = parseWindowsVolume(sizes)
		if free == nil {
			noteHostDiskState(errors.New("unparseable volume output"))
			return nil, nil, ""
		}
		noteHostDiskState(nil)
		if id := strings.ToLower(strings.TrimSpace(id)); id != "" {
			source = fmt.Sprintf("wsl-volume:%x", sha256.Sum256([]byte(id)))
		}
		return free, total, source
	}
	return statHostDisk(root)
}

// Work volume free space is measured at the workspace path, including a mounted WSL volume.
func hostWorkDisk(path string) *float64 {
	free, _, _ := statHostDisk(path)
	return free
}

func statHostDisk(root string) (free, total *float64, source string) {
	var fs unix.Statfs_t
	if unix.Statfs(root, &fs) != nil || fs.Blocks == 0 {
		return nil, nil, ""
	}
	if fs.Fsid != (unix.Fsid{}) {
		source = fmt.Sprintf("statfs:%x", sha256.Sum256([]byte(fmt.Sprint(fs.Fsid))))
	}
	return new(float64(fs.Bavail) * float64(fs.Bsize)), new(float64(fs.Blocks) * float64(fs.Bsize)), source
}

func parseWindowsVolume(output string) (*float64, *float64) {
	fields := strings.Fields(output)
	if len(fields) != 2 {
		return nil, nil
	}
	free, ferr := strconv.ParseUint(fields[0], 10, 64)
	total, terr := strconv.ParseUint(fields[1], 10, 64)
	if ferr != nil || terr != nil || total == 0 || free > total {
		return nil, nil
	}
	return new(float64(free)), new(float64(total))
}

// The urgent sweep's evidence for the heartbeat. urgentGen names the low-space episode: a sweep records its completion
// only if the episode it started in is still current, under urgentMu with the clear. urgentSweepAt is the completion
// time (Unix ms), 0 outside an episode or while the sweep runs; the heartbeat loads it before it reads the volume, so a
// marked reading was taken after the sweep.
var (
	urgentMu      sync.Mutex
	urgentGen     int64
	urgentSweepAt atomic.Int64
)

// startUrgentEpisode opens a new episode and returns its generation.
func startUrgentEpisode() int64 {
	urgentMu.Lock()
	defer urgentMu.Unlock()
	urgentGen++
	urgentSweepAt.Store(0)
	return urgentGen
}

func endUrgentEpisode() {
	urgentMu.Lock()
	defer urgentMu.Unlock()
	urgentGen++
	urgentSweepAt.Store(0)
}

func finishUrgentSweep(gen int64) {
	urgentMu.Lock()
	defer urgentMu.Unlock()
	if gen == urgentGen {
		urgentSweepAt.Store(time.Now().UnixMilli())
	}
}

// urgentTier: the last urgent sweep of the episode. The next one goes one tier deeper (build, then path, then modules).
// Reset when pressure ends.
type urgentTier struct {
	tier int
	at   time.Time
	free float64 // free bytes when that sweep started
}

const urgentEscalationEvery = time.Hour

// next: the tier of the sweep that is due now. A sweep removes all that may go at its tier, so a repeat finds nothing
// new until units have aged or more space is gone: it waits an hour, or until free space fell by HostDiskFloorBytes.
func (u *urgentTier) next(now time.Time, free float64) (tier int, due bool) {
	switch {
	case u.at.IsZero():
	case now.Sub(u.at) >= urgentEscalationEvery || u.free-free >= contract.HostDiskFloorBytes:
		u.tier = min(u.tier+1, maxEvictionTier)
	default:
		return u.tier, false
	}
	u.at, u.free = now, free
	return u.tier, true
}

// Perform one urgent pass when free space falls below the reserve (twice the refusal floor, before placement refuses).
// While pressure lasts the sweep repeats when urgentTier.next says so, unless a sweep still runs; the hourly pass
// continues as usual. A failed read leaves pressure unknown.
func (e *executor) placementDisk(read func() (*float64, *float64), sweep func(gen int64, tier int)) (*float64, *float64) {
	free, total := read()
	if contract.HostDiskReclaim(free, total) && (!e.diskPressured || !e.sweeping.Load()) {
		if tier, due := e.urgent.next(time.Now(), *free); due {
			gen := currentUrgentGen()
			if !e.diskPressured {
				gen = startUrgentEpisode()
			}
			sweep(gen, tier)
			free, total = read()
		}
	}
	e.diskPressured = contract.HostDiskReclaim(free, total)
	if !e.diskPressured {
		endUrgentEpisode()
		e.urgent = urgentTier{}
	}
	return free, total
}

func currentUrgentGen() int64 {
	urgentMu.Lock()
	defer urgentMu.Unlock()
	return urgentGen
}
