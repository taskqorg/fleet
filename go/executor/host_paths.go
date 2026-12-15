package main

// The named-path observation (contracts/host-protocol.schema.json hostPaths): which home folders and their direct
// children exist on this host, so placement can check a task's named path here and not only by platform.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"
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
			entries, err := os.ReadDir(parent)
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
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
			if st, err := os.Stat(home); err != nil || !st.IsDir() || slices.Contains(skip, home) || !add(home) {
				continue
			}
			kids, err := os.ReadDir(home)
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
	hostPathsMu   sync.Mutex
	hostPathsAt   time.Time
	hostPathsLast []string
)

// observeHostPaths is the cached list (five minutes); nil on a platform without these layouts (unknown).
func observeHostPaths() []string {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return nil
	}
	hostPathsMu.Lock()
	defer hostPathsMu.Unlock()
	if hostPathsLast == nil || time.Since(hostPathsAt) > 5*time.Minute {
		hostPathsLast = append([]string{}, hostPathsUnder([]string{"/home", "/root", "/Users"}, privateFolders())...)
		hostPathsAt = time.Now()
	}
	return hostPathsLast
}
