package main

// Host faults (task T-FLT-994): a run that fails before the agent starts for a host or environment cause (a preparation
// that failed: git fetch, checkout, workspace, host-files, readiness) does not fail the task. The execution goes back to
// the dispatch queue; the host is skipped for that task (rankCandidates) and marked in one host-fault document per host.
// With no other eligible host the execution waits (placement, cause host:<id>:preparation). The same placement loop
// retries it: the mark clears when a start succeeds on that host, and after hostFaultProbeMs the host is eligible again
// for one probe, whose failure renews the mark. One Problem per host and cause names the waiting tasks.

import (
	"fmt"
	"slices"
	"strings"

	"fleet/contract"
)

const hostFaultProbeMs = 10 * 60 * 1000

func hostFaultCauseKey(host string) string { return "problem:host:" + host + ":preparation" }

// preparationFault: the host cause of a start that failed before the agent ran; "" for any other failure.
func preparationFault(q *Request, e doc, b *contract.Receipt) (string, error) {
	if e["startedAt"] != nil || e["stopRequested"] == true || e["dispatch"] == nil || astr(e["hostId"]) == "" {
		return "", nil
	}
	row, err := first(q, "SELECT problem FROM execution WHERE id=$1", e["id"])
	if err != nil {
		return "", err
	}
	for _, s := range []string{astr(row["problem"]), deref(b.Error)} {
		// Invalid input or a busy session repeats on any host: those stay failures.
		if strings.HasPrefix(s, "preparation failed") && !strings.HasPrefix(s, "preparation failed: invalid ") && !strings.HasPrefix(s, "preparation failed: session busy") {
			return s, nil
		}
	}
	return "", nil
}

// faultKey: what a host is skipped for: the task, else the execution itself.
func faultKey(q *Request, e doc) (string, error) {
	row, err := first(q, "SELECT task_id FROM execution WHERE id=$1", e["id"])
	if err != nil {
		return "", err
	}
	return firstString(row["task_id"], e["id"]), nil
}

// requeueAfterFault: the failed start returns to the dispatch queue and the host is marked for this task.
func requeueAfterFault(q *Request, e doc, cause string) error {
	host := astr(e["hostId"])
	key, err := faultKey(q, e)
	if err != nil {
		return err
	}
	id := "hostfault:" + host
	f, err := maybe(q, id, "host-fault")
	if err != nil {
		return err
	}
	if f == nil {
		f = doc{"id": id, "hostId": host}
	}
	tasks := mapOf(f["tasks"])
	if tasks == nil {
		tasks = doc{}
	}
	tasks[key] = cause // each task keeps the cause of its own fault
	f["tasks"], f["at"] = tasks, nowMs()
	if err := put(q, "host-fault", f); err != nil {
		return err
	}
	// The failed attempt stays as its own failed execution with its events: the next host numbers its events from the start.
	attempt := mapOf(clone(e))
	aid := astr(e["id"]) + ":fault:" + host + ":" + newID()
	attempt["id"], attempt["executionId"], attempt["state"], attempt["finishedAt"] = aid, aid, "failed", nowMs()
	attempt["error"] = cause
	if err := put(q, "execution", attempt); err != nil {
		return err
	}
	if err := exec(q, "UPDATE document SET data=jsonb_set(data,'{executionId}',to_jsonb($2::text)) WHERE kind IN ('event','event-delta') AND data->>'executionId'=$1", e["id"], aid); err != nil {
		return err
	}
	e["hostId"] = nil
	delete(e, "observation")
	if err := put(q, "execution", e); err != nil {
		return err
	}
	if err := exec(q, "UPDATE execution SET problem=NULL WHERE id=$1", e["id"]); err != nil {
		return err
	}
	return syncHostFaultProblem(q, f)
}

// syncHostFaultProblem: the one Problem of a host and cause, naming the tasks still waiting on it.
func syncHostFaultProblem(q *Request, f doc) error {
	host := astr(f["hostId"])
	lines := []string{}
	for t, c := range mapOf(f["tasks"]) {
		if r, _ := first(q, "SELECT coalesce(code,id) AS c FROM task WHERE id=$1", t); r != nil {
			t = astr(r["c"])
		}
		lines = append(lines, fmt.Sprintf("%s (%v)", t, c))
	}
	slices.Sort(lines)
	text := fmt.Sprintf("Host %s fails preparing runs. Waiting: %s. Fleet places them on another host, or retries here when a preparation succeeds.", host, strings.Join(lines, "; "))
	held, err := problemHeld(q, hostFaultCauseKey(host))
	if err != nil {
		return err
	}
	if held != nil {
		return exec(q, "UPDATE question SET text=$2 WHERE id=$1 AND state='open'", held["id"], text)
	}
	return problemOpen(q, hostFaultCauseKey(host), nil, text)
}

// startedElsewhere: a task that started is no longer waiting on any host fault.
func startedElsewhere(q *Request, e doc) error {
	key, err := faultKey(q, e)
	if err != nil {
		return err
	}
	fs, err := all(q, "host-fault", nil)
	if err != nil {
		return err
	}
	for _, f := range fs {
		tasks := mapOf(f["tasks"])
		if _, ok := tasks[key]; !ok || astr(f["hostId"]) == astr(e["hostId"]) {
			continue
		}
		delete(tasks, key)
		if len(tasks) == 0 {
			if err := clearHostFault(q, astr(f["hostId"])); err != nil {
				return err
			}
			continue
		}
		f["tasks"] = tasks
		if err := put(q, "host-fault", f); err != nil {
			return err
		}
		if err := syncHostFaultProblem(q, f); err != nil {
			return err
		}
	}
	return nil
}

// probeClaimed: the host just took a probe run; the mark renews so one poll sends one probe.
func probeClaimed(q *Request, k *dispatchContext, host string, e doc) error {
	f := k.faults[host]
	if f == nil {
		return nil
	}
	key, err := faultKey(q, e)
	if err != nil {
		return err
	}
	if _, marked := mapOf(f["tasks"])[key]; !marked { // only the marked work is the probe
		return nil
	}
	f["at"] = nowMs()
	return put(q, "host-fault", f)
}

// clearHostFault: a start succeeded on host, so its preparation works again.
func clearHostFault(q *Request, host string) error {
	if host == "" {
		return nil
	}
	tag, err := q.tx.Exec(q.ctx(), "DELETE FROM document WHERE kind='host-fault' AND id=$1", "hostfault:"+host)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	return problemClose(q, hostFaultCauseKey(host))
}

// hostFaultSkips: the hosts marked for the execution's task, until the probe delay passes.
func hostFaultSkips(q *Request, k *dispatchContext, e doc) (map[string]string, error) {
	if k.faults == nil {
		fs, err := all(q, "host-fault", nil)
		if err != nil {
			return nil, err
		}
		k.faults = map[string]doc{}
		for _, f := range fs {
			k.faults[astr(f["hostId"])] = f
		}
	}
	if len(k.faults) == 0 {
		return nil, nil
	}
	key, err := faultKey(q, e)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for h, f := range k.faults {
		if _, marked := mapOf(f["tasks"])[key]; marked && float64(nowMs())-num(f["at"]) < hostFaultProbeMs {
			out[h] = astr(mapOf(f["tasks"])[key])
		}
	}
	return out, nil
}

// retryFailedTask: a failed task whose last run ended before the agent started, for a host or environment cause, runs
// again: the same session gets a new run, placed by the ordinary dispatch (after the host is repaired).
func retryFailedTask(q *Request, id string) error {
	last, err := first(q, "SELECT id,session_id,problem,started_at FROM execution WHERE task_id=$1 AND kind='agent_run' AND id NOT LIKE '%:fault:%' ORDER BY seq DESC LIMIT 1", id)
	if err != nil {
		return err
	}
	if last == nil || last["started_at"] != nil || !strings.HasPrefix(astr(last["problem"]), "preparation failed") {
		return fail(409, "Only a task whose last run failed preparing on its host can be retried")
	}
	if _, err := taskTransition(q, id, "retry", ""); err != nil {
		return err
	}
	prev, err := get(q, astr(last["id"]), "execution")
	if err != nil {
		return err
	}
	s, err := get(q, astr(last["session_id"]), "session")
	if err != nil {
		return err
	}
	if err := refreshProfile(q, s); err != nil {
		return err
	}
	_, err = enqueue(q, s, astr(mapOf(prev["dispatch"])["input"]), "retry:"+newID(), nil, doc{"deliveryId": id}, "")
	return err
}

// pruneHostFaults: a marked task that no longer waits (cancelled, started elsewhere) leaves its mark and the Problem.
func pruneHostFaults(q *Request) error {
	fs, err := all(q, "host-fault", nil)
	if err != nil {
		return err
	}
	for _, f := range fs {
		tasks, changed := mapOf(f["tasks"]), false
		for key := range tasks {
			waiting, err := has(q, "SELECT 1 FROM execution x WHERE (x.task_id=$1 OR x.id=$1) AND x.kind='agent_run' AND x.state='preparing' AND (x.task_id IS NULL OR EXISTS (SELECT 1 FROM task t WHERE t.id=x.task_id AND t.state IN ('queued','in_progress','waiting','paused')))", key)
			if err != nil {
				return err
			}
			if !waiting {
				delete(tasks, key)
				changed = true
			}
		}
		if len(tasks) == 0 {
			if err := clearHostFault(q, astr(f["hostId"])); err != nil {
				return err
			}
		} else if changed {
			f["tasks"] = tasks
			if err := put(q, "host-fault", f); err != nil {
				return err
			}
			if err := syncHostFaultProblem(q, f); err != nil {
				return err
			}
		}
	}
	return nil
}
