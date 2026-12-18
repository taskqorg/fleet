package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestQueuedTurnHonorsTaskPause(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, budget := range []int{1, 3} {
		t.Run(fmt.Sprintf("budget_%d", budget), func(t *testing.T) {
			pid := fmt.Sprintf("c02-pause-budget-%d", budget)
			hdr := e.ownerHeaders()
			var project projectWriteResult
			e.opInto(t, "project_create", doc{"requestId": pid, "id": pid, "content": doc{
				"settings": doc{"id": pid, "name": "C02 pause fixture", "contextFiles": []string{"rules.md"},
					"roles": doc{"worker": "coding-worker", "pm": "pm"}, "taskRunBudget": budget},
				"contextFiles": []doc{{"path": "rules.md", "text": "Invented queue pause fixture."}},
			}}, hdr, &project)
			var task contract.TaskDetail
			e.opInto(t, "task_create", doc{"requestId": pid + "-task", "projectId": pid, "title": "Pause queued turn", "expectedOutcome": "Verify the paused task fence."}, hdr, &task)
			var writer contract.SessionStartReply
			e.opInto(t, "session_start", doc{"projectId": pid, "taskId": task.Id, "requestId": pid + "-session", "profileId": "coding-worker", "text": "Prior worker."}, hdr, &writer)
			prior, _ := jsonText(writer.ExecutionId)
			if prior == "" {
				t.Fatal("fixture did not admit prior run")
			}
			const request = "queued-before-task-pause"
			const secondRequest = "next-queued-message"
			e.opInto(t, "message_send", doc{"sessionId": writer.SessionId, "requestId": request, "text": "Queued ordinary owner input."}, hdr, &doc{})
			if budget > 1 {
				e.opInto(t, "message_send", doc{"sessionId": writer.SessionId, "requestId": secondRequest,
					"text": "Second queued ordinary message."}, hdr, &doc{})
			}
			var paused contract.TaskDetail
			e.opInto(t, "task_update", doc{"taskId": task.Id, "action": "pause"}, hdr, &paused)
			if paused.State != "paused" {
				t.Fatalf("pause returned %q", paused.State)
			}
			lifecycleSQL(t, e, "UPDATE execution SET state='succeeded',ended_at=now() WHERE id=$1", prior)
			type snapshot struct {
				state, taskState, reason, next string
				updated                        time.Time
				runs                           int
			}
			read := func(request string) snapshot {
				t.Helper()
				var m snapshot
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.state,t.state::text,coalesce(q.payload->>'error',''),coalesce(q.execution_id,''),q.updated_at,
       (SELECT count(*) FROM execution r WHERE r.task_id=t.id AND r.kind='agent_run')
     FROM queued_message q JOIN task t ON t.id=q.task_id WHERE q.session_id=$1 AND q.request_id=$2`, writer.SessionId, request).
					Scan(&m.state, &m.taskState, &m.reason, &m.next, &m.updated, &m.runs); err != nil {
					t.Fatal(err)
				}
				return m
			}
			promote := func() {
				t.Helper()
				if err := e.appStore.Write(e.ctx, nil, []string{DISPATCH}, func(q *Request) error { return agentPromoteOnly(q, writer.SessionId) }); err != nil {
					t.Fatal(err)
				}
			}
			initial := read(request)
			if initial.state != "queued" || initial.taskState != "paused" || initial.runs != 1 {
				t.Fatalf("bad initial fixture: %+v", initial)
			}
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				sessions, err := q.db().DispPendingSessions(q.ctx())
				if err != nil {
					return err
				}
				for _, id := range sessions {
					if id == writer.SessionId {
						return fmt.Errorf("paused conversation appeared in dispatch sweep")
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			promote()
			promote()
			if got := read(request); got != initial {
				t.Fatalf("paused queue row changed: before=%+v after=%+v", initial, got)
			}

			e.opInto(t, "task_update", doc{"taskId": task.Id, "action": "resume"}, hdr, &doc{})
			promote()
			first := read(request)
			if budget == 1 {
				if first.state != "queued" || first.next != "" || first.runs != 1 ||
					!strings.Contains(first.reason, "run budget reached") || !first.updated.After(initial.updated) {
					t.Fatalf("first budget refusal failed to record its reason: before=%+v after=%+v", initial, first)
				}
				promote()
				if second := read(request); second != first {
					t.Fatalf("same budget refusal rewrote the row: first=%+v second=%+v", first, second)
				}
				return
			}
			if first.state != "started" || first.next == "" || first.runs != 2 || read(secondRequest).state != "queued" {
				t.Fatalf("resume did not admit only the oldest queued message: first=%+v second=%+v", first, read(secondRequest))
			}
			host := "c02-paused-start"
			hostHeaders := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
			placeFixture := func() dispatchStartCommand {
				t.Helper()
				var command dispatchStartCommand
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					run, err := executionGetAs[dispatchExecution](q, first.next)
					if err != nil {
						return err
					}
					command, err = e.app.startCommand(q, &run, host, nil)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return command
			}
			command := placeFixture()
			pollStart := func() bool {
				t.Helper()
				code, body := e.callJSON(t, "POST", contract.RoutePoll.Path+"?wait=1ms", contract.PollRequest{
					HostId: host, Platform: contract.PlatformLinux, Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
					Load: testPlacementLoad(),
				}, hostHeaders)
				var poll contract.PollReply
				if err := json.Unmarshal(jsonBytes(body), &poll); err != nil || code != http.StatusOK {
					t.Fatalf("host poll failed: HTTP %d, %v", code, err)
				}
				for _, cmd := range poll.Commands {
					if cmd.Start != nil && cmd.Start.ExecutionId == first.next {
						if cmd.Start.Id != command.ID {
							t.Fatalf("new command for the same turn: %s, want %s", cmd.Start.Id, command.ID)
						}
						return true
					}
				}
				return false
			}
			// Keep the actual Pause transaction open while first handout polls.
			locked, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			go func() {
				finished <- e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
					if _, err := taskTransition(q, task.Id, "pause", ""); err != nil {
						return err
					}
					close(locked)
					<-release
					return nil
				})
			}()
			select {
			case <-locked:
			case err := <-finished:
				t.Fatalf("pause transaction failed: %v", err)
			}
			handed := func() bool {
				defer close(release)
				return pollStart()
			}()
			if err := <-finished; err != nil {
				t.Fatal(err)
			}
			if handed || pollStart() {
				t.Fatal("host received the first start while pause was pending or committed")
			}
			var stillUnhanded bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT handed_out IS FALSE FROM command WHERE id=$1", command.ID).
				Scan(&stillUnhanded); err != nil || !stillUnhanded {
				t.Fatalf("withheld command was recorded as handed out: %v", err)
			}

			e.opInto(t, "task_update", doc{"taskId": task.Id, "action": "resume"}, hdr, &doc{})
			if pollStart() {
				t.Fatal("resume exposed the old placement before dispatch could take it back")
			}
			oldCommand := command.ID
			if err := e.app.dispatchRun(e.ctx, ""); err != nil {
				t.Fatal(err)
			}
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(
			  (SELECT id FROM command WHERE execution_id=$1 AND kind='start' AND status='pending'), '')`, first.next).Scan(&command.ID); err != nil {
				t.Fatal(err)
			}
			if command.ID == "" {
				command = placeFixture()
			}
			if command.ID == oldCommand || !pollStart() {
				t.Fatal("resume did not hand out the new placement of the same execution")
			}
			// An already handed-out start belongs to active work and keeps its receipt path on a later pause.
			e.opInto(t, "task_update", doc{"taskId": task.Id, "action": "pause"}, hdr, &doc{})
			if !pollStart() {
				t.Fatal("pause withheld an already handed-out ordinary start replay")
			}
			replayLaunchReceipt(t, e, hostHeaders, host, command.ID, first.next, contract.ReceiptStatusStarted, "")
			var running bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state='running' AND observation='confirmed' FROM execution WHERE id=$1", first.next).
				Scan(&running); err != nil || !running {
				t.Fatalf("active start receipt changed at pause: %v", err)
			}
			promote()
			if later := read(secondRequest); later.state != "queued" || later.runs != 2 {
				t.Fatalf("next message overtook active work: %+v", later)
			}
			lifecycleSQL(t, e, "UPDATE execution SET state='succeeded',ended_at=now() WHERE id=$1", first.next)
			e.opInto(t, "task_update", doc{"taskId": task.Id, "action": "resume"}, hdr, &doc{})
			promote()
			if later := read(secondRequest); later.state != "started" || later.runs != 3 || later.next == first.next {
				t.Fatalf("next FIFO message did not continue after resume: %+v", later)
			}
		})
	}
}

func TestPausedUnhandedStartReleasesHostAndRestartsDeadline(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	const host, project, account = "c02-one-slot", "c02-dedicated", "c02-sole-account"
	hostHeader := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	owner := e.ownerHeaders()
	e.opInto(t, "hosts_update", doc{"id": host, "maxConcurrent": 1}, owner, new(doc))
	e.opInto(t, "project_create", doc{"requestId": project, "id": project, "content": doc{
		"settings": doc{"id": project, "name": "Pause releases sole slot", "roles": doc{"worker": "coding-worker"},
			"subscriptions": []string{account}, "contextFiles": []string{"rules.md"}, "taskRunBudget": 1},
		"contextFiles": []doc{{"path": "rules.md", "text": "Local C02 fixture."}},
	}}, owner, new(projectWriteResult))
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ($1,$1,'codex',$2,'all',$3)`, account, testOwnerEmail,
		jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": "fixture-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"}}}}))
	poll := func() map[string]string {
		t.Helper()
		code, body := e.callJSON(t, "POST", contract.RoutePoll.Path+"?wait=1ms", contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
			Load: &contract.HostLoad{Cpus: ptr(int64(24)), Load1: ptr(0.0), MemTotal: ptr(30.0 * (1 << 30)),
				MemFree: ptr(15.0 * (1 << 30)), MemSampleAt: ptr(nowMs())},
		}, hostHeader)
		var reply contract.PollReply
		if err := json.Unmarshal(jsonBytes(body), &reply); err != nil || code != http.StatusOK {
			t.Fatalf("host poll: HTTP %d, %v", code, err)
		}
		starts := map[string]string{}
		for _, cmd := range reply.Commands {
			if cmd.Start != nil {
				starts[cmd.Start.ExecutionId] = cmd.Start.Id
			}
		}
		return starts
	}
	const peak = int64(8 << 30)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,host_id,ended_at,data)
	  VALUES ('c02-measured','agent_run','succeeded',$1,$2,now(),'{}')`, project, host)
	lifecycleSQL(t, e, `INSERT INTO execution_totals(execution_id,project_id,peak_memory_bytes,memory_near_peak_ms,memory_sample_at)
	  VALUES ('c02-measured',$1,$2,180000,now())
	  ON CONFLICT (execution_id) DO UPDATE SET peak_memory_bytes=excluded.peak_memory_bytes,
	    memory_near_peak_ms=excluded.memory_near_peak_ms,memory_sample_at=excluded.memory_sample_at`, project, peak)
	poll()
	start := func(title string) (string, string) {
		t.Helper()
		var task contract.TaskDetail
		e.opInto(t, "task_create", doc{"requestId": title, "projectId": project, "title": title, "expectedOutcome": title}, owner, &task)
		var session contract.SessionStartReply
		e.opInto(t, "session_start", doc{"requestId": title + "-run", "projectId": project, "taskId": task.Id,
			"profileId": "coding-worker", "text": title}, owner, &session)
		id, _ := jsonText(session.ExecutionId)
		if id == "" {
			t.Fatalf("did not admit %s", title)
		}
		return task.Id, id
	}
	dispatch := func() {
		t.Helper()
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	type placement struct {
		host, account, state string
		at                   int64
	}
	read := func(id string) placement {
		t.Helper()
		var p placement
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(host_id,''),coalesce(account_id,''),state::text,
		  coalesce((data->>'handoffPlacedAt')::bigint,0) FROM execution WHERE id=$1`, id).
			Scan(&p.host, &p.account, &p.state, &p.at); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a, arun := start("C02 task A")
	_, brun := start("C02 task B")
	dispatch()
	if gotA, gotB := read(arun), read(brun); gotA.host != host || gotB.host != "" {
		t.Fatalf("single-slot precondition: A=%+v B=%+v", gotA, gotB)
	}
	var oldCommand string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT id FROM command WHERE execution_id=$1 AND status='pending' AND kind='start'", arun).
		Scan(&oldCommand); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	old := now.Add(-2 * executionHandoffLimit)
	lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_set(data,'{handoffPlacedAt}',to_jsonb($2::bigint)) WHERE id=$1`, arun, old.UnixMilli())
	var oldSignal db.TaskStallSignalsRow
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		rows, err := q.db().TaskStallSignals(q.ctx(), taskStallSignalParams(now, &a))
		if err == nil && len(rows) == 1 {
			oldSignal = rows[0]
		}
		return err
	}); err != nil || oldSignal.StallKind != handoffStall {
		t.Fatalf("missing pre-pause watchdog signal: %+v %v", oldSignal, err)
	}

	e.opInto(t, "task_update", doc{"taskId": a, "action": "pause"}, owner, new(doc))
	dispatch()
	if gotA, gotB := read(arun), read(brun); gotA != (placement{state: "preparing"}) || gotB.host != host {
		t.Fatalf("paused placement retained host/account or denied B: A=%+v B=%+v", gotA, gotB)
	}
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		rows, err := q.db().DispAssignedMemoryRuns(q.ctx(), []string{project})
		if err != nil {
			return err
		}
		if len(rows) != 1 || rows[0].HostID != host || rows[0].StartedAt != nil {
			return fmt.Errorf("expected only B's pending memory reservation, got %+v", rows)
		}
		memory := new(placementMemory)
		if err := memory.load(q); err != nil {
			return err
		}
		assigned, candidate := memory.reserved(host, nowMs(), project)
		if assigned != float64(peak) || candidate != float64(peak) {
			return fmt.Errorf("single measured reservation: assigned=%.0f candidate=%.0f want=%d", assigned, candidate, peak)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	commands := poll()
	bCommand := commands[brun]
	if commands[arun] != "" || bCommand == "" {
		t.Fatalf("paused A withheld independent B or remained eligible: %v", commands)
	}
	replayLaunchReceipt(t, e, hostHeader, host, bCommand, brun, contract.ReceiptStatusStarted, "")
	e.opInto(t, "task_update", doc{"taskId": a, "action": "resume"}, owner, new(doc))
	dispatch()
	if got := read(arun); got.host != "" || got.state != "preparing" {
		t.Fatalf("A bypassed the occupied slot: %+v", got)
	}
	if err := auditWorkStalls(e.ctx, e.app, now); err != nil {
		t.Fatal(err)
	}
	replayLaunchReceipt(t, e, hostHeader, host, bCommand, brun, contract.ReceiptStatusCompleted, "")
	dispatch()
	if got := read(arun); got.host != host || got.at <= old.UnixMilli() || got.state != "preparing" {
		t.Fatalf("A did not receive a fresh placement: %+v", got)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		_, _, err := settleHandoffExpiry(q, oldSignal, now)
		return err
	}); !errors.Is(err, errHandoffPlacementChanged) {
		t.Fatalf("captured stale watchdog signal was not invalidated: %v", err)
	}
	if err := auditWorkStalls(e.ctx, e.app, now); err != nil {
		t.Fatal(err)
	}
	newCommand := poll()[arun]
	if newCommand == "" || newCommand == oldCommand {
		t.Fatalf("old watchdog clock stopped the same admitted execution or it reused the old command: %s", newCommand)
	}
	replayLaunchReceipt(t, e, hostHeader, host, newCommand, arun, contract.ReceiptStatusStarted, "")
	var runs int
	var oldStopped bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE task_id=$1 AND kind='agent_run'),
	  (SELECT status='stopped' AND handed_out IS FALSE FROM command WHERE id=$2)`, a, oldCommand).Scan(&runs, &oldStopped); err != nil || runs != 1 || !oldStopped || read(arun).state != "running" {
		t.Fatalf("A admission or command history changed: runs=%d stopped=%v err=%v", runs, oldStopped, err)
	}
}
