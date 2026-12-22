package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// replanEscalatedWithQuestion seeds an escalated review replan whose decision question is open, as
// reviewReplanEscalate leaves it (T-FLT-1141).
func replanEscalatedWithQuestion(t *testing.T, e *testCoordEnv, title string) (taskID, questionID string) {
	t.Helper()
	taskID, _, _ = seedWriterTask(t, e, title, "Keep every line.")
	lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason=$2 WHERE id=$1`, taskID, awaitingReviewReplan)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		if err := problemRaise(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet",
			Text: "Review replan", Data: reviewReplan{TaskID: taskID, Escalated: true}}); err != nil {
			return err
		}
		p, _, err := reviewReplanLoad(q, taskID)
		if err != nil {
			return err
		}
		rc := &reviewConvergenceData{ReplanProblemID: p.ID}
		reply, err := createProblemDecision(q, p, questionAsk{
			Kind: "operator_decision", ProjectID: "fleet", TaskID: taskID, Text: "Review not converging",
			Options: jsonBytes(reviewConvergenceOptions(*rc)), AskedBy: ptr("fleet"), DirectToOwner: true,
			AddressedTo: optStr(ownerEmail(q)), Data: jsonBytes(questionData{ReviewConvergence: rc}),
		}, ownerEmail(q))
		questionID = reply.QuestionId
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return taskID, questionID
}

func replanTaskWait(t *testing.T, e *testCoordEnv, taskID string) (wait string, problemClosed bool) {
	t.Helper()
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(t.wait_reason,''), p.closed_at IS NOT NULL
		FROM task t JOIN problem p ON p.cause='review-nonconvergent:'||t.id WHERE t.id=$1`, taskID).Scan(&wait, &problemClosed); err != nil {
		t.Fatal(err)
	}
	return wait, problemClosed
}

func TestReviewReplanWithdrawnQuestionEndsTheWait(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	h := e.ownerHeaders()

	if !slices.Contains(reviewConvergenceOptions(reviewConvergenceData{ReplanProblemID: "p"}), reviewReplanFinishOutside) {
		t.Fatal("the non-convergence question does not offer finishing outside Fleet")
	}

	// The replay of the eight real problems of 2026-12-16: each stays in review replan with a withdrawn question.
	var tasks []string
	for i := range 8 {
		id, qid := replanEscalatedWithQuestion(t, e, "Stalled replan "+string(rune('A'+i)))
		tasks = append(tasks, id)
		if i == 0 {
			var stalls struct{ Stalls []struct{ TaskId string } }
			e.opInto(t, "work_stalls_view", doc{}, h, &stalls)
			if len(stalls.Stalls) != 0 {
				t.Fatalf("an escalated replan with an open question is not a stall: %+v", stalls)
			}
		}
		if i == 1 {
			// An unrelated unresolved dependency must not keep the escalation alive.
			blocker, _, _ := seedWriterTask(t, e, "Unrelated blocker", "x")
			lifecycleSQL(t, e, `INSERT INTO task_dependency(task_id, depends_on_task_id, kind) VALUES ($1,$2,'blocks')`, id, blocker)
		}
		if i == 2 {
			lifecycleSQL(t, e, `UPDATE task SET state='paused', pause_reason='operator', state_before_pause='waiting' WHERE id=$1`, id)
		}
		if i == 3 {
			// The direct state change MASTER made on 2026-12-16.
			lifecycleSQL(t, e, `UPDATE question SET state='withdrawn' WHERE id=$1`, qid)
			continue
		}
		// The public withdrawal op, not SQL.
		code, body := e.callJSON(t, "POST", "/api/ops/questions_withdraw", doc{"ids": []string{qid}, "reason": "options are wrong"}, h)
		if code != 200 {
			t.Fatalf("questions_withdraw: %d %v", code, body)
		}
	}
	var stalls struct {
		Stalls []struct{ TaskId, Kind string }
	}
	e.opInto(t, "work_stalls_view", doc{}, h, &stalls)
	listed := map[string]bool{}
	for _, s := range stalls.Stalls {
		listed[s.TaskId] = s.Kind == "review_replan"
	}
	for _, id := range tasks {
		if !listed[id] {
			t.Fatalf("work_stalls_view omits task %s whose escalated problem has no open question: %+v", id, stalls)
		}
	}

	// One sweep wakes them; one wake pass ends each wait with a named owner. A paused task stays paused: the
	// operator resumes it, and the stall view still lists it.
	if err := auditWorkStalls(e.ctx, e.app, time.Now()); err != nil {
		t.Fatal(err)
	}
	for i, id := range tasks {
		if i == 2 {
			// Paused: the pause stays, the named owner is kept.
			runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
			var state, wait string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce(wait_reason,'') FROM task WHERE id=$1`, id).Scan(&state, &wait); err != nil ||
				state != "paused" || !strings.HasPrefix(wait, finishingOutsideFleet) {
				t.Fatalf("paused task: state %q wait %q %v", state, wait, err)
			}
			continue
		}
		runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error { return wakeTask(q, id) }); err != nil {
			t.Fatal(err)
		}
		runLifecycleWake(t, e, "task:"+id, time.Now().Add(2*time.Second)) // a later wake leaves the named owner in place
		wait, closed := replanTaskWait(t, e, id)
		if !strings.HasPrefix(wait, finishingOutsideFleet) || !strings.Contains(wait, testOwnerEmail) || !closed {
			t.Fatalf("task %s still waits: %q closed=%v", id, wait, closed)
		}
	}
	e.opInto(t, "work_stalls_view", doc{}, h, &stalls)
	for _, s := range stalls.Stalls {
		if s.Kind == "review_replan" {
			t.Fatalf("a resolved replan is still listed: %+v", s)
		}
	}
}

func TestReviewReplanFinishOutsideAnswer(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, qid := replanEscalatedWithQuestion(t, e, "Keep whole")
	code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{"questionId": qid, "answer": reviewReplanFinishOutside}, e.ownerHeaders())
	if code != 200 {
		t.Fatalf("answer: %d %v", code, body)
	}
	wait, closed := replanTaskWait(t, e, taskID)
	if !strings.HasPrefix(wait, finishingOutsideFleet) || !strings.Contains(wait, testOwnerEmail) || !closed {
		t.Fatalf("finish-outside answer left %q closed=%v", wait, closed)
	}
}

func TestFinishingOutsideSurvivesPauseAndResume(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, qid := replanEscalatedWithQuestion(t, e, "Pause and resume")
	code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{"questionId": qid, "answer": reviewReplanFinishOutside}, e.ownerHeaders())
	if code != 200 {
		t.Fatalf("answer: %d %v", code, body)
	}
	for _, trigger := range []string{"pause", "resume"} {
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			_, err := taskTransition(q, taskID, trigger, "")
			return err
		}); err != nil {
			t.Fatalf("%s: %v", trigger, err)
		}
	}
	if wait, _ := replanTaskWait(t, e, taskID); !strings.HasPrefix(wait, finishingOutsideFleet) {
		t.Fatalf("pause and resume erased the named owner: %q", wait)
	}
}

func TestReviewReplanCancelledTaskEndsTheEscalation(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, _ := replanEscalatedWithQuestion(t, e, "Cancelled while escalated")
	if code, body := e.callJSON(t, "POST", "/api/ops/task_cancel", doc{"taskId": taskID}, e.ownerHeaders()); code != 200 {
		t.Fatalf("task_cancel: %d %v", code, body)
	}
	if err := auditWorkStalls(e.ctx, e.app, time.Now()); err != nil {
		t.Fatal(err)
	}
	var closed bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT closed_at IS NOT NULL FROM problem WHERE cause='review-nonconvergent:'||$1`, taskID).Scan(&closed); err != nil || !closed {
		t.Fatalf("a cancelled task kept its escalated replan Problem: %v %v", closed, err)
	}
}

func TestFinishingOutsideAcceptsResultAndRelease(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, qid := replanEscalatedWithQuestion(t, e, "Finish outside, then submit")
	if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{"questionId": qid, "answer": reviewReplanFinishOutside}, e.ownerHeaders()); code != 200 {
		t.Fatalf("answer: %d %v", code, body)
	}
	var t0 db.Task
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) { t0, err = taskLoad(q, taskID); return err }); err != nil || !taskCanReviewResult(t0) {
		t.Fatalf("a task finishing outside Fleet must accept its result: %v", err)
	}
}

// A finished task is never a stall (T-FLT-1130, T-FLT-1132 showed review_replan stalls while Done).
func TestWorkStallsViewOmitsFinishedTasks(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	h := e.ownerHeaders()
	live, _ := replanEscalatedWithQuestion(t, e, "Open replan")
	done, _ := replanEscalatedWithQuestion(t, e, "Finished replan")
	for _, id := range []string{live, done} {
		lifecycleSQL(t, e, `UPDATE question SET state='withdrawn' WHERE task_id=$1`, id)
	}
	lifecycleSQL(t, e, `UPDATE task SET state='completed', wait_reason=NULL WHERE id=$1`, done)
	var stalls struct {
		Stalls []struct{ TaskId, Kind, Cause string }
	}
	e.opInto(t, "work_stalls_view", doc{}, h, &stalls)
	if len(stalls.Stalls) != 1 || stalls.Stalls[0].TaskId != live || stalls.Stalls[0].Cause != "review_replan" {
		t.Fatalf("want only the open task as review_replan: %+v", stalls)
	}
}

func TestWorkStallCause(t *testing.T) {
	for _, c := range []struct {
		kind, observation, host, wait, want string
		placed, refused, capacity, defect   bool
	}{
		{"preparing", "preparing", "", "placement", "start_refused", true, true, false, false}, {"preparing", "preparing", "", "placement", "start_pending", false, false, false, false},
		// Full or busy hosts, spent quota, a pause or an update drain are a fleet at its limit: a wait for capacity, never a
		// refusal (OR-56). Without a host fault recorded, a start placement ran for is not refused either.
		{"preparing", "preparing", "", "placement", "start_capacity", true, false, true, false}, {"preparing", "preparing", "", "placement", "start_capacity", true, true, true, false},
		{"preparing", "preparing", "", "placement", "start_capacity", true, false, false, false},
		{"preparing", "preparing", "mac", "placement", "start_handout", true, true, true, false},
		{"preparing", "preparing", "mac", "placement", "start_handout", true, false, false, false},
		// A gate before placement is named for what it waits on, never a host refusal, even with an appended refusal text.
		{"preparing", "preparing", "", "permission", "start_permission", true, true, true, false}, {"preparing", "preparing", "", "auth", "start_access", true, true, false, false},
		{"waiting", "waiting", "mac", "", "run_waiting", false, false, false, false}, {"host_offline", "host_offline", "mac", "", "host_offline", false, false, false, false},
		{"idle", "", "", "", "idle", false, false, false, false}, {"delivery_proof", "", "", "", "delivery_proof", false, false, false, false}, {"made_up", "", "", "", "other", false, false, false, false},
		// A placement defect is a fault even when no host is named (no route at all): refused, never a prerequisite or
		// capacity wait (T-FLT-1233 review 3 finding 2). A host taking the start still hands it out.
		{"preparing", "preparing", "", "placement", "start_refused", false, false, false, true},
		{"preparing", "preparing", "", "placement", "start_refused", true, false, true, true},
		{"preparing", "preparing", "mac", "placement", "start_handout", true, false, false, true},
	} {
		if got := workStallCause(c.kind, c.observation, c.host, c.wait, c.placed, c.refused, c.capacity, c.defect); got != c.want {
			t.Errorf("%+v: got %s", c, got)
		}
	}
}

// work_stalls_view: a start that no host can take (a hostless placement defect, no host refusals recorded) is a fault,
// red "Starts refused" with its cause, never an amber prerequisite wait (T-FLT-1233 review 3 finding 2).
func TestWorkStallsViewHostlessPlacementDefectIsRefused(t *testing.T) {
	e := openTestCoordinator(t, false)
	created := time.Now().Add(-time.Hour).UnixMilli()
	const detail = "No host can run this task: no executor offers the required harness"
	for _, c := range []struct {
		id     string
		defect bool
		want   string
	}{{"hostless-defect", true, "start_refused"}, {"hostless-gate", false, "start_pending"}} {
		lifecycleSQL(t, e, `INSERT INTO task(id, title, state) VALUES ($1, $1, 'in_progress')`, c.id)
		data := map[string]any{"createdAt": created, "waitReason": "placement", "waitDetail": detail}
		if c.defect {
			data["placementDefect"] = true
		}
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, task_id, wait_reason, data)
			VALUES ($1||'-run', 'agent_run', 'preparing', $1, 'placement', $2::jsonb)`, c.id, jsonBytes(data))
	}
	var stalls struct {
		Stalls []struct{ TaskId, Cause, Reason string }
	}
	e.opInto(t, "work_stalls_view", doc{}, e.ownerHeaders(), &stalls)
	got := map[string]string{}
	for _, s := range stalls.Stalls {
		got[s.TaskId] = s.Cause
		if s.TaskId == "hostless-defect" && !strings.Contains(s.Reason, detail) {
			t.Errorf("the refused start lost its cause: %q", s.Reason)
		}
	}
	if got["hostless-defect"] != "start_refused" || got["hostless-gate"] != "start_pending" {
		t.Fatalf("a hostless placement defect is refused, a gate before placement waits: %v", got)
	}
}

// A gate written after a placement pass, or a pause, leaves no stale refusal behind: the gated start is no refused start
// and the paused task's run neither marks a host "refuses starts" (T-FLT-1233 review 5 finding 1).
func TestStaleStartRefusalsAfterGateOrPause(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	now := time.Now().UTC()
	lifecycleSQL(t, e, `INSERT INTO host (id, host_id, state, payload, updated_at) VALUES ('disk-host', 'disk-host', 'active', '{}', $1)`, now)
	lifecycleSQL(t, e, `INSERT INTO host_observation (id, last_seen_at, payload) VALUES ('disk-host', $1, '{"platform":"linux"}')`, now)
	data := map[string]any{"createdAt": now.Add(-time.Hour).UnixMilli(), "waitReason": "placement", "waitDetail": "No host can take the run",
		"placementDefect": true, "dispatchHostRefusals": map[string]string{"disk-host": "disk-host is overloaded (free disk 12.0 GB (0.6%))"}}
	for _, id := range []string{"gated", "paused"} {
		lifecycleSQL(t, e, `INSERT INTO task(id, title, state) VALUES ($1, $1, 'in_progress')`, id)
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, task_id, wait_reason, data)
			VALUES ($1||'-run', 'agent_run', 'preparing', $1, 'placement', $2::jsonb)`, id, jsonBytes(data))
	}
	// The gate: a dependency wait written outside placement.
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{ID: "gated-run", WaitReason: ptr("dependency"), WaitDetail: ptr("Waits for T-1")})
	}); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE task SET state='paused' WHERE id='paused'`)
	var stalls struct {
		Stalls []struct{ TaskId, Cause string }
	}
	e.opInto(t, "work_stalls_view", doc{}, h, &stalls)
	for _, s := range stalls.Stalls {
		if s.TaskId == "gated" && s.Cause == "start_refused" {
			t.Fatalf("a gate after placement read as a refused start: %+v", stalls)
		}
		if s.TaskId == "paused" {
			t.Fatalf("a paused task is no stall: %+v", stalls)
		}
	}
	var reply contract.HostsListReply
	e.opInto(t, "hosts_list", map[string]any{}, h, &reply)
	for _, host := range reply.Hosts {
		for _, p := range host.Problems {
			if p.Kind == "refuses_starts" {
				t.Fatalf("stale refusals marked %s as refusing starts", host.Id)
			}
		}
	}
}

func TestRefusingHosts(t *testing.T) {
	a := map[string]string{"mac": "Overloaded: load 13", "windows": "Overloaded: disk", "pds": "no Claude"}
	b := map[string]string{"mac": "Overloaded: load 13", "windows": "Overloaded: disk"}
	got := refusingHosts([]map[string]string{a, b})
	if len(got) != 2 || got["mac"] != "Overloaded: load 13" || got["windows"] != "Overloaded: disk" {
		t.Fatalf("hosts listed in every wait: %v", got)
	}
	// A start with no host list (gated before placement) is not refused by a named host.
	if got := refusingHosts([]map[string]string{a, nil}); len(got) != 0 {
		t.Fatalf("a start without a host list clears the state: %v", got)
	}
	if got := refusingHosts(nil); len(got) != 0 {
		t.Fatalf("no waiting start, no refusing host: %v", got)
	}
	// The sole eligible host refusing the only start is recorded even when the summary names it (no appendix).
	one := hostRefusalMap([]*candidate{{Host: "mac", Skipped: "mac is overloaded (free disk 12.0 GB (0.6%))", Cause: "host:mac:overloaded"}})
	if got := refusingHosts([]map[string]string{one}); got["mac"] == "" {
		t.Fatalf("summary-only refusal lost: %v", got)
	}
}

// A host that is full, at its limit, out of quota or budget, or paused works as intended: placement skips it, but it
// never refuses starts (T-FLT-1233 review: a saturated fleet read red "Refuses starts"). Only host faults are recorded.
func TestHostRefusalMapSkipsCapacity(t *testing.T) {
	got := hostRefusalMap([]*candidate{
		{Host: "mac", Skipped: "mac is at concurrency limit (8/8 active)", Cause: "host:mac:concurrency"},
		{Host: "pds", Skipped: "Subscription fleet-primary quota: resets 15:10", Cause: "subscription:s1:limit"},
		{Host: "pds", Skipped: "Budget reached", Cause: "budget:b1:reached"},
		{Host: "win", Skipped: "win is Paused", Cause: "host:win:paused"},
		{Host: "upd", Skipped: "upd is updating to v2", Cause: "host:upd:updating"},
		// A host busy with its own runs (CPU load, memory reserved for them, a stale reading at its limit) is not at fault.
		{Host: "cpu", Skipped: "cpu is overloaded (load 13.20 on 12 cores)", Cause: "host:cpu:overloaded"},
		{Host: "ram", Skipped: "ram is overloaded (free memory 9.00 GiB minus 6.00 GiB reserved for assigned runs and 2.00 GiB for this run leaves 1.00 GiB, below the 3.20 GiB free-memory floor)", Cause: "host:ram:overloaded"},
		{Host: "old", Skipped: "old observation is stale and its concurrency limit is reached (4/4 active)", Cause: "host:old:overloaded"},
		{Host: "lin", Skipped: "lin is overloaded (free disk 12.0 GB (0.6%))", Cause: "host:lin:overloaded"},
		{Host: "lin", Skipped: "lin is at concurrency limit (4/4 active)", Cause: "host:lin:concurrency"},
		{Host: "off", Skipped: "off is offline", Cause: "host:off:offline"},
		// A host not eligible for this run (an intended setting), a readiness verification or a sandbox measurement in
		// progress is no fault either; an unreported memory reading and a missing tool are.
		{Host: "mac", Skipped: "Fleet Design requires a Linux executor", Cause: "host:mac:design-platform"},
		{Host: "mac", Skipped: "mac has no checkout path", Cause: "host:mac:path-missing"},
		{Host: "ver", Skipped: "Waiting for project readiness verification on ver", Cause: "host:ver:preparation"},
		{Host: "ag", Skipped: "sandbox write: measuring since 10:00", Cause: antigravitySandboxMeasuringCause("ag")},
		{Host: "mem", Skipped: "mem cannot check memory reservations (free memory is unknown)", Cause: "host:mem:overloaded"},
	})
	if len(got) != 3 || got["lin"] != "lin is overloaded (free disk 12.0 GB (0.6%))" || got["off"] != "off is offline" || got["mem"] == "" {
		t.Fatalf("only host faults (low disk, offline) are refusals, without capacity skips: %v", got)
	}
	if got := hostRefusalMap([]*candidate{{Host: "mac", Skipped: "mac is at concurrency limit (8/8 active)", Cause: "host:mac:concurrency"}}); got != nil {
		t.Fatalf("a full host records no refusal: %v", got)
	}
}

// hosts_list: a polling host that is full while a start waits stays without "refuses starts"; a host that refused the
// same start for low disk has it (T-FLT-1233 review finding 1).
func TestHostsListFullHostDoesNotRefuseStarts(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	now := time.Now().UTC()
	for _, id := range []string{"full-host", "disk-host"} {
		lifecycleSQL(t, e, `INSERT INTO host (id, host_id, state, payload, updated_at) VALUES ($1, $1, 'active', '{}', $2)`, id, now)
		lifecycleSQL(t, e, `INSERT INTO host_observation (id, last_seen_at, payload) VALUES ($1, $2, '{"platform":"linux"}')`, id, now)
	}
	refused := hostRefusalMap([]*candidate{
		{Host: "full-host", Skipped: "full-host is at concurrency limit (8/8 active)", Cause: "host:full-host:concurrency"},
		{Host: "disk-host", Skipped: "disk-host is overloaded (free disk 12.0 GB (0.6%))", Cause: "host:disk-host:overloaded"},
	})
	lifecycleSQL(t, e, `INSERT INTO task(id, title, state) VALUES ('full-wait', 'full-wait', 'in_progress')`)
	lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, task_id, wait_reason, data)
		VALUES ('full-wait-run', 'agent_run', 'preparing', 'full-wait', 'placement', jsonb_build_object('dispatchHostRefusals', $1::jsonb))`, jsonBytes(refused))
	var reply contract.HostsListReply
	e.opInto(t, "hosts_list", map[string]any{}, h, &reply)
	refuses := map[string]bool{}
	for _, host := range reply.Hosts {
		for _, p := range host.Problems {
			if p.Kind == "refuses_starts" {
				refuses[host.Id] = true
			}
		}
	}
	if refuses["full-host"] || !refuses["disk-host"] {
		t.Fatalf("a full host never refuses starts, a low-disk host does: %v", refuses)
	}
}

// Starts without a host, read by work_stalls_view: a refusal the summary alone names (no appendix, no placement code) is
// still "start_refused" once dispatch recorded the refusing hosts; a permission gate is its own cause; a start with
// neither waits for a prerequisite (T-FLT-1233 review: summary-only refusals, gated waits).
func TestWorkStallsViewStartCauses(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	since := nowMs() - time.Hour.Milliseconds()
	cases := []struct{ id, wait, data, want string }{
		{"cause-summary", "placement", `{"waitDetail":"mac is overloaded (free disk 12.0 GB (0.6%))","dispatchHostRefusals":{"mac":"mac is overloaded (free disk 12.0 GB (0.6%))"}}`, "start_refused"},
		// Busy hosts (memory reserved for their runs) and a paused host record no fault: capacity, not refusal.
		{"cause-busy", "placement", `{"waitDetail":"Eligible hosts are overloaded","dispatchPlacementWait":{"code":"host_overloaded","detail":"Eligible hosts are overloaded"}}`, "start_capacity"},
		{"cause-paused", "placement", `{"waitDetail":"Eligible hosts are paused","dispatchPlacementWait":{"code":"host_paused","detail":"Eligible hosts are paused"}}`, "start_capacity"},
		// Full hosts and spent quota: the fleet works at its limit, the start waits for capacity (OR-56).
		{"cause-full", "placement", `{"waitDetail":"Eligible hosts are full","dispatchPlacementWait":{"code":"host_concurrency","detail":"Eligible hosts are full"}}`, "start_capacity"},
		{"cause-quota", "placement", `{"waitDetail":"Waiting for quota availability","dispatchQuotaWait":{"harness":"claude","resetAt":4102444800000,"detail":"Waiting for quota availability"}}`, "start_capacity"},
		{"cause-permission", "permission", `{"waitDetail":"Waiting for forge merge permission check on mac"}`, "start_permission"},
		{"cause-gated", "placement", `{"waitDetail":"Waiting for a coordinator that can prepare checkout origin verification"}`, "start_pending"},
	}
	for _, c := range cases {
		lifecycleSQL(t, e, `INSERT INTO task(id, title, state) VALUES ($1, $1, 'in_progress')`, c.id)
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, task_id, wait_reason, data)
			VALUES ($1 || '-run', 'agent_run', 'preparing', $1, $2, $3::jsonb || jsonb_build_object('createdAt', $4::bigint))`,
			c.id, c.wait, c.data, since)
	}
	var stalls contract.WorkStallsViewReply
	e.opInto(t, "work_stalls_view", doc{}, h, &stalls)
	got := map[string]string{}
	for _, s := range stalls.Stalls {
		got[s.TaskId] = s.Cause
	}
	for _, c := range cases {
		if got[c.id] != c.want {
			t.Errorf("%s: cause %q, want %q (all: %v)", c.id, got[c.id], c.want, got)
		}
	}
}
