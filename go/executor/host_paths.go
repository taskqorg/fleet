package main

// The named-path observation (contracts/host-protocol.schema.json hostPaths): which home folders and their direct
// children exist on this host, so placement can check a task's named path here and not only by platform.

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

const hostPathsCap = 4000

// hostPathsUnder lists the homes below each parent and the visible children of each home, skipping the private folders
// and hidden names. A directory it cannot read adds only itself.
func hostPathsUnder(parents []string, skip []string) []string {
	var out []string
	add := func(p string) bool {
		if len(out) >= hostPathsCap {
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
				continue
			}
			for _, k := range kids {
				p := filepath.Join(home, k.Name())
				if strings.HasPrefix(k.Name(), ".") || slices.Contains(skip, p) {
					continue
				}
				if !add(p) {
					return out
				}
			}
		}
	}
	return out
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
