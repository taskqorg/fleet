package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"fleet/contract"
	"fleet/executor/supervise"
	"fleet/obs"
)

// Logic check L6: each coordinator answer sends, retries or sets aside a row, and a completion or publishing receipt is
// dropped only on a definite refusal.
func TestOutbox(t *testing.T) {
	cut := io.MultiReader(strings.NewReader(`{"pad":"xx`), iotest.ErrReader(context.Canceled))
	for _, c := range []struct {
		name   string
		status int
		body   io.Reader
		want   answerKind
	}{
		{"accepted", 200, strings.NewReader(`{}`), answerOK},
		{"login page instead of the coordinator", 200, strings.NewReader("<html>"), answerEdge},
		{"poll cancelled while the answer is read (2026-11-17)", 200, cut, answerRetry},
		{"redirect to the login", 302, strings.NewReader(`{}`), answerEdge},
		{"host token rotated", 401, strings.NewReader(`{}`), answerEdge},
		{"refused", 409, strings.NewReader(`{}`), answerReject},
		{"slow down", 429, strings.NewReader(`{}`), answerRetry},
		{"server error", 500, strings.NewReader(`{}`), answerRetry},
		{"proxy timeout", 504, strings.NewReader(`{}`), answerRetry},
	} {
		if a := classify(&http.Response{StatusCode: c.status, Body: io.NopCloser(c.body)}, nil); a.kind != c.want {
			t.Errorf("%s: answer kind %d, want %d", c.name, a.kind, c.want)
		}
	}
	if a := classify(nil, errors.New("connection reset")); a.kind != answerRetry {
		t.Errorf("no answer: answer kind %d, want a retry", a.kind)
	}

	for _, action := range []string{"publish_draft", "republish_draft", "request_merge"} {
		if !durableReceipt(contract.RoutePublishingRecord.Path, enc(M{"action": action, "commandId": "c"})) {
			t.Errorf("%s is not a publishing receipt", action)
		}
	}
	holdMu.Lock()
	holds[rowKey(-1)] = &hold{firstAt: nowMs() - serverFailLimit}
	holdMu.Unlock()
	polls := pollsOKSince.Load()
	t.Cleanup(func() { clearRetry(rowKey(-1)); pollsOKSince.Store(polls) })
	for _, c := range []struct {
		name    string
		row     outboxRow
		failed  bool // its last failure was no timeout
		aging   bool // set aside after 30 minutes of 500 while the coordinator answers the polls
		ownLane bool // moves to its own lane so that the completion does not wait
	}{
		{name: "event or tool result that timed out", ownLane: true}, // set aside although taken (2026-12-24)
		// It held a completion for two hours (2026-11-26); one 500 of an outage set it aside (2026-12-29).
		{name: "event or tool result that failed", failed: true, aging: true, ownLane: true},
		{name: "run's completion", row: outboxRow{completion: true}},
		{name: "completion report", row: outboxRow{workerDone: true}},
		{name: "publishing receipt", row: outboxRow{durable: true}, ownLane: true}, // set aside for good (2026-12-21)
	} {
		r := c.row
		r.n, r.lastIndividualRetry, r.enqueuedAt = -1, "failed", nowMs()
		if !c.failed {
			r.timeoutStreak = 1
		}
		if own := r.outlivesLane(true); own != c.ownLane {
			t.Errorf("%s: own lane %t, want %t", c.name, own, c.ownLane)
		}
		pollsOKSince.Store(1)
		aging := r.serverFailedLong(answer{kind: answerRetry, status: 500})
		pollsOKSince.Store(0)
		if outage := r.serverFailedLong(answer{kind: answerRetry, status: 500}); outage || aging != c.aging {
			t.Errorf("%s set aside after 30 minutes: %t, during an outage %t", c.name, aging, outage)
		}
	}
	// The poll names a finished run until its completion is delivered: without it the coordinator settles the run as lost,
	// and a run named for longer never settles.
	e := &executor{obsDB: journal(t)}
	_, err := e.obsDB.Exec(`INSERT INTO commands(id,body,terminal) VALUES('c','{"executionId":"done"}',1)`)
	noErr(t, err)
	noErr(t, queue(e.obsDB, contract.RouteEvents.Path, M{"executionId": "done"}))
	noErr(t, queue(e.obsDB, contract.RouteReceipts.Path, M{"executionId": "waits", "status": "completed"}))
	if s, err := outboxSnapshot(t.Context(), e.obsDB); err != nil || !slices.Equal(e.activeExecutions(t.Context()), []string{"waits"}) || len(s.Executions) != 2 || s.Executions[0].TerminalQueued || !s.Executions[1].TerminalQueued {
		t.Errorf("a waiting completion is reported as %v, %+v, %v", e.activeExecutions(t.Context()), s, err)
	}
	// One slow row held 435 rows of other executions (2026-11-16).
	if a, b := (outboxRow{route: "/r", execution: "a"}), (outboxRow{route: "/r", execution: "b"}); a.lane() == b.lane() {
		t.Error("two executions wait for each other")
	}

	t.Run("draft conversion retry leaves other completions flowing", func(t *testing.T) {
		db := journal(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == contract.RoutePublishingRecord.Path {
				w.WriteHeader(http.StatusBadGateway)
			}
			io.WriteString(w, "{}")
		}))
		defer srv.Close()
		noErr(t, queue(db, contract.RoutePublishingRecord.Path, M{
			"action": contract.ForgeDraftRebaseConverted, "commandId": "conversion", "executionId": "draft-writer",
		}))
		if err := flush(db, srv.URL, "invented", "fixture"); err == nil {
			t.Fatal("the unavailable forge timeline was not reported")
		}
		noErr(t, queue(db, contract.RouteReceipts.Path, M{"executionId": "other-writer", "status": "completed"}))
		_ = flush(db, srv.URL, "invented", "fixture")
		if queued, failed := count(db, "outbox"), count(db, "outbox_failed"); queued != 1 || failed != 0 {
			t.Fatalf("want only the draft conversion queued and nothing set aside, got queued %d, failed %d", queued, failed)
		}
		var route string
		noErr(t, db.QueryRow("SELECT route FROM outbox").Scan(&route))
		if route != contract.RoutePublishingRecord.Path {
			t.Fatalf("pending route %s, want the draft conversion receipt", route)
		}
	})
}

// Half of all executor errors were ends that Fleet itself had made (2026-12-29): only what nobody here ended is one.
func spanEndsNameTheirCause(t *testing.T) {
	ends := make(chan *obs.Span, 16)
	obs.SetSink(func(s *obs.Span) {
		if s.Name == "exec.sleep" || s.Name == "POST /slow" {
			ends <- s
		}
	})
	defer obs.SetSink(nil)
	child := func(deadline time.Duration, end func(*supervise.Proc)) func() {
		return func() {
			p, err := supervise.Spawn(supervise.Spec{Cmd: exec.Command("sleep", "60"), Deadline: deadline})
			noErr(t, err)
			end(p)
			p.Wait()
		}
	}
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // the server sees the end of a request only after its body
		<-r.Context().Done()
	}))
	defer slow.Close()
	brief := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), 50*time.Millisecond)
	}
	for _, c := range []struct {
		name string
		run  func()
		want string
	}{
		{"nobody needs the answer", child(0, (*supervise.Proc).Kill), "cancelled "},
		{"the answer was used", child(0, func(p *supervise.Proc) { p.End(nil) }), "ok "},
		{"a probe without a proof", child(0, func(p *supervise.Proc) { p.End(errors.New("no proof")); p.Kill() }), "error internal"},
		{"a protocol that failed before the stop", child(0, func(p *supervise.Proc) {
			p.Ending(errors.New("the protocol failed"))
			p.Ending(context.Canceled)
			p.Kill()
		}), "error internal"},
		{"its deadline", child(50*time.Millisecond, func(*supervise.Proc) {}), "error timeout"},
		{"a signal from outside", child(0, func(p *supervise.Proc) { p.Signal(syscall.SIGKILL) }), "error internal"},
		{"a command's time limit", func() {
			ctx, cancel := brief()
			defer cancel()
			_ = obs.CommandContext(ctx, "sleep", "60").Run()
		}, "error timeout"},
		{"a request this executor ended", func() {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(50*time.Millisecond, cancel)
			hostDelivery(ctx, http.DefaultClient, slow.URL, "", "/slow", M{})
		}, "cancelled "},
		{"a request out of time", func() {
			ctx, cancel := brief()
			defer cancel()
			hostDelivery(ctx, http.DefaultClient, slow.URL, "", "/slow", M{})
		}, "error timeout"},
	} {
		c.run()
		if s := <-ends; s.Outcome+" "+s.ErrorClass != c.want {
			t.Errorf("%s: %s %s, want %s", c.name, s.Outcome, s.ErrorClass, c.want)
		}
	}
}

// Logic check L7: a run's outcome follows from its final result, exit and cleanup evidence.
func TestRunOutcome(t *testing.T) {
	for _, c := range []struct {
		cleanupUnknown, cut, stopped, succeeded bool
		want                                    string
	}{
		{succeeded: true, want: "completed"},
		{want: "failed"},
		{stopped: true, want: "stopped"},
		{cut: true, stopped: true, want: "failed"}, // the time limit stops the run itself
		{cut: true, succeeded: true, want: "failed"},
		{cleanupUnknown: true, stopped: true, succeeded: true, want: "unknown"},
	} {
		if got := runStatus(c.cleanupUnknown, c.cut, c.stopped, c.succeeded); got != c.want {
			t.Errorf("%+v: outcome %s", c, got)
		}
	}
	t.Run("span ends", spanEndsNameTheirCause)

	// The final result.
	codex := func(resume string, frames ...string) (event M, done bool, err error) {
		s := &codexSession{resume: resume, profile: M{"model": "m"}, nextID: 100}
		for _, f := range append([]string{`{"id":1,"result":{}}`}, frames...) {
			_, event, done, err = s.Receive(j(f))
		}
		return event, done, err
	}
	// A refused resume read as unknown left 52 runs without a restart (2026-12-09).
	_, _, err := codex("thread", `{"id":2,"error":{"code":-32603,"message":"rollout store busy token=invented"}}`)
	if ev := decM(protocolFailed("", "", err)); err == nil || !preTurnRejected(ev) || jStr(ev, "detail") != "rollout store busy token=[REDACTED]" {
		t.Errorf("refused resume: %v", ev)
	}
	const thread, turn = `{"id":2,"result":{"thread":{"id":"t"}}}`, `{"id":3,"result":{"turn":{"id":"u"}}}`
	if _, _, err := codex("", thread, `{"id":3,"error":{"code":-32602}}`); err == nil || preTurnRejected(decM(protocolFailed("", "", err))) {
		t.Errorf("an unclassified error must leave the outcome unknown: %v", err)
	}
	for id, want := range map[string]bool{"t": true, "child": false} {
		if _, done, _ := codex("", thread, turn, `{"method":"turn/completed","params":{"threadId":"`+id+`","turn":{"id":"u","status":"completed"}}}`); done != want {
			t.Errorf("turn completed on thread %s: done %t", id, done)
		}
	}
	// An exhausted account answered end_turn and the task counted as done (2026-12-10).
	acp := &acpSession{stage: 5, session: "s", profile: M{"harness": "antigravity", "model": "gemini-example"}}
	for _, chunk := range []string{"Individual quota rea", "ched for this model. Resets in 36m", "22s."} {
		acp.Receive(M{"method": "session/update", "params": M{"sessionId": "s",
			"update": M{"sessionUpdate": "agent_message_chunk", "content": M{"type": "text", "text": chunk}}}})
	}
	var quota antigravityQuotaError
	if _, _, done, err := acp.Receive(j(`{"id":5,"result":{"stopReason":"end_turn"}}`)); done || !errors.As(err, &quota) || quota.reset == nil {
		t.Errorf("quota answer: done %t, %v", done, err)
	}
	// Antigravity's steer is a second prompt that ends the first: that answer is not the turn's end, and each prompt
	// reports its own usage (1.6.3).
	const answer = `,"result":{"stopReason":"end_turn","usage":{"inputTokens":2}}}`
	update := j(`{"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"usage_update"}}}`)
	steered := &acpSession{stage: 5, session: "s", profile: M{"harness": "antigravity"}}
	steered.Steer("more", "c1")
	_, first, early, err := steered.Receive(j(`{"id":5` + answer))
	_, taken, _, _ := steered.Receive(update)
	_, last, done, lastErr := steered.Receive(j(`{"id":100` + answer))
	if err != nil || lastErr != nil || early || !done || first != nil || taken["steered"] != "c1" || enc(last["usage"]) != `{"inputTokens":4}` {
		t.Errorf("steered turn: %v %t %v, %v %t, %v %v", first, early, taken, last, done, err, lastErr)
	}
	// A refused steer was never reported as taken, and leaves the turn to the first prompt, also one that had ended.
	refused := &acpSession{stage: 5, session: "s", profile: M{"harness": "antigravity"}}
	refused.Steer("more", "c2")
	_, ended, early, _ := refused.Receive(j(`{"id":5` + answer))
	_, no, done, err := refused.Receive(j(`{"id":100,"error":{"code":-32600}}`))
	if ended != nil || early || no["refusedSteer"] != "c2" || no["type"] != "turn.completed" || !done || err != nil {
		t.Errorf("refused steer: %v %t, %v %t %v", ended, early, no, done, err)
	}
	// Each refusal that ends a turn without a word gets one further prompt, three in a run; then the turn ends and
	// says so, not as the agent's text (T-FLT-1442).
	denied := &acpSession{stage: 5, session: "s", profile: M{"harness": "antigravity"}}
	refuse := j(`{"id":1,"method":"session/request_permission","params":{"sessionId":"s","toolCall":{"title":"File /etc/hostname"}}}`)
	for i, id := range []string{"5", "100", "101"} {
		denied.Receive(refuse)
		out, ev, done, err := denied.Receive(j(`{"id":` + id + answer))
		if err != nil || done || ev["type"] != "turn.continued" || len(out) != 1 || !strings.Contains(enc(out[0]["params"]), "File /etc/hostname") {
			t.Errorf("continuation %d: %v %v %t %v", i+1, out, ev, done, err)
		}
	}
	silent := *denied
	silent.continued = 1 // below the cap: the refusal already had its prompt
	denied.Receive(refuse)
	for name, c := range map[string]struct {
		s  *acpSession
		id string
	}{"cap": {denied, "102"}, "silent follow-up": {&silent, "102"}} {
		out, ev, done, err := c.s.Receive(j(`{"id":` + c.id + answer))
		if reply := enc(new(blocks).Project("antigravity", ev, 1)["blocks"]); err != nil || !done || out != nil || enc(ev["usage"]) != `{"inputTokens":8}` ||
			!strings.Contains(reply, "Run ended after a refusal") || strings.Contains(reply, `"kind":"text"`) {
			t.Errorf("%s: %v %v %t %v %s", name, out, ev, done, err, reply)
		}
	}
	// A refused MCP call of Codex says why in error, beside "result": null.
	if got := enc(new(blocks).Project("codex", j(`{"type":"item.completed","item":{"type":"mcpToolCall","id":"m","tool":"publish_draft","status":"failed","result":null,"error":{"message":"rebase first; GITHUB_TOKEN=x1y2z3"}}}`), 1)["blocks"]); !strings.Contains(got, `"output":"rebase first; `) || strings.Contains(got, "x1y2z3") {
		t.Errorf("refused call: %s", got)
	}
	if (&acpSession{stage: 5, profile: M{"harness": "acp"}}).Steer("more", "c3") != nil {
		t.Error("a generic ACP agent took a steer")
	}
	// One used-up model group held the sandbox probe of the other, and with it every start (2026-12-23).
	for used, want := range map[string]bool{contract.AntigravityClaudeGPTGroup: true, contract.AntigravityGeminiGroup: false} {
		stops, probed := antigravityQuotaStops{used: nowMs() + 60_000}, false
		err := withAntigravityProbeQuota(func() (M, error) {
			return M{"readings": []any{M{"period": "5h-" + used, "model": used, "pct": 100.0, "status": "rejected", "resetsAt": stops[used]}}}, nil
		}, func(quota func(model string) error) error {
			probed = true
			return quota("gemini-example")
		})
		if !probed || (err == nil) != want || (stops.admission("gemini-example") == 0) != want || stops.blocked() != 0 {
			t.Errorf("%s used up: probed %t, %v", used, probed, err)
		}
	}
	// A probe that could not pass sent about 26 prompts an hour (pds18, 2026-12-29): after three equal results in a row it
	// waits ten minutes, and after another result two again.
	synctest.Test(t, func(t *testing.T) {
		var cache antigravityWriteCache
		var starts []int
		for minute := range 40 {
			cache.observe(antigravityProbeKey{version: "1"}, time.Now(), func() error {
				starts = append(starts, minute)
				if len(starts) == 5 {
					return antigravityProbeUnavailable("another result")
				}
				return antigravityProbeUnavailable("no commit")
			})
			synctest.Wait()
			time.Sleep(time.Minute)
		}
		if want := []int{0, 2, 4, 14, 24, 26, 28, 30}; !slices.Equal(starts, want) {
			t.Errorf("the probe started at minutes %v, want %v", starts, want)
		}
	})

	// The cleanup evidence.
	read, ident := processes, identity
	t.Cleanup(func() { processes, identity = read, ident })
	l := &live{owned: map[int]string{os.Getpid(): "x"}}
	reads := 0
	processes = func() ([]proc, error) {
		if reads++; reads == 1 {
			return nil, errors.New("fixture snapshot failed")
		}
		return []proc{{pid: os.Getpid(), stat: "S"}}, nil
	}
	identity = func(int) (string, error) { return "x", nil }
	if alive, err := l.aliveOwned(); err != nil || !alive { // CI run 51084969160
		t.Errorf("one failed snapshot decided the outcome: alive %t, %v", alive, err)
	}
	identity = func(int) (string, error) { return "", errors.New("permission denied") }
	if _, err := l.aliveOwned(); err == nil {
		t.Error("a live process that cannot be read counts as gone")
	}
	processes = func() ([]proc, error) { return nil, errors.New("fixture snapshot failed") }
	if _, err := l.aliveOwned(); err == nil {
		t.Error("a persistent snapshot failure was hidden")
	}

	// A stop whose reply was lost is confirmed only by this worker's own clean exit (2026-12-19).
	stopped := workerExit{CommandID: "start", Status: "stopped", Stopped: true}
	unresolved, other := stopped, stopped
	unresolved.ProcessesUnresolved = true
	other.CommandID = "previous"
	for _, c := range []struct {
		name string
		exit workerExit
		want bool
	}{{"clean stop", stopped, true}, {"processes remain", unresolved, false}, {"another launch", other, false}} {
		dir := t.TempDir()
		if err := writeWorkerExit(dir, c.exit); err != nil {
			t.Fatal(err)
		}
		if got := workerStoppedOnDisk(dir, "start"); got != c.want {
			t.Errorf("%s: stop confirmed %t", c.name, got)
		}
	}
}

// A finished turn keeps its result although processes linger; it read as unknown and the work was abandoned
// (2026-11-27, 2026-12-14). Only a real worker shows this: the pipes and signals decide.
// Claude's leader stays; Codex exits and a detached child holds its stdout.
// A steered Claude run: the steer reaches the open stdin, its receipt follows the CLI's "started", and the answer
// streaming when it arrived does not end the run (the CLI's record order, 2.1.357); usage is the sum of both results.
func TestFinishedTurnWithLingeringProcesses(t *testing.T) {
	node, err := exec.LookPath("node") // the worker has no PATH
	if err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"claude": `read -r line
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"ok"}'
sleep 60 &
sleep 60
`,
		"claude-steer": `read -r line
read -r line
id=${line##*'"uuid":"'}
id=${id%%'"'*}
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"first","usage":{"input_tokens":2}}'
printf '%s\n' '{"type":"command_lifecycle","command_uuid":"'"$id"'","state":"started"}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"steered","usage":{"input_tokens":3}}'
`,
		"codex": `read -r line
printf '%s\n' '{"id":1,"result":{}}'
read -r line
read -r line
printf '%s\n' '{"id":2,"result":{"thread":{"id":"t"}}}'
read -r line
printf '%s\n' '{"id":3,"result":{"turn":{"id":"u"}}}'
` + node + ` -e 'require("child_process").spawn(process.execPath, ["-e", "setTimeout(() => {}, 60000)"], {detached: true, stdio: "inherit"}).unref()'
printf '%s\n' '{"method":"turn/completed","params":{"threadId":"t","turn":{"id":"u","status":"completed"}}}'
read -r line
exit 0
`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel() // each case owns its executor, journal and worker process
			e, root := scriptExecutor(t)
			defer e.db.Close()
			dir := e.commandDir("session", "")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			harness := filepath.Join(root, "fake-"+name)
			if err := os.WriteFile(harness, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
				t.Fatal(err)
			}
			harnessName, _, steered := strings.Cut(name, "-")
			command := typedCommand(M{"id": "start", "executionId": "run", "sessionId": "session", "kind": "start", "payload": M{"harness": harnessName}})
			if err := e.launch("run", "start", "session"); err != nil {
				t.Fatal(err)
			}
			l, err := e.spawnWorker(command, workerSpec{Kind: "harness", Execution: "run", CommandId: "start", Session: "session",
				DataDir: root, Dir: dir, Work: dir, Root: dir, Harness: harnessName, NativeInput: map[string]string{"claude": "task\n"}[harnessName],
				CmdPath: harness, CmdArgs: []string{harness}, CmdDir: dir, Profile: M{"readOnly": true}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			e.live["run"] = l
			t.Cleanup(func() { _ = workerStop(l.worker.sock, "") })
			if steered {
				steer := enc(M{"id": "steer", "executionId": "run", "sessionId": "session", "kind": "steer"})
				if _, err := e.db.Exec("INSERT INTO commands(id,body) VALUES('steer',?)", steer); err != nil {
					t.Fatal(err)
				}
				if !workerSteer(l.worker.sock, "steer", "more") {
					t.Fatal("the running Claude turn took no steer")
				}
			}
			for end := time.Now().Add(30 * time.Second); e.live["run"] != nil; time.Sleep(25 * time.Millisecond) {
				if err := e.tick(); err != nil {
					t.Fatal(err)
				}
				if time.Now().After(end) {
					t.Fatal("the run did not settle after its final result")
				}
			}
			if got := lastReceipt(e, "start"); got != "completed" {
				t.Fatalf("receipt = %q, want completed", got)
			}
			if !steered {
				return
			}
			var usage int
			if err := e.db.QueryRow(`SELECT count(*) FROM outbox WHERE body LIKE '%"input_tokens":5%'`).Scan(&usage); err != nil || usage == 0 {
				t.Errorf("no event sums the usage of both results: %d, %v", usage, err)
			}
			if got := lastReceipt(e, "steer"); got != "completed" {
				t.Errorf("steer receipt = %q, want completed", got)
			}
		})
	}

	t.Run("antigravity login flow", func(t *testing.T) {
		root := t.TempDir()
		home := filepath.Join(root, "home")
		nativeHome := filepath.Join(root, "gemini")
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(nativeHome, 0o700); err != nil {
			t.Fatal(err)
		}
		fakeAgy := filepath.Join(root, "fake-agy")
		script := `#!/bin/sh
if [ "$1" = "acp" ] && [ "$2" = "--login" ]; then
  printf 'Open https://accounts.google.com/o/oauth2/v2/auth?redirect_uri=https%%3A%%2F%%2Fantigravity.google%%2Foauth-callback\n'
  printf 'Enter authorization code:\n'
  if ! IFS= read -r code; then
    printf 'error: missing authorization code\n' >&2
    exit 1
  fi
  if [ "$code" = "invented-valid-code" ]; then
    printf 'ok\n' > "$GEMINI_HOME/signed-in"
    exit 0
  fi
  printf 'error: invalid_grant for code %s\n' "$code" >&2
  exit 1
fi
if [ "$1" = "-p" ] && [ "$2" = "/usage" ]; then
  if [ -f "$GEMINI_HOME/signed-in" ]; then
    printf 'Gemini Models\tFive Hour Limit Remaining\t88%%\t2026-12-29T00:00:00Z\n'
    exit 0
  fi
  printf 'authentication required\n' >&2
  exit 1
fi
if [ "$1" = "acp" ]; then
  IFS= read -r _
  printf '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}\n'
  IFS= read -r _
  printf '{"jsonrpc":"2.0","id":2,"result":{"models":{"availableModels":[{"modelId":"gemini-4-neon-medium"}]}}}\n'
  exit 0
fi
exit 2
`
		if err := os.WriteFile(fakeAgy, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		reg := map[string]registryEntry{
			"fleet-antigravity-pds": {
				Harness: "antigravity", Home: home, NativeHome: nativeHome,
				Executable: fakeAgy, Readiness: "ready",
			},
		}
		waitFinished := func(e *executor) contract.AccountObservation {
			t.Helper()
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				if err := e.finishAccountLogins(); err != nil {
					t.Fatal(err)
				}
				var body string
				err := e.db.QueryRow(`SELECT body FROM outbox WHERE route=? ORDER BY id DESC LIMIT 1`, contract.RouteAccountsReport.Path).Scan(&body)
				if err == nil {
					var rec contract.AccountReceipt
					if decErr := json.Unmarshal([]byte(body), &rec); decErr == nil && rec.AccountObservation != nil &&
						rec.AccountObservation.Login != nil && rec.AccountObservation.Login.State != "waiting" {
						return *rec.AccountObservation
					}
				}
			}
			t.Fatal("account login did not finish")
			return contract.AccountObservation{}
		}

		// 1. Standard sign-in + duplicate delivery ignored + read-only verification (/usage + models).
		db := journal(t)
		e := &executor{host: "pds18-native", db: db, ex: db, obsDB: db}
		cmd1 := typedCommand(M{"id": "c-login-ok", "executionId": "ex-login-ok", "kind": "account-inspect"})
		bindingName := "fleet-antigravity-pds"
		p := contract.AccountInspectPayload{AccountId: "ag-acc", Harness: "antigravity", Binding: &bindingName}
		if err := e.accountLogin(cmd1, p, reg, nil); err != nil {
			t.Fatalf("accountLogin ok: %v", err)
		}
		active := e.activeAccountLogins()
		if len(active) != 1 || active[0].AccountId != "ag-acc" || active[0].Binding != "fleet-antigravity-pds" {
			t.Fatalf("activeAccountLogins = %+v, want 1 waiting attempt", active)
		}
		// Deliver once, then duplicate delivery is ignored.
		e.deliverLoginCodes([]contract.AccountLoginDelivery{
			{Attempt: active[0], Code: "invented-valid-code"},
			{Attempt: active[0], Code: "invented-second-code"},
		})
		if got := e.activeAccountLogins(); len(got) != 0 {
			t.Fatalf("activeAccountLogins after delivery = %+v, want empty", got)
		}
		obs := waitFinished(e)
		if obs.Login == nil || obs.Login.State != "signed-in" || obs.Readiness != "ready" || obs.Reason != "auth-verified" ||
			!slices.Equal(obs.Models, []string{"gemini-4-neon-medium"}) {
			t.Fatalf("verified login observation = %+v", obs)
		}

		// 2. Wrong OAuth code fails with redacted diagnostic (no code leak).
		_ = os.Remove(filepath.Join(nativeHome, "signed-in"))
		cmd2 := typedCommand(M{"id": "c-login-bad", "executionId": "ex-login-bad", "kind": "account-inspect"})
		if err := e.accountLogin(cmd2, p, reg, nil); err != nil {
			t.Fatalf("accountLogin bad: %v", err)
		}
		active = e.activeAccountLogins()
		if len(active) != 1 {
			t.Fatalf("activeAccountLogins = %+v, want 1", active)
		}
		e.deliverLoginCodes([]contract.AccountLoginDelivery{{Attempt: active[0], Code: "invented-wrong-code"}})
		obs = waitFinished(e)
		if obs.Login == nil || obs.Login.State != "failed" || obs.Readiness != "unknown" || obs.Reason != "login-failed" {
			t.Fatalf("wrong-code observation = %+v", obs)
		}
		if obs.Login.Text == nil || !strings.Contains(*obs.Login.Text, "invalid_grant") || strings.Contains(*obs.Login.Text, "invented-wrong-code") {
			t.Fatalf("wrong-code diagnostic must keep cause and redact code: %v", obs.Login.Text)
		}

		// 3. Retry kills prior waiting attempt (finished as stopped) and starts a new waiting attempt.
		cmd3 := typedCommand(M{"id": "c-login-r1", "executionId": "ex-login-r1", "kind": "account-inspect"})
		if err := e.accountLogin(cmd3, p, reg, nil); err != nil {
			t.Fatalf("accountLogin retry1: %v", err)
		}
		first := e.activeAccountLogins()[0]
		cmd4 := typedCommand(M{"id": "c-login-r2", "executionId": "ex-login-r2", "kind": "account-inspect"})
		if err := e.accountLogin(cmd4, p, reg, nil); err != nil {
			t.Fatalf("accountLogin retry2: %v", err)
		}
		second := e.activeAccountLogins()
		if len(second) != 1 || second[0].StartedAt <= first.StartedAt {
			t.Fatalf("retry active = %+v after first %+v", second, first)
		}
		if got := lastReceipt(e, "c-login-r1"); got != "stopped" {
			t.Fatalf("superseded login receipt = %q, want stopped", got)
		}
		e.deliverLoginCodes([]contract.AccountLoginDelivery{{Attempt: second[0], Code: "invented-valid-code"}})
		obs = waitFinished(e)
		if obs.Login == nil || obs.Login.State != "signed-in" || obs.Readiness != "ready" {
			t.Fatalf("retried login observation = %+v", obs)
		}
	})
	t.Run("local usage scan", func(t *testing.T) {
		home := t.TempDir()
		claudeDir := filepath.Join(home, ".claude", "projects", "proj-a")
		codexDir := filepath.Join(home, ".codex", "sessions", "2026", "12", "30")
		if err := os.MkdirAll(claudeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(codexDir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile := func(t *testing.T, p, s string) {
			t.Helper()
			if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		// Claude: streaming chunks with same message.id, resumed/forked copy repeating msg-1, plus a Fleet session.
		writeFile(t, filepath.Join(claudeDir, "sess-1.jsonl"), strings.Join([]string{
			`{"type":"assistant","timestamp":"2026-12-30T10:00:00Z","sessionId":"sess-1","message":{"id":"msg-1","model":"claude-opus-4-6","usage":{"input_tokens":100,"cache_read_input_tokens":500,"cache_creation_input_tokens":50,"output_tokens":10}}}`,
			`{"type":"assistant","timestamp":"2026-12-30T10:00:02Z","sessionId":"sess-1","message":{"id":"msg-1","model":"claude-opus-4-6","usage":{"input_tokens":100,"cache_read_input_tokens":500,"cache_creation_input_tokens":50,"output_tokens":40}}}`,
			`{"type":"assistant","timestamp":"2026-12-29T23:59:59Z","sessionId":"sess-1","message":{"id":"msg-old","model":"claude-opus-4-6","usage":{"input_tokens":999,"output_tokens":999}}}`,
		}, "\n")+"\n")
		writeFile(t, filepath.Join(claudeDir, "sess-fork.jsonl"), strings.Join([]string{
			`{"type":"assistant","timestamp":"2026-12-30T10:00:02Z","sessionId":"sess-fork","message":{"id":"msg-1","model":"claude-opus-4-6","usage":{"input_tokens":100,"cache_read_input_tokens":500,"cache_creation_input_tokens":50,"output_tokens":40}}}`,
			`{"type":"assistant","timestamp":"2026-12-30T11:00:00Z","sessionId":"sess-fork","message":{"id":"msg-2","model":"claude-opus-4-6","usage":{"input_tokens":200,"cache_read_input_tokens":100,"cache_creation_input_tokens":0,"output_tokens":60}}}`,
		}, "\n")+"\n")
		writeFile(t, filepath.Join(claudeDir, "fleet-sess.jsonl"),
			`{"type":"assistant","timestamp":"2026-12-30T12:00:00Z","sessionId":"fleet-sess","message":{"id":"msg-fleet","model":"claude-opus-4-6","usage":{"input_tokens":7777,"output_tokens":777}}}`+"\n")
		// Codex: cumulative counts across day boundary, duplicate line, forked replay + new turn, and a Fleet session.
		writeFile(t, filepath.Join(codexDir, "rollout-1.jsonl"), strings.Join([]string{
			`{"timestamp":"2026-12-29T23:50:00Z","type":"session_meta","payload":{"id":"codex-1"}}`,
			`{"timestamp":"2026-12-29T23:50:01Z","type":"turn_context","payload":{"model":"gpt-5.3-codex"}}`,
			`{"timestamp":"2026-12-29T23:55:00Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1000,"cached_input_tokens":200,"output_tokens":100}}}}`,
			`{"timestamp":"2026-12-30T01:00:00Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1500,"cached_input_tokens":500,"output_tokens":180}}}}`,
			`{"timestamp":"2026-12-30T01:00:00Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1500,"cached_input_tokens":500,"output_tokens":180}}}}`,
		}, "\n")+"\n")
		writeFile(t, filepath.Join(codexDir, "rollout-fork.jsonl"), strings.Join([]string{
			`{"timestamp":"2026-12-30T01:05:00Z","type":"session_meta","payload":{"id":"codex-fork"}}`,
			`{"timestamp":"2026-12-30T01:05:01Z","type":"turn_context","payload":{"model":"gpt-5.3-codex"}}`,
			`{"timestamp":"2026-12-30T01:00:00Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1500,"cached_input_tokens":500,"output_tokens":180}}}}`,
			`{"timestamp":"2026-12-30T02:00:00Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":2000,"cached_input_tokens":700,"output_tokens":250}}}}`,
		}, "\n")+"\n")
		writeFile(t, filepath.Join(codexDir, "rollout-fleet.jsonl"), strings.Join([]string{
			`{"timestamp":"2026-12-30T03:00:00Z","type":"session_meta","payload":{"id":"fleet-codex"}}`,
			`{"timestamp":"2026-12-30T03:00:01Z","type":"turn_context","payload":{"model":"gpt-5.3-codex"}}`,
			`{"timestamp":"2026-12-30T03:01:00Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":9999,"cached_input_tokens":0,"output_tokens":999}}}}`,
		}, "\n")+"\n")

		rows, notRead := scanLocalUsage(home, []string{"2026-12-28", "2026-12-30"}, map[string]bool{"fleet-sess": true, "fleet-codex": true}, nil)
		if len(notRead) != 0 {
			t.Fatalf("unexpected notRead = %v", notRead)
		}
		want := []contract.LocalUsageRow{
			{Harness: "claude", Day: "2026-12-28", Model: ""},
			{Harness: "claude", Day: "2026-12-30", Model: "claude-opus-4-6", InputTokens: 300, CacheReadTokens: 600, CacheWriteTokens: 50, OutputTokens: 100},
			{Harness: "codex", Day: "2026-12-28", Model: ""},
			// Codex day 2026-12-30: turn1 delta (500 raw - 300 cached = 200 in, 300 cache, 80 out) + fork turn2 delta (500 raw - 200 cached = 300 in, 200 cache, 70 out).
			{Harness: "codex", Day: "2026-12-30", Model: "gpt-5.3-codex", InputTokens: 500, CacheReadTokens: 500, CacheWriteTokens: 0, OutputTokens: 150},
		}
		if !slices.Equal(rows, want) {
			t.Fatalf("scanLocalUsage = %+v\nwant %+v", rows, want)
		}
		if os.Geteuid() != 0 {
			deniedHome := t.TempDir()
			deniedClaude := filepath.Join(deniedHome, ".claude", "projects")
			if err := os.MkdirAll(deniedClaude, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(deniedClaude, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(deniedClaude, 0o700) })
			rows, notRead = scanLocalUsage(deniedHome, []string{"2026-12-30"}, nil, nil)
			if len(notRead) != 1 || notRead[0] != "claude: not read" {
				t.Fatalf("denied notRead = %v", notRead)
			}
			// Codex missing dir -> explicit zero row; denied claude -> omitted (unknown, never zero).
			if len(rows) != 1 || rows[0].Harness != "codex" || rows[0].Model != "" {
				t.Fatalf("denied rows = %+v", rows)
			}
		}
	})
}

// Logic check L11, executor side: a credential in git's output or cut at a read border of an uploaded file is found.
func TestRedaction(t *testing.T) {
	const token = "ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	reason := gitFailureReason(errors.New("exit status 128"), "fatal: unable to access 'https://user:invented@h.example/a.git?sig=signed': "+token+" boom")
	for _, secret := range []string{"invented", "signed", token} {
		if strings.Contains(reason, secret) {
			t.Errorf("%q stays in the stored reason: %s", secret, reason)
		}
	}
	file := strings.Repeat("a", 256<<10-5) + token + "b"
	if _, found, err := scanFile(strings.NewReader(file), [][]byte{[]byte(token)}); err != nil || !found {
		t.Errorf("a token across two reads was not found: %v", err)
	}
}
