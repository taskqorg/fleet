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
}
