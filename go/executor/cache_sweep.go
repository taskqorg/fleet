package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// boundedDir: one cache folder of the per-project cache root <root>/go-cache/<sha256(project)> (projectCacheEnv). The
// bound is the host's free-space reserve (contract.HostDiskReserve), not a size: the sweeper evicts the oldest units,
// lowest tier first, until the reserve is back. Adding a cache means adding one entry here.
type boundedDir struct {
	sub       string        // folder under the project cache root, the ledger category
	owner     string        // the tool that owns and refills it
	tier      int           // eviction order: 0 first; the urgent sweep reaches one more tier each escalation
	depth     int           // eviction unit: entries this many levels below the folder (build: its files, others: top-level entries)
	exclusive bool          // evicted only while the journal shows no run of the project, under cleanupMu
	keep      time.Duration // a unit used within this time is never evicted
}

// buildCacheKeep: a go command finds a cached file once and opens it later in the same build, where a missing file is an
// error, not a cache miss. It refreshes the mtime of a file it uses only when that is over an hour old (mtimeInterval in
// cmd/go/internal/cache), so a file in use can look an hour older than it is. The second hour is for the build itself.
const buildCacheKeep = 2 * time.Hour

// maxEvictionTier: the deepest tier of boundedDirs.
const maxEvictionTier = 2

var boundedDirs = []boundedDir{
	{"build", "go build (GOCACHE)", 0, 2, false, buildCacheKeep},
	{"path", "go install (GOPATH)", 1, 1, true, 0},
	{"modules", "go modules (GOMODCACHE)", 2, 1, true, 0},
	{"xdg", "XDG_CACHE_HOME", 2, 1, true, 0},
	{"npm", "npm cache", 2, 1, true, 0},
	{"pnpm-store", "pnpm store", 2, 1, true, 0},
	{"playwright", "Playwright browsers", 2, 1, true, 0},
}

type evictUnit struct {
	path, project string
	dir           boundedDir
	mod           time.Time
}

// boundedUnits lists the eviction units of every project up to tier, oldest first within a tier.
func boundedUnits(root string, tier int) []evictUnit {
	parent := filepath.Join(root, "go-cache")
	projects, err := os.ReadDir(parent)
	if err != nil {
		return nil
	}
	var out []evictUnit
	for _, proj := range projects {
		if !proj.IsDir() || proj.Type()&fs.ModeSymlink != 0 {
			continue
		}
		for _, bd := range boundedDirs {
			dir := filepath.Join(parent, proj.Name(), bd.sub)
			if bd.tier > tier || !realDirectory(dir) {
				continue
			}
			if bd.sub == "pnpm-store" && proj.Name() == sha([]byte(webBuildProject)) {
				continue // a host without it takes no interface task (fillPnpmStore)
			}
			paths := []string{dir}
			for level := 0; level < bd.depth; level++ {
				var next []string
				for _, p := range paths {
					entries, _ := os.ReadDir(p)
					for _, en := range entries {
						if en.Type()&fs.ModeSymlink == 0 && (level+1 == bd.depth || en.IsDir()) {
							next = append(next, filepath.Join(p, en.Name()))
						}
					}
				}
				paths = next
			}
			for _, p := range paths {
				if st, err := os.Lstat(p); err == nil && st.Mode()&fs.ModeSymlink == 0 {
					out = append(out, evictUnit{p, proj.Name(), bd, st.ModTime()})
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].dir.tier != out[j].dir.tier {
			return out[i].dir.tier < out[j].dir.tier
		}
		return out[i].mod.Before(out[j].mod)
	})
	return out
}

// inUse reads the time again: a build may have used the unit since the listing.
func (u evictUnit) inUse() bool {
	if u.dir.keep == 0 {
		return false
	}
	st, err := os.Lstat(u.path)
	return err != nil || time.Since(st.ModTime()) < u.dir.keep
}

// evictForReserve restores the free-space reserve: when the work volume is below it, it evicts units in eviction order
// until the bytes freed bring it back (a WSL volume may report only a part of the gain, so the count is bytes freed, not a
// second read) or no unit may go. An unknown reading evicts nothing.
func (e *executor) evictForReserve(root string, tier int) cleanupLedger {
	free, total := readHostVolume(root)
	reserve, ok := contract.HostDiskReserve(total)
	if !ok || free == nil || *free >= reserve {
		return cleanupLedger{}
	}
	return e.evictCacheBytes(root, tier, reserve-*free, false)
}

func (e *executor) evictCacheBytes(root string, tier int, need float64, idleOnly bool) cleanupLedger {
	var c cleanupLedger
	for _, u := range boundedUnits(root, tier) {
		if float64(c.bytes) >= need {
			break
		}
		e.cleanupMu.Lock()
		if !u.inUse() && (!(idleOnly || u.dir.exclusive) || !e.projectLive(u.project)) {
			size, _ := newDiskFileScan().measureFiles(u.path, nil, idleOnly)
			if removeTree(u.path) == nil {
				c.dirs++
				c.freed(u.dir.sub, size)
			}
		}
		e.cleanupMu.Unlock()
	}
	return c
}

// projectLive: the journal shows an open command or a launch of the project whose cache root is named by hash. Unknown
// (no journal, a read or parse failure) reads live.
func (e *executor) projectLive(hash string) bool {
	if e.db == nil {
		return true
	}
	rows, err := e.db.Query(`SELECT body FROM commands WHERE terminal=0 OR id IN (SELECT command FROM launches)`)
	if err != nil {
		return true
	}
	defer rows.Close()
	for rows.Next() {
		var body string
		if rows.Scan(&body) != nil {
			return true
		}
		var v any
		if json.Unmarshal([]byte(body), &v) != nil || bodyHasProject(v, hash) {
			return true
		}
	}
	return rows.Err() != nil
}

func bodyHasProject(v any, hash string) bool {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if s, ok := val.(string); ok && k == "projectId" {
				sum := sha256.Sum256([]byte(s))
				if hex.EncodeToString(sum[:]) == hash {
					return true
				}
			} else if bodyHasProject(val, hash) {
				return true
			}
		}
	case []any:
		for _, val := range x {
			if bodyHasProject(val, hash) {
				return true
			}
		}
	}
	return false
}

// volumeTrim: fstrim on this host. A call that is bound to fail is not started: the program is missing, the process has
// no CAP_SYS_ADMIN (the FITRIM ioctl needs it), or an earlier call got an answer that holds for the life of the process.
type volumeTrim struct {
	places []string               // where the program may be: a user unit's PATH can lack the sbin folders
	status string                 // the process status file that names its effective capabilities
	bound  atomic.Pointer[string] // the output of a call that was refused or not supported
}

var hostTrim = &volumeTrim{places: []string{"fstrim", "/usr/sbin/fstrim", "/sbin/fstrim"}, status: "/proc/self/status"}

// run trims the volume of path and answers the ledger state ("ok", "missing", "refused" or "failed") and its reason.
func (t *volumeTrim) run(path string) (state, reason string) {
	program, denied := "", ""
	for _, place := range t.places {
		found, err := exec.LookPath(place)
		if err == nil {
			program = found
			break
		}
		if errors.Is(err, fs.ErrPermission) {
			denied = err.Error()
		}
	}
	if program == "" {
		if denied != "" {
			return "refused", denied
		}
		return "missing", "no fstrim program in " + strings.Join(t.places, ", ")
	}
	if lacksSysAdmin(t.status) {
		return "refused", "the executor has no CAP_SYS_ADMIN"
	}
	if earlier := t.bound.Load(); earlier != nil {
		return trimFailure(*earlier), *earlier
	}
	cmd := obs.Command(program, "-v", path)
	cmd.Env = append(os.Environ(), "LC_ALL=C") // trimFailure reads the English messages
	out, err := cmd.CombinedOutput()
	if err == nil {
		return "ok", ""
	}
	if reason = strings.TrimSpace(string(out)); reason == "" {
		reason = err.Error()
	}
	state = trimFailure(reason)
	if state == "refused" || strings.Contains(reason, "not supported") {
		t.bound.Store(&reason)
	}
	return state, reason
}

func trimFailure(output string) string {
	if low := strings.ToLower(output); strings.Contains(low, "not permitted") || strings.Contains(low, "permission denied") {
		return "refused"
	}
	return "failed"
}

// lacksSysAdmin: the status file shows effective capabilities without CAP_SYS_ADMIN. Unknown is false: the call answers.
func lacksSysAdmin(status string) bool {
	const capSysAdmin = 21
	raw, err := os.ReadFile(status)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if value, ok := strings.CutPrefix(line, "CapEff:"); ok {
			caps, err := strconv.ParseUint(strings.TrimSpace(value), 16, 64)
			return err == nil && caps&(1<<capSysAdmin) == 0
		}
	}
	return false
}

// trimVolume: on a WSL host, a sweep that freed bytes runs fstrim so the Windows volume gets the space back. The ledger
// names the state and, unless it is "ok", the reason; no state fails the sweep.
func (c *cleanupLedger) trimVolume(root string) {
	if c.bytes == 0 || platform() != string(contract.PlatformWin32) {
		return
	}
	c.fstrim, c.fstrimReason = hostTrim.run(root)
}
