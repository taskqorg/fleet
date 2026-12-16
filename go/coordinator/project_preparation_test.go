package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"fleet/contract"
)

func TestShouldAutoPrepareProject(t *testing.T) {
	noRepo := rawObject{"id": jsonBytes("p"), "name": jsonBytes("P")}
	withRepo := rawObject{
		"id":    jsonBytes("p"),
		"name":  jsonBytes("P"),
		"repos": jsonBytes([]doc{{"id": "main", "remote": "https://github.com/taskqorg/demo.git", "forge": "github"}}),
	}
	withForge := rawObject{
		"id":        jsonBytes("p"),
		"name":      jsonBytes("P"),
		"repos":     jsonBytes([]doc{{"id": "main", "remote": "https://github.com/taskqorg/demo.git", "forge": "github"}}),
		"execution": jsonBytes(doc{"forge": true}),
	}
	changedRemote := rawObject{
		"id":    jsonBytes("p"),
		"name":  jsonBytes("P"),
		"repos": jsonBytes([]doc{{"id": "main", "remote": "https://github.com/taskqorg/demo-v2.git", "forge": "github"}}),
	}
	for _, tc := range []struct {
		name          string
		create        bool
		before, after rawObject
		want          bool
	}{
		{"create without repo", true, nil, noRepo, false},
		{"create with repo", true, nil, withRepo, true},
		{"update adds repo", false, noRepo, withRepo, true},
		{"update unchanged repo", false, withRepo, withRepo, false},
		{"update changes remote", false, withRepo, changedRemote, true},
		{"update enables forge", false, withRepo, withForge, true},
		{"update keeps forge", false, withForge, withForge, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldAutoPrepareProject(tc.create, tc.before, tc.after); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestProjectAutoPreparationAndOwnerAction(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()

	hostHeaders := func(id string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + e.registerHost(t, id)}
	}
	hOK := hostHeaders("h-ok")
	hGap := hostHeaders("h-gap")
	_ = e.registerHost(t, "h-off") // registered but never polls -> offline

	poll := func(host string, hdr map[string]string) []contract.Command {
		t.Helper()
		var out struct {
			Commands []contract.Command `json:"commands"`
		}
		code, body := e.callJSON(t, "POST", "/api/hosts/poll", doc{
			"hostId":       host,
			"capabilities": []string{string(contract.CapabilityPrepareCheckoutV1)},
		}, hdr)
		if code != http.StatusOK {
			t.Fatalf("poll %s: %d %s", host, code, body)
		}
		if err := json.Unmarshal(jsonBytes(body), &out); err != nil {
			t.Fatalf("decode poll %s: %v", host, err)
		}
		return out.Commands
	}

	// Bring h-ok and h-gap online before project_create.
	poll("h-ok", hOK)
	poll("h-gap", hGap)

	const pid = "prep-demo"
	e.opInto(t, "project_create", doc{
		"id":        pid,
		"requestId": "prep-create-1",
		"content": doc{
			"settings": doc{
				"id":           pid,
				"name":         "Prep Demo",
				"contextFiles": []string{},
				"repos":        []doc{{"id": "main", "remote": "https://github.com/taskqorg/prep-demo.git", "forge": "github"}},
				"execution":    doc{"forge": true},
			},
			"contextFiles": []doc{},
		},
	}, owner, &struct{}{})

	// Both online hosts receive prepare_checkout automatically.
	cmdsOK := poll("h-ok", hOK)
	cmdsGap := poll("h-gap", hGap)
	if len(cmdsOK) != 1 || cmdsOK[0].PrepareCheckout == nil {
		t.Fatalf("expected 1 prepare_checkout on h-ok, got %+v", cmdsOK)
	}
	if len(cmdsGap) != 1 || cmdsGap[0].PrepareCheckout == nil {
		t.Fatalf("expected 1 prepare_checkout on h-gap, got %+v", cmdsGap)
	}

	// Per-host status while preparing shows h-ok and h-gap checking, h-off offline.
	readSetup := func() *contract.ProjectSetup {
		t.Helper()
		var out contract.ProjectReadinessReply
		e.opInto(t, "project_readiness", doc{"projectId": pid, "mode": "status"}, owner, &out)
		if out.Setup == nil {
			t.Fatal("missing setup")
		}
		return out.Setup
	}
	byHost := func(s *contract.ProjectSetup) map[string]contract.ProjectSetupHost {
		m := map[string]contract.ProjectSetupHost{}
		for _, h := range s.Hosts {
			m[h.HostId] = h
		}
		return m
	}
	initial := byHost(readSetup())
	if initial["h-ok"].State != contract.ProjectSetupCheckStateChecking ||
		initial["h-gap"].State != contract.ProjectSetupCheckStateChecking ||
		initial["h-off"].ReasonCode != "host_offline" {
		t.Fatalf("unexpected initial per-host states: %+v", initial)
	}

	sendReceipt := func(host string, hdr map[string]string, body doc) {
		t.Helper()
		code, resp := e.callJSON(t, "POST", "/api/hosts/receipts", body, hdr)
		if code != http.StatusOK {
			t.Fatalf("receipt %s: %d %s", host, code, resp)
		}
	}
	sendReadiness := func(host string, hdr map[string]string, cmd contract.Command, checks []contract.ReadinessCheck, ok bool) {
		t.Helper()
		code, resp := e.callJSON(t, "POST", "/api/hosts/events", doc{
			"hostId":      host,
			"executionId": cmd.ExecutionId(),
			"events": []doc{{
				"id":        cmd.Id() + "-0",
				"seq":       0,
				"type":      string(contract.FleetEventTypeReadiness),
				"timestamp": nowMs(),
				"data":      contract.Readiness{HostId: host, Ok: ok, Checks: checks},
			}},
		}, hdr)
		if code != http.StatusOK {
			t.Fatalf("events %s: %d %s", host, code, resp)
		}
		status := "completed"
		if !ok {
			status = "failed"
		}
		sendReceipt(host, hdr, doc{
			"hostId":      host,
			"commandId":   cmd.Id(),
			"executionId": cmd.ExecutionId(),
			"status":      status,
		})
	}

	// h-ok succeeds checkout and passes readiness.
	sendReceipt("h-ok", hOK, doc{
		"hostId":           "h-ok",
		"commandId":        cmdsOK[0].Id(),
		"executionId":      cmdsOK[0].ExecutionId(),
		"status":           "completed",
		"preparedCheckout": "/home/fleet-agent/projects/" + pid,
	})
	readyOK := poll("h-ok", hOK)
	if len(readyOK) != 1 || readyOK[0].Kind() != "readiness" {
		t.Fatalf("expected readiness on h-ok, got %+v", readyOK)
	}
	sendReadiness("h-ok", hOK, readyOK[0], []contract.ReadinessCheck{
		{Check: "checkout", Target: "/home/fleet-agent/projects/" + pid, Status: contract.CheckStatusOk},
		{Check: "remote", Target: "main", Status: contract.CheckStatusOk},
		{Check: "forge", Target: "h-ok", Status: contract.CheckStatusOk},
	}, true)

	// h-gap fails checkout -> readiness still queues without binding environments[].
	sendReceipt("h-gap", hGap, doc{
		"hostId":      "h-gap",
		"commandId":   cmdsGap[0].Id(),
		"executionId": cmdsGap[0].ExecutionId(),
		"status":      "failed",
		"error":       "checkout-clone-auth-denied-exit-128",
	})
	readyGap := poll("h-gap", hGap)
	if len(readyGap) != 1 || readyGap[0].Kind() != "readiness" {
		t.Fatalf("expected readiness after checkout failure on h-gap, got %+v", readyGap)
	}
	sendReadiness("h-gap", hGap, readyGap[0], []contract.ReadinessCheck{
		{Check: "checkout", Target: "h-gap", Status: contract.CheckStatusFailed, Reason: ptr("checkout-missing")},
		{Check: "remote", Target: "main", Status: contract.CheckStatusFailed, Reason: ptr("ls-remote-auth-denied-exit-128")},
		{Check: "forge", Target: "h-gap", Status: contract.CheckStatusFailed, Reason: ptr("forge-repository-not-granted")},
	}, false)

	// Per-host readiness reflects ready on h-ok, missing/blocked on h-gap, offline on h-off.
	settled := byHost(readSetup())
	if settled["h-ok"].State != contract.ProjectSetupCheckStateReady {
		t.Fatalf("h-ok state = %+v, want ready", settled["h-ok"])
	}
	if settled["h-gap"].State != contract.ProjectSetupCheckStateMissing || len(settled["h-gap"].Missing) < 2 {
		t.Fatalf("h-gap state = %+v, want missing with forge + access items", settled["h-gap"])
	}
	if settled["h-off"].ReasonCode != "host_offline" || len(settled["h-off"].Missing) != 0 {
		t.Fatalf("h-off state = %+v, want host_offline with no missing items", settled["h-off"])
	}

	// Exactly one open owner_action question naming h-gap and its missing items.
	var qHist struct {
		Questions []struct {
			ID    string `json:"id"`
			Class string `json:"class"`
			State string `json:"state"`
			Text  string `json:"text"`
		} `json:"questions"`
	}
	e.opInto(t, "question_history", doc{"projectId": pid}, owner, &qHist)
	if len(qHist.Questions) != 1 {
		t.Fatalf("expected 1 preparation question, got %+v", qHist.Questions)
	}
	pq := qHist.Questions[0]
	if pq.Class != "owner_action" || pq.State != "waiting" {
		t.Fatalf("question class/state = %s/%s, want owner_action/waiting", pq.Class, pq.State)
	}
	if !strings.Contains(pq.Text, "h-gap") || !strings.Contains(pq.Text, "FLEET_FORGE_REPOSITORIES") || strings.Contains(pq.Text, "h-ok") {
		t.Fatalf("unexpected question text: %s", pq.Text)
	}

	// Owner answers Recheck -> only unready online host (h-gap) gets re-prepared.
	e.opInto(t, "questions_answer", doc{"questionId": pq.ID, "answer": projectPreparationRecheckAnswer}, owner, &struct{}{})
	if got := poll("h-ok", hOK); len(got) != 0 {
		t.Fatalf("ready host h-ok should not be re-prepared, got %+v", got)
	}
	recheckGap := poll("h-gap", hGap)
	if len(recheckGap) != 1 || recheckGap[0].PrepareCheckout == nil {
		t.Fatalf("expected recheck prepare_checkout on h-gap, got %+v", recheckGap)
	}

	// h-gap succeeds checkout and passes readiness -> both online hosts ready, no open question.
	sendReceipt("h-gap", hGap, doc{
		"hostId":           "h-gap",
		"commandId":        recheckGap[0].Id(),
		"executionId":      recheckGap[0].ExecutionId(),
		"status":           "completed",
		"preparedCheckout": "/home/fleet-agent/projects/" + pid,
	})
	readyGap2 := poll("h-gap", hGap)
	if len(readyGap2) != 1 || readyGap2[0].Kind() != "readiness" {
		t.Fatalf("expected readiness on h-gap recheck, got %+v", readyGap2)
	}
	sendReadiness("h-gap", hGap, readyGap2[0], []contract.ReadinessCheck{
		{Check: "checkout", Target: "/home/fleet-agent/projects/" + pid, Status: contract.CheckStatusOk},
		{Check: "remote", Target: "main", Status: contract.CheckStatusOk},
		{Check: "forge", Target: "h-gap", Status: contract.CheckStatusOk},
	}, true)

	final := byHost(readSetup())
	if final["h-ok"].State != contract.ProjectSetupCheckStateReady || final["h-gap"].State != contract.ProjectSetupCheckStateReady {
		t.Fatalf("expected both online hosts ready, got %+v", final)
	}

	var project contract.ProjectContextReply
	e.opInto(t, "project_context", doc{"projectId": pid}, owner, &project)
	execution := recOf(project.Content.Settings.Rest["execution"])
	execution["profiles"] = jsonBytes([]string{"coding-worker", "pm"})
	project.Content.Settings.Rest["execution"] = jsonBytes(execution)
	e.opInto(t, "project_update", doc{
		"projectId": pid, "requestId": "prep-update-profiles",
		"baseRevision": project.Revision, "content": project.Content,
	}, owner, &projectWriteResult{})
	afterProfiles := byHost(readSetup())
	for _, host := range []struct {
		id      string
		headers map[string]string
	}{{"h-ok", hOK}, {"h-gap", hGap}} {
		if afterProfiles[host.id].State != contract.ProjectSetupCheckStateReady {
			t.Errorf("%s lost verified readiness after a profiles-only revision: %+v", host.id, afterProfiles[host.id])
		}
		if got := poll(host.id, host.headers); len(got) != 0 {
			t.Errorf("%s received preparation after a profiles-only revision: %+v", host.id, got)
		}
	}
	e.opInto(t, "project_context", doc{"projectId": pid}, owner, &project)
	var environments []contract.ProjectEnvironment
	if err := json.Unmarshal(project.Content.Settings.Rest["environments"], &environments); err != nil {
		t.Fatal(err)
	}
	const moved = "/work/prep-demo-moved"
	for i := range environments {
		if deref(environments[i].HostId) == "h-ok" {
			environments[i].CheckoutPath = ptr(moved)
		}
	}
	project.Content.Settings.Rest["environments"] = jsonBytes(environments)
	e.opInto(t, "project_update", doc{
		"projectId": pid, "requestId": "prep-update-environment",
		"baseRevision": project.Revision, "content": project.Content,
	}, owner, &projectWriteResult{})
	if got := byHost(readSetup())["h-ok"]; got.State != contract.ProjectSetupCheckStateChecking {
		t.Fatalf("changed environment not checking: %+v", got)
	}
	checkPlacement := func(want string) {
		t.Helper()
		placementDefectPass(t, e, true, func(q *Request) {
			snapshot, err := projectSnapshotOf(q, pid)
			if err != nil {
				t.Fatal(err)
			}
			run := &dispatchExecution{
				DirectedBy:      ptr(testOwnerEmail),
				Dispatch:        &dispatchSpec{ProjectID: ptr(pid), Harness: "codex"},
				ProjectSnapshot: jsonBytes(snapshot),
				AgentConfig:     jsonBytes(doc{"id": "pm"}),
			}
			now := nowMs()
			k := &dispatchContext{
				hostIDs:       []string{"h-ok"},
				hosts:         map[string]dispatchHost{"h-ok": {ID: "h-ok", Holder: ptr(testOwnerEmail)}},
				caps:          map[string][]string{"h-ok": {contract.ForgeCapability("taskqorg/prep-demo")}},
				persistedSeen: map[string]float64{"h-ok": float64(now)},
				loads:         map[string]*hostLoadObservation{"h-ok": hostLoadFromContract(testPlacementLoad(), now)},
			}
			ranked, err := e.app.rankFixedCandidates(q, run, k)
			if err != nil || len(ranked) != 1 {
				t.Fatalf("rank: %d candidates, error %v", len(ranked), err)
			}
			if got := ranked[0].Cause; got != want {
				t.Fatalf("placement cause = %q (%s), want %q", got, ranked[0].Skipped, want)
			}
		})
	}
	checkPlacement("host:h-ok:preparation")
	recheck := poll("h-ok", hOK)
	if len(recheck) != 1 || recheck[0].Kind() != "readiness" {
		t.Fatalf("changed environment did not queue fresh readiness: %+v", recheck)
	}
	sendReadiness("h-ok", hOK, recheck[0], []contract.ReadinessCheck{
		{Check: "checkout", Target: moved, Status: contract.CheckStatusOk},
		{Check: "remote", Target: "main", Status: contract.CheckStatusOk},
		{Check: "forge-repo", Target: "taskqorg/prep-demo", Status: contract.CheckStatusOk},
	}, true)
	if got := byHost(readSetup())["h-ok"]; got.State != contract.ProjectSetupCheckStateReady || deref(got.ExecutionId) != recheck[0].ExecutionId() {
		t.Fatalf("new environment did not acquire fresh proof: %+v", got)
	}
	checkPlacement("")

}

func TestProjectPreparationReviewDefectClasses(t *testing.T) {
	// F1 & F7: commandMatchesProject invalidates stale readiness on added secondary repo or changed checkoutPath.
	cfgOne := preparationSettings{
		Repos:        []contract.ProjectRepo{{Id: ptr("a"), Remote: ptr("https://github.com/taskqorg/a.git")}},
		Environments: []projectEnvironment{{HostID: "h1", CheckoutPath: "/home/fleet-agent/projects/p1"}},
	}
	cfgTwo := preparationSettings{
		Repos: []contract.ProjectRepo{
			{Id: ptr("a"), Remote: ptr("https://github.com/taskqorg/a.git")},
			{Id: ptr("b"), Remote: ptr("https://github.com/taskqorg/b.git")},
		},
		Environments: []projectEnvironment{{HostID: "h1", CheckoutPath: "/home/fleet-agent/projects/p1"}},
	}
	cfgMoved := preparationSettings{
		Repos:        cfgOne.Repos,
		Environments: []projectEnvironment{{HostID: "h1", CheckoutPath: "/home/fleet-agent/projects/p1-moved"}},
	}
	readyPayloadOne := jsonBytes(doc{"payload": doc{"project": doc{
		"repos":        []doc{{"remote": "https://github.com/taskqorg/a.git"}},
		"environments": []doc{{"hostId": "h1", "checkoutPath": "/home/fleet-agent/projects/p1"}},
	}}})
	prepPayloadOne := jsonBytes(doc{"payload": doc{
		"projectId":    "p1",
		"repo":         doc{"remote": "https://github.com/taskqorg/a.git"},
		"checkoutPath": "/home/fleet-agent/projects/p1",
	}})
	for _, tc := range []struct {
		name string
		kind string
		raw  json.RawMessage
		cfg  preparationSettings
		want bool
	}{
		{"matching readiness", "readiness", readyPayloadOne, cfgOne, true},
		{"F1 added secondary repo invalidates readiness", "readiness", readyPayloadOne, cfgTwo, false},
		{"F7 changed checkoutPath invalidates readiness", "readiness", readyPayloadOne, cfgMoved, false},
		{"F7 changed checkoutPath invalidates prepare-checkout", string(contract.CommandKindPrepareCheckout), prepPayloadOne, cfgMoved, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := commandMatchesProject(tc.kind, tc.raw, tc.cfg, "h1"); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}

	// F2, F4, F5, F6, F7 (offline->reconnect), F8 (online host past 2m grace) end-to-end against coordinator.
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	h1Hdr := map[string]string{"Authorization": "Bearer " + e.registerHost(t, "h1")}
	h2Hdr := map[string]string{"Authorization": "Bearer " + e.registerHost(t, "h2")}
	poll := func(host string, hdr map[string]string) []contract.Command {
		t.Helper()
		var out struct {
			Commands []contract.Command `json:"commands"`
		}
		code, body := e.callJSON(t, "POST", "/api/hosts/poll", doc{
			"hostId":       host,
			"capabilities": []string{string(contract.CapabilityPrepareCheckoutV1)},
		}, hdr)
		if code != http.StatusOK {
			t.Fatalf("poll %s: %d %s", host, code, body)
		}
		if err := json.Unmarshal(jsonBytes(body), &out); err != nil {
			t.Fatal(err)
		}
		return out.Commands
	}
	poll("h1", h1Hdr)
	poll("h2", h2Hdr)

	const pid = "prep-defects"
	// Create project with default execution.forge: false (F2).
	e.opInto(t, "project_create", doc{
		"id":        pid,
		"requestId": "prep-defects-create",
		"content": doc{
			"settings": doc{
				"id":           pid,
				"name":         "Prep Defects",
				"contextFiles": []string{},
				"repos":        []doc{{"id": "main", "remote": "https://github.com/taskqorg/prep-defects.git", "forge": "github"}},
			},
			"contextFiles": []doc{},
		},
	}, owner, &struct{}{})

	c1 := poll("h1", h1Hdr)
	c2 := poll("h2", h2Hdr)
	if len(c1) != 1 || len(c2) != 1 {
		t.Fatalf("expected 1 prepare-checkout per host, got h1=%d h2=%d", len(c1), len(c2))
	}

	sendReceipt := func(host string, hdr map[string]string, body doc) {
		t.Helper()
		if code, resp := e.callJSON(t, "POST", "/api/hosts/receipts", body, hdr); code != http.StatusOK {
			t.Fatalf("receipt %s: %d %s", host, code, resp)
		}
	}
	sendReadiness := func(host string, hdr map[string]string, cmd contract.Command, checks []contract.ReadinessCheck, ok bool) {
		t.Helper()
		if code, resp := e.callJSON(t, "POST", "/api/hosts/events", doc{
			"hostId":      host,
			"executionId": cmd.ExecutionId(),
			"events": []doc{{
				"id":        cmd.Id() + "-0",
				"seq":       0,
				"type":      string(contract.FleetEventTypeReadiness),
				"timestamp": nowMs(),
				"data":      contract.Readiness{HostId: host, Ok: ok, Checks: checks},
			}},
		}, hdr); code != http.StatusOK {
			t.Fatalf("events %s: %d %s", host, code, resp)
		}
		st := "completed"
		if !ok {
			st = "failed"
		}
		sendReceipt(host, hdr, doc{"hostId": host, "commandId": cmd.Id(), "executionId": cmd.ExecutionId(), "status": st})
	}

	// F5: h1 fails prepare-checkout with checkout-origin-mismatch, yet follow-up readiness sees .git ok + unknown forge-merge (F4) + failed tool:node (F6).
	sendReceipt("h1", h1Hdr, doc{
		"hostId":      "h1",
		"commandId":   c1[0].Id(),
		"executionId": c1[0].ExecutionId(),
		"status":      "failed",
		"error":       "checkout-origin-mismatch",
	})
	r1 := poll("h1", h1Hdr)
	if len(r1) != 1 {
		t.Fatalf("expected readiness on h1, got %+v", r1)
	}
	sendReadiness("h1", h1Hdr, r1[0], []contract.ReadinessCheck{
		{Check: "checkout", Target: "/home/fleet-agent/projects/" + pid, Status: contract.CheckStatusOk},
		{Check: "remote", Target: "main", Status: contract.CheckStatusOk},
		{Check: "forge-repo", Target: "taskqorg/" + pid, Status: contract.CheckStatusFailed, Reason: ptr("forge-repository-not-granted")},
		{Check: "forge-merge", Target: "taskqorg/" + pid + "@main", Status: contract.CheckStatusUnknown, Reason: ptr("unknown: observe the App publisher on its configured host")},
		{Check: "tool:node", Target: "codex-1", Status: contract.CheckStatusFailed, Reason: ptr("coding-tool-unready")},
	}, false)

	// F8: while h2 is STILL online and active even past 2 minutes, no owner question opens yet.
	if err := e.app.store.Write(t.Context(), nil, nil, func(q *Request) error {
		_, err := q.tx.Exec(q.ctx(), "UPDATE execution SET updated_at = now() - interval '5 minutes', started_at = now() - interval '5 minutes' WHERE id = $1", c2[0].ExecutionId())
		if err != nil {
			return err
		}
		return reconcileProjectPreparationQuestion(q, pid)
	}); err != nil {
		t.Fatal(err)
	}
	var qHist struct {
		Questions []struct {
			ID    string `json:"id"`
			Class string `json:"class"`
			State string `json:"state"`
			Text  string `json:"text"`
		} `json:"questions"`
	}
	e.opInto(t, "question_history", doc{"projectId": pid}, owner, &qHist)
	if len(qHist.Questions) != 0 {
		t.Fatalf("F8: wave should remain active while h2 is online, got questions %+v", qHist.Questions)
	}

	// Finish h2 cleanly -> wave settles -> F2 raises owner_action for forge-repo on h1, F4 does NOT mention merge permission.
	sendReceipt("h2", h2Hdr, doc{
		"hostId":           "h2",
		"commandId":        c2[0].Id(),
		"executionId":      c2[0].ExecutionId(),
		"status":           "completed",
		"preparedCheckout": "/home/fleet-agent/projects/" + pid,
	})
	r2 := poll("h2", h2Hdr)
	sendReadiness("h2", h2Hdr, r2[0], []contract.ReadinessCheck{
		{Check: "checkout", Target: "/home/fleet-agent/projects/" + pid, Status: contract.CheckStatusOk},
		{Check: "remote", Target: "main", Status: contract.CheckStatusOk},
		{Check: "forge-repo", Target: "taskqorg/" + pid, Status: contract.CheckStatusOk},
	}, true)

	e.opInto(t, "question_history", doc{"projectId": pid}, owner, &qHist)
	if len(qHist.Questions) != 1 {
		t.Fatalf("F2: expected 1 owner_action question, got %+v", qHist.Questions)
	}
	qText := qHist.Questions[0].Text
	if !strings.Contains(qText, "FLEET_FORGE_REPOSITORIES") {
		t.Fatalf("F2: expected FLEET_FORGE_REPOSITORIES in question, got %s", qText)
	}
	if strings.Contains(qText, "merge permission") {
		t.Fatalf("F4: unknown forge-merge must not ask for merge permission, got %s", qText)
	}

	var status contract.ProjectReadinessReply
	e.opInto(t, "project_readiness", doc{"projectId": pid, "mode": "status"}, owner, &status)
	byHost := map[string]contract.ProjectSetupHost{}
	for _, h := range status.Setup.Hosts {
		byHost[h.HostId] = h
	}
	if byHost["h1"].Checkout != contract.ProjectSetupCheckStateBlocked {
		t.Fatalf("F5: failed prepare-checkout must stay blocked, got %+v", byHost["h1"])
	}
	if !strings.Contains(strings.Join(byHost["h1"].Missing, " | "), "tool:node") {
		t.Fatalf("F6: failed tool:node must appear in missing[], got %+v", byHost["h1"].Missing)
	}
	if byHost["h2"].State != contract.ProjectSetupCheckStateReady {
		t.Fatalf("expected h2 ready, got %+v", byHost["h2"])
	}

	// F7: simulate h2 going offline and reconnecting -> old receipt is stale, h2 reads unknown until rechecked.
	if err := e.app.store.Write(t.Context(), nil, nil, func(q *Request) error {
		_, err := q.tx.Exec(q.ctx(), "UPDATE host_observation SET last_seen_at = now() - interval '10 minutes' WHERE id = 'h2'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	e.app.pollMu.Lock()
	delete(e.app.heartbeats, "h2")
	e.app.pollMu.Unlock()
	poll("h2", h2Hdr)
	e.opInto(t, "project_readiness", doc{"projectId": pid, "mode": "status"}, owner, &status)
	for _, h := range status.Setup.Hosts {
		if h.HostId == "h2" && h.State != contract.ProjectSetupCheckStateUnknown {
			t.Fatalf("F7: reconnected h2 must read unknown without fresh check, got %+v", h)
		}
	}
}

func TestProjectPreparationUnknownChecksStayReady(t *testing.T) {
	for _, tc := range []struct {
		name          string
		extraCheck    *contract.ReadinessCheck
		emitReadiness bool
		readinessOk   bool
		wantState     contract.ProjectSetupCheckState
		wantMissing   int
		wantOwnerAsk  bool
	}{
		{
			name:          "unknown forge-merge with all other checks ok reads ready",
			extraCheck:    &contract.ReadinessCheck{Check: "forge-merge", Target: "taskqorg/u@main", Status: contract.CheckStatusUnknown, Reason: ptr("unknown: observe the App publisher on its configured host")},
			emitReadiness: true,
			readinessOk:   false,
			wantState:     contract.ProjectSetupCheckStateReady,
			wantMissing:   0,
			wantOwnerAsk:  false,
		},
		{
			name:          "unknown forge-pipeline with all other checks ok reads ready",
			extraCheck:    &contract.ReadinessCheck{Check: "forge-pipeline", Target: "gitlab.example/g/u@main", Status: contract.CheckStatusUnknown, Reason: ptr("GitLab pipeline merge policy unavailable")},
			emitReadiness: true,
			readinessOk:   false,
			wantState:     contract.ProjectSetupCheckStateReady,
			wantMissing:   0,
			wantOwnerAsk:  false,
		},
		{
			name:          "failed forge-merge blocks and raises owner_action",
			extraCheck:    &contract.ReadinessCheck{Check: "forge-merge", Target: "taskqorg/u@main", Status: contract.CheckStatusFailed, Reason: ptr("forge-permission-denied: actor lacks merge permission")},
			emitReadiness: true,
			readinessOk:   false,
			wantState:     contract.ProjectSetupCheckStateMissing,
			wantMissing:   1,
			wantOwnerAsk:  true,
		},
		{
			name:          "failed tool check blocks without ready",
			extraCheck:    &contract.ReadinessCheck{Check: "tool:node", Target: "codex-1", Status: contract.CheckStatusFailed, Reason: ptr("coding-tool-unready")},
			emitReadiness: true,
			readinessOk:   false,
			wantState:     contract.ProjectSetupCheckStateBlocked,
			wantMissing:   1,
			wantOwnerAsk:  false,
		},
		{
			name:          "failed readiness receipt without readiness event stays blocked",
			extraCheck:    nil,
			emitReadiness: false,
			readinessOk:   false,
			wantState:     contract.ProjectSetupCheckStateBlocked,
			wantMissing:   0,
			wantOwnerAsk:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			owner := e.ownerHeaders()
			hdr := map[string]string{"Authorization": "Bearer " + e.registerHost(t, "h1")}
			poll := func() []contract.Command {
				t.Helper()
				var out struct {
					Commands []contract.Command `json:"commands"`
				}
				code, body := e.callJSON(t, "POST", "/api/hosts/poll", doc{
					"hostId":       "h1",
					"capabilities": []string{string(contract.CapabilityPrepareCheckoutV1)},
				}, hdr)
				if code != http.StatusOK {
					t.Fatalf("poll: %d %s", code, body)
				}
				if err := json.Unmarshal(jsonBytes(body), &out); err != nil {
					t.Fatal(err)
				}
				return out.Commands
			}
			poll()

			const pid = "prep-unknown"
			e.opInto(t, "project_create", doc{
				"id":        pid,
				"requestId": "prep-unknown-create",
				"content": doc{
					"settings": doc{
						"id":           pid,
						"name":         "Prep Unknown",
						"contextFiles": []string{},
						"repos":        []doc{{"id": "main", "remote": "https://github.com/taskqorg/prep-unknown.git", "forge": "github"}},
						"execution":    doc{"forge": true},
					},
					"contextFiles": []doc{},
				},
			}, owner, &struct{}{})

			prep := poll()
			if len(prep) != 1 {
				t.Fatalf("expected 1 prepare-checkout, got %d", len(prep))
			}
			if code, resp := e.callJSON(t, "POST", "/api/hosts/receipts", doc{
				"hostId":           "h1",
				"commandId":        prep[0].Id(),
				"executionId":      prep[0].ExecutionId(),
				"status":           "completed",
				"preparedCheckout": "/home/fleet-agent/projects/" + pid,
			}, hdr); code != http.StatusOK {
				t.Fatalf("prep receipt: %d %s", code, resp)
			}

			ready := poll()
			if len(ready) != 1 || ready[0].Kind() != "readiness" {
				t.Fatalf("expected 1 readiness command, got %+v", ready)
			}
			if tc.emitReadiness {
				checks := []contract.ReadinessCheck{
					{Check: "checkout", Target: "/home/fleet-agent/projects/" + pid, Status: contract.CheckStatusOk},
					{Check: "remote", Target: "main", Status: contract.CheckStatusOk},
					{Check: "forge-repo", Target: "taskqorg/" + pid, Status: contract.CheckStatusOk},
					{Check: "forge", Target: "h1", Status: contract.CheckStatusOk},
				}
				if tc.extraCheck != nil {
					checks = append(checks, *tc.extraCheck)
				}
				if code, resp := e.callJSON(t, "POST", "/api/hosts/events", doc{
					"hostId":      "h1",
					"executionId": ready[0].ExecutionId(),
					"events": []doc{{
						"id":        ready[0].Id() + "-0",
						"seq":       0,
						"type":      string(contract.FleetEventTypeReadiness),
						"timestamp": nowMs(),
						"data":      contract.Readiness{HostId: "h1", Ok: tc.readinessOk, Checks: checks},
					}},
				}, hdr); code != http.StatusOK {
					t.Fatalf("readiness event: %d %s", code, resp)
				}
			}
			st := "completed"
			if !tc.readinessOk {
				st = "failed"
			}
			if code, resp := e.callJSON(t, "POST", "/api/hosts/receipts", doc{
				"hostId":      "h1",
				"commandId":   ready[0].Id(),
				"executionId": ready[0].ExecutionId(),
				"status":      st,
			}, hdr); code != http.StatusOK {
				t.Fatalf("readiness receipt: %d %s", code, resp)
			}

			var status contract.ProjectReadinessReply
			e.opInto(t, "project_readiness", doc{"projectId": pid, "mode": "status"}, owner, &status)
			if len(status.Setup.Hosts) != 1 {
				t.Fatalf("expected 1 host, got %+v", status.Setup.Hosts)
			}
			got := status.Setup.Hosts[0]
			if got.State != tc.wantState || len(got.Missing) != tc.wantMissing {
				t.Fatalf("got state=%s missing=%v, want state=%s missing=%d", got.State, got.Missing, tc.wantState, tc.wantMissing)
			}

			var qHist struct {
				Questions []struct {
					ID string `json:"id"`
				} `json:"questions"`
			}
			e.opInto(t, "question_history", doc{"projectId": pid}, owner, &qHist)
			if (len(qHist.Questions) > 0) != tc.wantOwnerAsk {
				t.Fatalf("owner question count=%d, wantOwnerAsk=%v", len(qHist.Questions), tc.wantOwnerAsk)
			}
		})
	}
}
