package main

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/phaseadmission"
)

func init() { op("hosts_resource_queue", hostsResourceQueue) }

func hostsResourceQueue(q *Request, r *contract.HostsResourceQueueRequest) (contract.HostsResourceQueueReply, error) {
	out := contract.HostsResourceQueueReply{Hosts: []contract.HostResourceQueue{}}
	if err := excludeCheck(r.ExcludeProjectIds); err != nil {
		return out, err
	}
	hosts, err := hostsLive(q)
	if err != nil {
		return out, err
	}
	if r.HostId != nil {
		hosts = slices.DeleteFunc(hosts, func(h hostRecord) bool { return h.ID != *r.HostId })
		if len(hosts) == 0 {
			return out, fail(404, "Unknown host")
		}
	}
	ids := make([]string, 0, len(hosts))
	for _, host := range hosts {
		ids = append(ids, host.ID)
	}
	if len(ids) == 0 {
		return out, nil
	}
	queues, err := resourceQueuesByHost(q, ids)
	if err != nil {
		return out, err
	}
	if r.HostId == nil && len(queues) == 0 {
		out.Unconfigured = new(true)
		return out, nil
	}
	observations, err := hostObservations(q)
	if err != nil {
		return out, err
	}
	byHost := make(map[string]hostObservation, len(observations))
	for _, observation := range observations {
		byHost[observation.ID] = observation
	}
	scope := func(project string) bool {
		if project == "" {
			project = "-"
		}
		return (len(r.ProjectIds) == 0 || slices.Contains(r.ProjectIds, project)) && !slices.Contains(r.ExcludeProjectIds, project)
	}
	now := time.Now()
	for _, host := range hosts {
		queue := queues[host.ID]
		if queue == nil && r.HostId == nil {
			continue
		}
		observation := byHost[host.ID]
		seen := q.app.effectiveHostSeen(host.ID, valueOr(observation.LastSeenAt))
		offline := seen <= 0 || float64(now.UnixMilli())-seen >= hostStaleMs || observation.PollError != nil
		label := deref(host.Name)
		if label == "" {
			label = host.ID
		}
		view := contract.HostResourceQueue{
			HostId: host.ID, Host: label, Mode: "disabled", Offline: offline,
			Requests: []contract.HostResourceRequest{}, Reservations: []contract.HostResourceReservation{},
		}
		if offline {
			view.Mode = "unknown"
		} else if queue != nil && queue.Enabled {
			view.Mode = "enabled"
		}
		if queue == nil && !offline {
			view.WaitingCount, view.OutsideCount, view.OutsideReservations = new(int64(0)), new(int64(0)), new(int64(0))
		}
		out.Hosts = append(out.Hosts, view)
	}
	runs, tasks, err := resourceQueueRows(q, out.Hosts, queues)
	if err != nil {
		return out, err
	}
	for i := range out.Hosts {
		view := &out.Hosts[i]
		if queue := queues[view.HostId]; queue != nil {
			if err := readResourceQueue(view, queue, runs, tasks, scope, now); err != nil {
				return out, err
			}
		}
	}
	return out, nil
}

// The operator-only journal is read in the same snapshot. Execution and task
// visibility are established after restoring the caller's row scope.
func resourceQueuesByHost(q *Request, hosts []string) (map[string]*phaseadmission.Queue, error) {
	return unscoped(q, func() (map[string]*phaseadmission.Queue, error) {
		rows, err := q.db().HeavyCommandQueuesForHosts(q.ctx(), hosts)
		if err != nil {
			return nil, err
		}
		byHost := make(map[string]*phaseadmission.Queue, len(hosts))
		for _, row := range rows {
			var queue phaseadmission.Queue
			if err := json.Unmarshal(row.State, &queue); err != nil {
				return nil, err
			}
			for _, host := range row.HostIds {
				byHost[host] = &queue
			}
		}
		return byHost, nil
	})
}

type resourceQueueRun struct {
	projectID string
	taskID    string
	err       error
}

func resourceQueueRows(q *Request, hosts []contract.HostResourceQueue, queues map[string]*phaseadmission.Queue) (map[string]resourceQueueRun, map[string]db.Task, error) {
	executionIDs := make(map[string]struct{})
	for _, view := range hosts {
		queue := queues[view.HostId]
		if queue == nil {
			continue
		}
		for _, entry := range queue.Entries {
			if _, participates := entry.Hosts[view.HostId]; !participates || entry.Execution == "" {
				continue
			}
			parked, held, releasedAt := resourceQueueEntryState(view.HostId, view.Offline, entry)
			if parked || held || !releasedAt.IsZero() {
				executionIDs[entry.Execution] = struct{}{}
			}
		}
	}
	if len(executionIDs) == 0 {
		return nil, nil, nil
	}
	// The journal read has restored the caller's RLS scope. Only rows read
	// under that scope can contribute details to the projection.
	executions, err := q.db().ExecutionsByID(q.ctx(), slices.Collect(maps.Keys(executionIDs)))
	if err != nil {
		return nil, nil, err
	}
	runs := make(map[string]resourceQueueRun, len(executions))
	taskIDs := make(map[string]struct{})
	for _, row := range executions {
		// Use the same routing fields and object validation as executionAs.
		// The queue only reads project and task IDs from the resulting object.
		fields, err := executionRawOf(row)
		if err != nil {
			// A newer visible release may make an older entry irrelevant.
			// Report decode errors only when the projection uses the row.
			runs[row.ID] = resourceQueueRun{err: err}
			continue
		}
		projectID := fields.text("projectId")
		if q.seriesProjects != nil && !slices.Contains(q.seriesProjects, projectID) {
			continue
		}
		taskID := fields.text("taskId")
		runs[row.ID] = resourceQueueRun{projectID: projectID, taskID: taskID}
		if taskID != "" {
			taskIDs[taskID] = struct{}{}
		}
	}
	if len(taskIDs) == 0 {
		return runs, nil, nil
	}
	rows, err := q.db().WaitingTasksByIDs(q.ctx(), slices.Collect(maps.Keys(taskIDs)))
	if err != nil {
		return nil, nil, err
	}
	tasks := make(map[string]db.Task, len(rows))
	for _, task := range rows {
		tasks[task.ID] = task
	}
	return runs, tasks, nil
}

func resourceQueueEntryState(host string, offline bool, entry phaseadmission.Entry) (parked, held bool, releasedAt time.Time) {
	prepared := entry.Responses[host].Result == phaseadmission.Prepared
	// Failed preparations can acknowledge cleanup too. Only a Prepared
	// response proves that this host had a reservation to release.
	if prepared && !offline {
		releasedAt = entry.ReleaseAt[host]
	}
	return entry.Parked(), prepared && !entry.Released[host] && entry.State != phaseadmission.Settled, releasedAt
}

func readResourceQueue(view *contract.HostResourceQueue, queue *phaseadmission.Queue, runs map[string]resourceQueueRun, tasks map[string]db.Task, inScope func(string) bool, now time.Time) error {
	host := view.HostId
	var waiting, outside, hiddenReservations int64
	var latestSample time.Time
	for _, entry := range queue.Entries {
		demand, participant := entry.Hosts[host]
		if !participant {
			continue
		}
		answer, reported := entry.Responses[host]
		if reported && (answer.Result == phaseadmission.Prepared || answer.Result == phaseadmission.Busy) &&
			!answer.ObservedAt.IsZero() && !answer.ObservedAt.After(now) &&
			(answer.ObservedAt.After(latestSample) || answer.ObservedAt.Equal(latestSample) && view.Sample != nil &&
				answer.Remaining < uint64(view.Sample.RemainingBytes)) {
			latestSample = answer.ObservedAt
			sample := contract.HostResourceQueueSample{RemainingBytes: int64(answer.Remaining), ObservedAt: latestSample.UnixMilli()}
			if !answer.FreshUntil.IsZero() {
				sample.FreshUntil = new(answer.FreshUntil.UnixMilli())
			}
			view.Sample = &sample
		}
		parked, held, releasedAt := resourceQueueEntryState(host, view.Offline, entry)
		newRelease := !releasedAt.IsZero() &&
			(view.ReleasedAt == nil || releasedAt.UnixMilli() > *view.ReleasedAt)
		if !parked && !held && !newRelease {
			continue
		}
		run, visible := runs[entry.Execution]
		if run.err != nil {
			return run.err
		}
		title := "Heavy command"
		var code *string
		if visible && run.taskID != "" {
			var task db.Task
			task, visible = tasks[run.taskID]
			title, code = task.Title, task.Code
		}
		if visible && !inScope(run.projectID) {
			continue
		}
		if parked {
			waiting++
		}
		if !visible {
			if parked {
				outside++
			}
			if held {
				hiddenReservations++
			}
			continue
		}
		if newRelease {
			view.ReleasedAt = new(releasedAt.UnixMilli())
		}
		id := entry.ID + "/" + strconv.FormatUint(entry.Generation, 10)
		if held {
			view.Reservations = append(view.Reservations, contract.HostResourceReservation{Id: id, TaskCode: code})
		}
		if parked {
			request := contract.HostResourceRequest{
				Id: id, RequestId: entry.ID, Generation: int64(entry.Generation),
				Title: title, TaskCode: code, Phase: string(entry.State), QueuedAt: entry.QueuedAt.UnixMilli(),
				EstimateUncertain: demand.Unknown,
			}
			if demand.Bytes != 0 {
				request.RequestedBytes = new(int64(demand.Bytes))
			}
			request.Reason, request.Condition = resourceWaitDetail(entry, answer)
			view.Requests = append(view.Requests, request)
		}
	}
	if !view.Offline {
		view.WaitingCount, view.OutsideCount, view.OutsideReservations = &waiting, &outside, &hiddenReservations
	}
	return nil
}

func resourceWaitDetail(entry phaseadmission.Entry, answer phaseadmission.HostResult) (*string, *string) {
	if entry.State == phaseadmission.Preparing {
		return new("Checking the requested bundle"), new("All participants confirm fresh reservations")
	}
	// A round stops on its first refusal. The blocker may be another host
	// in the same bundle, even when this host already prepared its share.
	if string(answer.Result) != entry.Reason && entry.Reason != "" {
		for _, response := range entry.Responses {
			if string(response.Result) == entry.Reason {
				answer = response
				break
			}
		}
	}
	if entry.State == phaseadmission.Aborting {
		reason := entry.Reason
		if answer.Condition != "" {
			reason = answer.Condition
		}
		return resourceQueueText(reason), new("All attempted participants confirm cleanup")
	}
	if entry.Reason == string(answer.Result) && answer.Condition != "" {
		switch answer.Condition {
		case phaseadmission.AwaitMemoryCondition:
			return new("Insufficient available memory"), new("Enough memory is available")
		case "await cleanup before using an uncertain estimate":
			return new("The estimate needs an exclusive reservation"), new("Existing reservations are released")
		case "await fresh host and work group sample", "await host and work group sample":
			return new("Host memory reading unavailable"), new("A fresh host and work group sample is available")
		case "await a proven upper bound for demand":
			return new("Requested memory is unconfirmed"), new("A proven upper bound is available")
		}
		return resourceQueueText(entry.Reason), resourceQueueText(answer.Condition)
	}
	return resourceQueueText(entry.Reason), nil
}

func resourceQueueText(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
