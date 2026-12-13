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
		if strings.HasPrefix(s, "preparation failed") {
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
		f = doc{"id": id, "hostId": host, "tasks": []any{}}
	}
	if !slices.Contains(strs(f["tasks"]), key) {
		f["tasks"] = append(anys(f["tasks"]), key)
	}
	f["cause"], f["at"] = cause, nowMs()
	if err := put(q, "host-fault", f); err != nil {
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
	names := []string{}
	for _, t := range strs(f["tasks"]) {
		if r, _ := first(q, "SELECT coalesce(code,id) AS c FROM task WHERE id=$1", t); r != nil {
			t = astr(r["c"])
		}
		names = append(names, t)
	}
	text := fmt.Sprintf("Host %s fails preparing runs: %s. Waiting: %s. Fleet places them on another host, or retries here when a preparation succeeds.", host, cause, strings.Join(names, ", "))
	held, err := problemHeld(q, hostFaultCauseKey(host))
	if err != nil {
		return err
	}
	if held != nil {
		return exec(q, "UPDATE question SET text=$2 WHERE id=$1 AND state='open'", held["id"], text)
	}
	return problemOpen(q, hostFaultCauseKey(host), nil, text)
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
		if slices.Contains(strs(f["tasks"]), key) && float64(nowMs())-num(f["at"]) < hostFaultProbeMs {
			out[h] = astr(f["cause"])
		}
	}
	return out, nil
}

// retryFailedTask: a failed task whose last run ended before the agent started, for a host or environment cause, runs
// again: the same session gets a new run, placed by the ordinary dispatch (after the host is repaired).
func retryFailedTask(q *Request, id string) error {
	last, err := first(q, "SELECT id,session_id,problem,started_at FROM execution WHERE task_id=$1 AND kind='agent_run' ORDER BY seq DESC LIMIT 1", id)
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
