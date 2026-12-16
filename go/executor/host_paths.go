package main

// The named-path observation (contracts/host-protocol.schema.json hostPaths): which home folders and their direct
// children exist on this host, so placement can check a task's named path here and not only by platform.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"

	"fleet/errtrack"
)

const hostPathsCap = 4000

// hostPathsUnder lists "/" (so an empty scan still reads as observed), the homes below each parent and the children of
// each home, skipping the private folders. A home it cannot read adds home+"/*": its children are unobserved and pass.
// It returns nil (unknown) when the cap cut the list.
func hostPathsUnder(parents []string, skip []string) []string {
	out, full := hostPathsScan(parents, skip)
	if full {
		return nil
	}
	return out
}

// hostPathsReadDir and hostPathsStat are the scan's only file system calls (a var so a test can refuse or hang them).
var (
	hostPathsReadDir = os.ReadDir
	hostPathsStat    = os.Stat
)

func hostPathsScan(parents []string, skip []string) ([]string, bool) {
	out := []string{"/"}
	full := false
	add := func(p string) bool {
		if len(out) >= hostPathsCap {
			full = true
			return false
		}
		out = append(out, p)
		return true
	}
	for _, parent := range parents {
		homes := []string{parent}
		if parent != "/root" {
			entries, err := hostPathsReadDir(parent)
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					fmt.Fprintf(os.Stderr, "executor: host paths: %s unreadable, its homes are unobserved: %v\n", parent, err)
					add(parent + "/*") // an unreadable /home or /Users: its homes are unobserved and pass
				}
				continue
			}
			homes = nil
			for _, h := range entries {
				homes = append(homes, filepath.Join(parent, h.Name()))
			}
		}
		for _, home := range homes {
			if st, err := hostPathsStat(home); err != nil || !st.IsDir() || slices.Contains(skip, home) || !add(home) {
				continue
			}
			kids, err := hostPathsReadDir(home)
			if err != nil {
				add(home + "/*")
				continue
			}
			for _, k := range kids {
				p := filepath.Join(home, k.Name())
				if slices.Contains(skip, p) {
					continue
				}
				if !add(p) {
					return out, full
				}
			}
		}
	}
	return out, full
}

var (
	hostPathsMu      sync.Mutex
	hostPathsAt      time.Time
	hostPathsLast    []string
	hostPathsRunning bool
	hostPathsScanFn  = func() []string { return hostPathsUnder(hostPathParents(runtime.GOOS), privateFolders()) }
)

// hostPathParents: the folders that hold homes on this platform. On macOS /home is the autofs auto_home map: macOS
// treats any access to it as a network volume and holds the call on a privacy (TCC) prompt until someone answers it, so
// only /Users is read there.
func hostPathParents(goos string) []string {
	if goos == "darwin" {
		return []string{"/Users"}
	}
	return []string{"/home", "/root"}
}

// observeHostPaths is the cached list (refreshed every five minutes); nil on a platform without these layouts, or
// before the first scan ends (unknown). The scan runs on its own goroutine: a file system call that waits (a privacy
// prompt, a hung mount) costs the report this field, never the poll.
func observeHostPaths() []string {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return nil
	}
	hostPathsMu.Lock()
	defer hostPathsMu.Unlock()
	if !hostPathsRunning && (hostPathsAt.IsZero() || time.Since(hostPathsAt) > 5*time.Minute) {
		hostPathsRunning = true
		errtrack.Go("host-paths.scan", func() {
			got := hostPathsScanFn()
			hostPathsMu.Lock()
			defer hostPathsMu.Unlock()
			hostPathsLast, hostPathsAt, hostPathsRunning = append([]string{}, got...), time.Now(), false
		})
	}
	return hostPathsLast
}
