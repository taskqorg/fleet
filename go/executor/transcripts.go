// Transcripts of Fleet's own Claude, Codex and Antigravity accounts go 14 days after their last use (T-FLT-1378). The hourly
// inventory sends the ids of the old ones, and the ids in the folders they were run in (a session folder is named after
// its conversation); the coordinator answers those no open or bot conversation holds; the host deletes them. A
// conversation that comes back to a deleted one starts afresh with a hand-over (host_events.go, resumeRefused). Any
// doubt keeps.
package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"fleet/executor/supervise"
)

const (
	transcriptKeep = 14 * 24 * time.Hour
	// transcriptAsk bounds one request (about 200 KB of ids); the oldest go first, the next pass takes more.
	transcriptAsk    = 5000
	transcriptIDForm = `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`
)

var (
	claudeTranscript = regexp.MustCompile(`^(` + transcriptIDForm + `)\.jsonl$`)
	codexRollout     = regexp.MustCompile(`^rollout-.+-(` + transcriptIDForm + `)\.jsonl$`)
	// codexParents: what the first line of a rollout names as the thread it was forked or spawned from.
	codexParents  = regexp.MustCompile(`"(?:forked_from_id|parent_thread_id|thread_id)":"(` + transcriptIDForm + `)"`)
	codexSubagent = regexp.MustCompile(`"source":\{"subagent"|"thread_source":"subagent"`)
	antigravityDB = regexp.MustCompile(`^(` + transcriptIDForm + `)\.db$`)
	folderIDs     = regexp.MustCompile(transcriptIDForm)
	sessionFolder = regexp.MustCompile(`^` + transcriptIDForm + `$`)
)

// transcript: one native session, with every copy Fleet's accounts hold of it (a Claude fork copies its source).
type transcript struct {
	harness string
	homes   []registryEntry // the account of each path
	paths   []string
	parents []string
	// folders: the ids in the paths of the folders it was run in, the conversation's among them.
	folders []string
	// subagent: a Codex thread another one spawned; it stays while that one stays.
	subagent bool
	keep     bool      // its file could not be read
	last     time.Time // newest change of any copy: its last use
	bytes    int64
}

// transcriptAccounts: Fleet's own account folders, never the harness folders of the person the
// executor runs as.
func transcriptAccounts() []registryEntry {
	reg, err := readRegistry()
	if err != nil {
		return nil
	}
	accounts := []registryEntry{{Harness: "codex", Home: os.Getenv("FLEET_NATIVE_HOME"), NativeHome: os.Getenv("FLEET_CODEX_HOME"), Executable: envOr("FLEET_CODEX_BIN", "codex")}}
	for _, name := range sortedKeysOf(reg) {
		accounts = append(accounts, reg[name])
	}
	return slices.DeleteFunc(accounts, func(a registryEntry) bool {
		return !slices.Contains([]string{"claude", "codex", "antigravity"}, a.Harness) || !filepath.IsAbs(a.NativeHome) || personalHarnessDir(a.NativeHome)
	})
}

// personalHarnessDir: dir is, or is inside, ~/.claude, ~/.codex or ~/.gemini; unknown counts as yes.
func personalHarnessDir(dir string) bool {
	u, err := user.Current()
	if err != nil {
		return true
	}
	at, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return true
	}
	for _, name := range []string{".claude", ".codex", ".gemini"} {
		own := filepath.Join(u.HomeDir, name)
		if resolved, err := filepath.EvalSymlinks(own); err == nil {
			own = resolved
		}
		if at == own || strings.HasPrefix(at, own+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// scanTranscripts: sessionRoots are where this host makes session folders.
func scanTranscripts(accounts []registryEntry, sessionRoots ...string) map[string]*transcript {
	all := map[string]*transcript{}
	add := func(a registryEntry, id, path string) *transcript {
		t := all[id]
		if t == nil {
			t = &transcript{harness: a.Harness}
			all[id] = t
		}
		if slices.Contains(t.paths, path) {
			return t
		}
		t.homes, t.paths = append(t.homes, a), append(t.paths, path)
		last, size := transcriptUse(path)
		t.bytes += size
		if last.After(t.last) {
			t.last = last
		}
		return t
	}
	for _, a := range accounts {
		if a.Harness == "claude" {
			// projects/<folder>/<id>.jsonl, with the subagents and tool results of that session in <folder>/<id>/.
			root := filepath.Join(a.NativeHome, "projects")
			if !realDirectory(root) { // a link could lead into the person's own folder
				continue
			}
			projects, _ := os.ReadDir(root)
			for _, p := range projects {
				dir := filepath.Join(a.NativeHome, "projects", p.Name())
				files, _ := os.ReadDir(dir) // a link is no project folder: p.IsDir is false for it
				for _, f := range files {
					if m := claudeTranscript.FindStringSubmatch(f.Name()); m != nil && p.IsDir() && f.Type().IsRegular() {
						t := add(a, m[1], filepath.Join(dir, f.Name()))
						t.folders = append(t.folders, folderIDs.FindAllString(p.Name(), -1)...)
						if side := filepath.Join(dir, m[1]); realDirectory(side) {
							add(a, m[1], side)
						}
					}
				}
			}
			continue
		}
		if a.Harness == "antigravity" {
			// antigravity-cli/conversations/<id>.db with its -wal and -shm, and brain/<id>/.
			root := filepath.Join(a.NativeHome, "antigravity-cli")
			dir := filepath.Join(root, "conversations")
			if !realDirectory(root) || !realDirectory(dir) {
				continue
			}
			listed := antigravitySummaries(filepath.Join(root, "conversation_summaries.db"))
			files, _ := os.ReadDir(dir)
			for _, f := range files {
				m := antigravityDB.FindStringSubmatch(f.Name())
				if m == nil || !f.Type().IsRegular() {
					continue
				}
				db := filepath.Join(dir, f.Name())
				t := add(a, m[1], db)
				for _, side := range []string{db + "-wal", db + "-shm"} {
					if isFile(side) {
						add(a, m[1], side)
					}
				}
				// A linked brain folder could lead into the person's own history.
				if side := filepath.Join(root, "brain", m[1]); realDirectory(filepath.Dir(side)) && realDirectory(side) {
					add(a, m[1], side)
				}
				readSummary(t, listed, m[1], a.Home, sessionRoots)
			}
			continue
		}
		for _, root := range []string{"sessions", "archived_sessions"} {
			_ = filepath.WalkDir(filepath.Join(a.NativeHome, root), func(path string, d fs.DirEntry, err error) error {
				if err != nil || !d.Type().IsRegular() {
					return nil
				}
				if m := codexRollout.FindStringSubmatch(d.Name()); m != nil {
					readRollout(add(a, m[1], path), path, m[1])
				}
				return nil
			})
		}
	}
	return all
}

// antigravitySummary: what agy's summary index holds about a conversation: the folders it ran in and its parents.
type antigravitySummary struct {
	workspaces, parent, spawner string
	nonTop                      bool
}

// antigravitySummaries reads the index without writing to it; nothing when it cannot be read whole.
func antigravitySummaries(path string) map[string]antigravitySummary {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(1000)")
	if err != nil {
		return nil
	}
	defer db.Close()
	rows, err := db.Query(`SELECT conversation_id, workspace_uris, parent_conversation_id, spawner_conversation_id, non_top_level FROM conversation_summaries`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	all := map[string]antigravitySummary{}
	for rows.Next() {
		var id string
		var s antigravitySummary
		if rows.Scan(&id, &s.workspaces, &s.parent, &s.spawner, &s.nonTop) != nil {
			return nil
		}
		all[id] = s
	}
	if rows.Err() != nil {
		return nil
	}
	return all
}

// readSummary is readRollout for Antigravity. A conversation goes only when every folder it ran in is a Fleet session
// folder, or every one is a place Fleet's own account probes run in: the account's home, or the worktree of a sandbox
// probe. Anything else stays.
func readSummary(t *transcript, listed map[string]antigravitySummary, own, home string, sessionRoots []string) {
	s := listed[own]
	var uris []string
	_ = json.Unmarshal([]byte(s.workspaces), &uris)
	probes := 0
	for _, uri := range uris {
		dir, ok := strings.CutPrefix(uri, "file://")
		if ok && dir == home {
			probes++
			continue
		}
		for _, root := range sessionRoots {
			rel, inside := strings.CutPrefix(dir, root+"/")
			name, rest, _ := strings.Cut(rel, "/")
			if !ok || !inside || filepath.Clean(dir) != dir {
				continue
			}
			if sessionFolder.MatchString(name) {
				t.folders = append(t.folders, name)
			} else if strings.HasPrefix(name, ".antigravity-probe-session-") && rest == "worktree" {
				probes++
			} else {
				continue
			}
			break
		}
	}
	if len(uris) == 0 || probes != len(uris) && len(t.folders) != len(uris) {
		t.keep = true
		return
	}
	for _, p := range []string{s.parent, s.spawner} {
		if p != "" && p != own {
			t.parents = append(t.parents, p)
		}
	}
	t.subagent = t.subagent || s.nonTop || len(t.parents) > 0
}

// transcriptUse: the newest change and the size of a transcript file or folder.
func transcriptUse(path string) (last time.Time, size int64) {
	err := filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.ModTime().After(last) {
			last = info.ModTime()
		}
		if !d.IsDir() {
			size += info.Size()
		}
		return nil
	})
	if err != nil {
		return time.Now(), size // unreadable: as if just used
	}
	return last, size
}

// readRollout takes from a rollout's first line its parents, the folder it ran in and whether it is a subagent.
func readRollout(t *transcript, path, own string) {
	var first []byte
	f, err := os.Open(path)
	if err == nil {
		defer f.Close()
		first, err = bufio.NewReader(f).ReadBytes('\n')
	}
	var meta struct {
		Payload struct {
			Cwd string `json:"cwd"`
		} `json:"payload"`
	}
	if err != nil || json.Unmarshal(first, &meta) != nil || meta.Payload.Cwd == "" {
		t.keep = true
		return
	}
	for _, m := range codexParents.FindAllSubmatch(first, -1) {
		if p := string(m[1]); p != own {
			t.parents = append(t.parents, p)
		}
	}
	t.folders = append(t.folders, folderIDs.FindAllString(meta.Payload.Cwd, -1)...)
	t.subagent = t.subagent || codexSubagent.Match(first)
}

// transcriptCandidates: the ids nothing used for transcriptKeep, the oldest first, and what to ask the coordinator:
// those ids and their folder ids.
func transcriptCandidates(all map[string]*transcript, now time.Time) (ids, ask []string) {
	for id, t := range all {
		if !t.keep && now.Sub(t.last) > transcriptKeep {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int { return all[a].last.Compare(all[b].last) })
	ids = ids[:min(len(ids), transcriptAsk)]
	ask = slices.Clone(ids)
	for _, id := range ids {
		ask = append(ask, all[id].folders...)
	}
	slices.Sort(ask)
	return ids, slices.Compact(ask)
}

// transcriptPlan: of the old ids, those the coordinator lets go together with every folder id of theirs, without the
// parents of any that stays and the subagents of a parent that stays. Newest id first: Codex ids are time-ordered and
// `codex delete` refuses a parent while a child of it exists.
func transcriptPlan(all map[string]*transcript, old, drop []string) []string {
	free := map[string]bool{}
	for _, id := range drop {
		free[id] = true
	}
	going := map[string]bool{}
	for _, id := range old {
		going[id] = free[id] && !slices.ContainsFunc(all[id].folders, func(f string) bool { return !free[f] })
	}
	for changed := true; changed; {
		changed = false
		for id, t := range all {
			// A subagent without a known parent that goes stays.
			if going[id] && t.subagent && (len(t.parents) == 0 || slices.ContainsFunc(t.parents, func(p string) bool { return !going[p] })) {
				going[id], changed = false, true
			}
			for _, p := range t.parents {
				if !going[id] && going[p] {
					going[p], changed = false, true
				}
			}
		}
	}
	var ids []string
	for id, ok := range going {
		if ok {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int { return strings.Compare(b, a) })
	return ids
}

// deleteTranscripts: Claude has no command for one session, and `agy conversations clean` cannot be pointed at an
// account folder, so their files go; Codex deletes its own, which also keeps
// its databases right. marks holds Fleet's note of the instructions a Codex thread got: it goes with the thread.
func deleteTranscripts(ctx context.Context, all map[string]*transcript, ids []string, marks string) (c cleanupLedger) {
	failed := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		t := all[id]
		// Used since the scan: a long pass must not delete what a run has just resumed.
		if slices.ContainsFunc(t.paths, func(p string) bool { last, _ := transcriptUse(p); return time.Since(last) <= transcriptKeep }) {
			continue
		}
		var err error
		done := map[string]bool{}
		for i, path := range t.paths {
			if t.harness != "codex" {
				err = os.RemoveAll(path)
			} else if a := t.homes[i]; !done[a.NativeHome] {
				done[a.NativeHome] = true
				err = codexDelete(a, id)
			}
			if err != nil {
				break
			}
		}
		if err != nil {
			failed++
			continue
		}
		c.freed("transcripts", t.bytes)
		if t.harness == "codex" {
			_ = os.Remove(filepath.Join(marks, id))
		}
	}
	if failed > 0 {
		fmt.Fprintf(os.Stderr, "executor: %d of %d old transcripts could not be deleted\n", failed, len(ids))
	}
	return c
}

func codexDelete(a registryEntry, id string) error {
	exe, _, err := runExecutable("codex", a.Executable, M{})
	if err != nil {
		return err
	}
	cmd := newCmd(exe, a.NativeHome)
	cmd.Args = append(cmd.Args, "delete", "--force", id)
	setEnv(cmd, "HOME", a.Home)
	setEnv(cmd, "CODEX_HOME", a.NativeHome)
	passEnv(cmd, nativeEnvAllow...)
	p, err := supervise.Spawn(supervise.Spec{Cmd: cmd, Deadline: time.Minute, KillLeftovers: true})
	if err != nil {
		return err
	}
	return p.Wait()
}
