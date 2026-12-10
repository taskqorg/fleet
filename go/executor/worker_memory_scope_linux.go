package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const workerMemoryScopeFile = "memory-scope.json"

type workerMemoryScope struct {
	Group string `json:"group"`
	PID   int    `json:"pid"`
	Birth string `json:"birth"`
}

type memoryScopeOwner struct {
	execution string
	binding   workerMemoryScope
	members   string
}

// The worker already verified its placement and holds the launch lock. A
// missing record leaves telemetry unknown and never affects the launch.
func writeWorkerMemoryScope(dir, scope string) {
	linuxMemoryOnsetSource().writeScopeBinding(dir, scope)
}

func (source memoryOnsetSource) writeScopeBinding(dir, scope string) {
	if source.boot == "" {
		return
	}
	info, err := os.Stat(scope)
	if err != nil {
		return
	}
	pid := os.Getpid()
	birth, err := linuxProcessIdentity(source.proc, pid)
	if err != nil {
		return
	}
	binding := workerMemoryScope{Group: memoryGroupID(source.boot, scope, info), PID: pid, Birth: birth}
	temp := filepath.Join(dir, workerMemoryScopeFile+".tmp")
	if err := os.WriteFile(temp, []byte(enc(binding)), 0o600); err == nil {
		_ = os.Rename(temp, filepath.Join(dir, workerMemoryScopeFile))
	}
}

func (source memoryOnsetSource) scopeLaunches() map[string]string {
	if source.db == nil {
		return nil
	}
	rows, err := source.db.Query(`SELECT l.execution FROM launches l JOIN commands c ON c.id=l.command WHERE c.terminal=0`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	launches := map[string]string{}
	for rows.Next() {
		var execution string
		if err := rows.Scan(&execution); err != nil {
			return nil
		}
		if filepath.IsLocal(execution) && filepath.Base(execution) == execution {
			launches[workerScope(workerDirFor(source.root, execution))] = execution
		}
	}
	if rows.Err() != nil {
		return nil
	}
	return launches
}

func (source memoryOnsetSource) readScopeOwner(root *os.Root, path, id, execution string) memoryScopeOwner {
	if execution == "" || filepath.Base(filepath.Dir(path)) != workerSlice {
		return memoryScopeOwner{}
	}
	b, err := os.ReadFile(filepath.Join(workerDirFor(source.root, execution), workerMemoryScopeFile))
	var binding workerMemoryScope
	if err != nil || json.Unmarshal(b, &binding) != nil || binding.Group != id || binding.PID <= 1 {
		return memoryScopeOwner{}
	}
	members := binding.members(root, source.proc)
	if members == "" {
		return memoryScopeOwner{}
	}
	return memoryScopeOwner{execution: execution, binding: binding, members: members}
}

func (b workerMemoryScope) members(root *os.Root, proc string) string {
	pids, err := root.ReadFile("cgroup.procs")
	if err != nil {
		return ""
	}
	members := strings.Fields(string(pids))
	if !slices.Contains(members, strconv.Itoa(b.PID)) {
		return ""
	}
	data, err := root.ReadFile("cgroup.stat")
	if err != nil {
		return ""
	}
	// The sampled charges are hierarchical. An observed child cgroup can
	// contribute to them without a separately verified workload binding.
	stats := memoryValues{}
	readMemoryValues(stats, string(data), []string{"nr_descendants", "nr_dying_descendants"})
	live, hasLive := stats["nr_descendants"]
	dying, hasDying := stats["nr_dying_descendants"]
	if !hasLive || !hasDying || live != 0 || dying != 0 {
		return ""
	}
	slices.Sort(members) // cgroup.procs does not specify an order.
	var identities strings.Builder
	for i, member := range members {
		pid, err := strconv.Atoi(member)
		if err != nil || pid <= 0 || i > 0 && members[i-1] == member {
			return ""
		}
		birth, err := linuxProcessIdentity(proc, pid)
		if err != nil || pid == b.PID && birth != b.Birth {
			return ""
		}
		identities.WriteString(member)
		identities.WriteByte(':')
		identities.WriteString(birth)
		identities.WriteByte('\n')
	}
	return identities.String()
}
