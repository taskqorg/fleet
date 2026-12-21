package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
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
		proc, err := supervise.Spawn(supervise.Spec{Cmd: cmd, Deadline: 4 * time.Second, KillLeftovers: true})
		if err != nil || proc.Wait() != nil {
			return nil, nil, ""
		}
		sizes, id, _ := strings.Cut(out.String(), "\n")
		free, total = parseWindowsVolume(sizes)
		if id := strings.ToLower(strings.TrimSpace(id)); id != "" && free != nil {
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

// urgentSweepAt is when the urgent sweep finished in the current low-space episode (Unix ms), 0 outside one or while it
// runs. The heartbeat carries it so the coordinator opens a disk problem only when the sweep did not restore the reserve.
var (
	urgentSweepAt atomic.Int64
	urgentEpisode atomic.Bool
)

// Perform one urgent pass when free space falls below twice the refusal floor (before placement refuses); the hourly
// pass continues as usual if the disk remains low. A failed read leaves pressure unknown.
func (e *executor) placementDisk(read func() (*float64, *float64), sweep func()) (*float64, *float64) {
	free, total := read()
	if contract.HostDiskReclaim(free, total) && !e.diskPressured {
		urgentEpisode.Store(true)
		sweep()
		free, total = read()
	}
	e.diskPressured = contract.HostDiskReclaim(free, total)
	if !e.diskPressured {
		urgentEpisode.Store(false)
		urgentSweepAt.Store(0)
	}
	return free, total
}
