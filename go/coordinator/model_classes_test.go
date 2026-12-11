package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// A queued run can still reference the coding revision that contained Hydrogen Low.
func TestCodingPreferenceSkipsRoutineModelInPinnedClass(t *testing.T) {
	class, err := contract.ParseModelClass([]byte(`{"id":"coding","candidates":[
		{"harness":"codex","model":"gpt-6.2-sol","effort":"medium"},
		{"harness":"antigravity","model":"gemini-4-hydrogen-low"},
		{"harness":"claude","model":"sonnet"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	settings := contract.PersonSettings{HarnessPreferences: map[string]contract.BalancePreferenceSetting{
		"antigravity": {Value: contract.BalancePreferencePrefer},
	}}
	ordered := orderedModelCandidates(class, settings, 0)
	if len(ordered) != 2 || ordered[0].Model != "gpt-6.2-sol" || ordered[1].Model != "sonnet" {
		t.Fatalf("ordinary coding order: %+v", ordered)
	}
}

// B5/B6: preferences can steer each coding tier and task scope controls access to routine models.
func TestCodingModelClassPlacement(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	var class contract.DefinitionGetReply
	e.opInto(t, "definition_get", doc{"kind": "model-class", "id": "coding"}, h, &class)
	if class.Path != "config/model-classes/coding.json" || class.Content.ModelClass == nil {
		t.Fatalf("coding class did not reconcile: %+v", class)
	}
	var draft contract.DefinitionDraftPutReply
	e.opInto(t, "definition_draft_put", doc{"kind": "model-class", "id": "coding", "baseRevision": class.Revision,
		"content": class.Content}, h, &draft)
	var own, other contract.DefinitionGetReply
	readback := doc{"kind": "model-class", "id": "coding"}
	e.opInto(t, "definition_get", readback, h, &own)
	if own.Draft == nil || own.Draft.BaseRevision != class.Head || own.Text != class.Text {
		t.Fatal("the owner's draft metadata must accompany the saved head")
	}
	otherHeaders := e.ownerHeaders()
	otherHeaders["X-Fleet-Person"] = "agents@trial.test"
	e.opInto(t, "definition_get", readback, otherHeaders, &other)
	if other.Draft != nil || other.Text != class.Text {
		t.Fatal("another architect must see only the saved definition")
	}

	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "balance-fixture", "id": "balance-fixture", "content": doc{
		"settings": doc{"id": "balance-fixture", "name": "Model class placement fixture",
			"roles": doc{"worker": "coding-worker"}, "contextFiles": []string{"rules.md"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented placement fixture."}},
	}}, h, &project)

	// The standard tier's model per harness. Antigravity's routine model stays in the routine tier only.
	const routineAntigravity = "gemini-4-hydrogen-low"
	models := map[string]string{
		"codex": "gpt-6.2-sol", "claude": "sonnet", "antigravity": "gemini-4-neon-medium",
	}
	secrets := map[string]string{}
	poll := func(t *testing.T, host string, capabilities ...contract.Capability) {
		t.Helper()
		request := contract.PollRequest{HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad()}
		for _, c := range capabilities {
			request.Capabilities = append(request.Capabilities, string(c))
		}
		code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, request, map[string]string{"Authorization": "Bearer " + secrets[host]})
		if code != 200 {
			t.Fatalf("poll %s: %d %v", host, code, body)
		}
	}
	for harness, model := range models {
		if harness == "antigravity" {
			model = routineAntigravity // the login does not offer the standard model until the subtest below adds it
		}
		host := harness + "-test-host"
		secrets[host] = e.registerHost(t, host)
		poll(t, host, contract.CapabilityStartAccessV1, contract.CapabilityAntigravitySandboxWriteV1)
		binding := doc{"hostId": host, "binding": harness + "-test-login", "readiness": "ready", "models": []string{model}}
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
		 VALUES ($1,$1,$2,$3,'all',$4)`, harness+"-test-account", harness, testOwnerEmail, jsonBytes(doc{"bindings": []doc{binding}}))
	}
	assertStart := func(t *testing.T, id, want, model, native string) []candidate {
		t.Helper()
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
		var decision contract.RouteDecisionsReply
		e.opInto(t, "route_decisions", doc{"executionId": id}, h, &decision)
		if len(decision.Decisions) == 0 {
			t.Fatal("route decision missing")
		}
		route := decision.Decisions[len(decision.Decisions)-1]
		var winner candidate
		if err := json.Unmarshal(route.Winner, &winner); err != nil {
			t.Fatal(err)
		}
		if winner.Harness != want || winner.Model != model || winner.Host != want+"-test-host" {
			t.Fatalf("winner %+v, want %s/%s; candidates %s", winner, want, model, route.Candidates)
		}
		var payload, session []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT c.payload->'payload', s.payload
		 FROM command c JOIN session s ON s.id=c.session_id WHERE c.execution_id=$1 AND c.kind='start'`, id).Scan(&payload, &session); err != nil {
			t.Fatal(err)
		}
		var command contract.StartPayload
		if err := json.Unmarshal(payload, &command); err != nil {
			t.Fatal(err)
		}
		if deref(command.Harness) != want || deref(command.Model) != model || deref(command.Account) != want+"-test-login" || deref(command.NativeSessionId) != native {
			t.Fatalf("start command did not use the selected model and binding: %s", payload)
		}
		if want == "antigravity" {
			profile, err := contract.ParseProfile(jsonBytes(command.AgentConfig))
			if err != nil || profile.Settings == nil || !isTrue(profile.Settings.Sandbox) ||
				profile.Settings.Mode == nil || *profile.Settings.Mode != contract.AntigravityModeAcceptEdits {
				t.Fatalf("Antigravity did not receive write-capable settings: %+v, %v", profile.Settings, err)
			}
		}
		var stored agentSession
		if err := json.Unmarshal(session, &stored); err != nil {
			t.Fatal(err)
		}
		p, _ := stored.profile()
		if stored.ModelBinding == nil || stored.ModelBinding.Class.Revision != class.Revision || p.Harness != want || p.Model != model {
			t.Fatal("session did not retain the resolved pair and pinned class revision")
		}
		var candidates []candidate
		if err := json.Unmarshal(route.Candidates, &candidates); err != nil {
			t.Fatal(err)
		}
		return candidates
	}

	start := func(t *testing.T, request, profile, want string) (contract.SessionStartReply, []candidate) {
		t.Helper()
		var session contract.SessionStartReply
		e.opInto(t, "session_start", doc{"projectId": "balance-fixture", "profileId": profile,
			"requestId": request, "text": "Run the invented coding placement fixture."}, h, &session)
		id, _ := jsonText(session.ExecutionId)
		return session, assertStart(t, id, want, models[want], "")
	}

	t.Run("Antigravity is a standard candidate and Hydrogen Low stays routine", func(t *testing.T) {
		var compatibility contract.AgentCompatibilityReply
		e.opInto(t, "agent_compatibility", doc{"id": "coding-worker"}, h, &compatibility)
		pairs := []string{}
		for _, row := range compatibility.Rows {
			pairs = append(pairs, string(row.Harness)+"/"+row.Model)
		}
		if !slices.Equal(pairs, []string{"codex/" + models["codex"], "claude/" + models["claude"], "antigravity/" + models["antigravity"]}) {
			t.Fatalf("ordinary coding candidates: %v", pairs)
		}
		if code, body := e.callJSON(t, "POST", "/api/ops/balance_set", doc{
			"item": doc{"kind": "host", "id": "antigravity-test-host"}, "field": "intake", "value": "prefer",
		}, h); code != 400 {
			t.Fatalf("balance_set accepted a preference value as host intake: %d %v", code, body)
		}
		start(t, "balance-default", "coding-worker", "codex")

		var preference contract.BalanceSetReply
		until := nowMs() + time.Hour.Milliseconds()
		e.opInto(t, "balance_set", doc{"item": doc{"kind": "harness", "id": "antigravity"}, "field": "preference",
			"value": "prefer", "until": until, "reason": "Invented routing fixture"}, h, &preference)
		if preference.ChangeId == nil || preference.Effective != contract.BalancePreferencePrefer {
			t.Fatalf("preference was not audited: %+v", preference)
		}
		p := balancePreferenceValue(preference.Setting)
		if p.Until == nil || *p.Until != until || effectivePreference(p, until) != contract.BalancePreferenceDefault {
			t.Fatalf("temporary preference did not retain its expiry and fallback: %+v", p)
		}
		// The preferred login offers only the routine model: the standard candidate is skipped, never the routine model
		// in its place, and the run starts on the next candidate.
		_, skipped := start(t, "balance-preferred-unoffered", "coding-worker", "codex")
		if !slices.ContainsFunc(skipped, func(c candidate) bool {
			return c.Harness == "antigravity" && c.Model == models["antigravity"] && strings.Contains(c.Skipped, "does not offer "+models["antigravity"])
		}) || slices.ContainsFunc(skipped, func(c candidate) bool { return c.Model == routineAntigravity }) {
			t.Fatalf("the unoffered standard model was not skipped: %+v", skipped)
		}
		lifecycleSQL(t, e, `UPDATE managed_account SET payload=jsonb_set(payload, '{bindings,0,models}', $2::jsonb) WHERE id=$1`,
			"antigravity-test-account", jsonBytes([]string{routineAntigravity, models["antigravity"]}))
		_, standard := start(t, "balance-preferred", "coding-worker", "antigravity")
		if slices.ContainsFunc(standard, func(c candidate) bool { return c.Model == routineAntigravity }) {
			t.Fatalf("ordinary coding offered the routine model: %+v", standard)
		}
		// Give both directors equivalent access to the same invented subscriptions.
		lifecycleSQL(t, e, `UPDATE managed_account
			SET payload=jsonb_set(payload, '{take}', '{"projects":["balance-fixture"]}')
			WHERE id IN ('antigravity-test-account', 'codex-test-account', 'claude-test-account')`)
		t.Cleanup(func() {
			lifecycleSQL(t, e, `UPDATE managed_account SET payload=payload - 'take'
				WHERE id IN ('antigravity-test-account', 'codex-test-account', 'claude-test-account')`)
		})
		orders := func(cs []candidate) []string {
			var order []string
			for _, c := range cs {
				if !slices.Contains(order, c.Harness) {
					order = append(order, c.Harness)
				}
			}
			return order
		}
		var otherSession contract.SessionStartReply
		e.opInto(t, "session_start", doc{"projectId": "balance-fixture", "profileId": "coding-worker",
			"requestId": "balance-other-director", "text": "Run the invented coding placement fixture."}, otherHeaders, &otherSession)
		otherID, _ := jsonText(otherSession.ExecutionId)
		var sharedPreview contract.BalanceSetReply
		e.opInto(t, "balance_set", doc{"item": doc{"kind": "harness", "id": "antigravity"}, "field": "preference",
			"value": "avoid", "dryRun": true}, h, &sharedPreview)
		if !slices.ContainsFunc(sharedPreview.Preview, func(p contract.BalancePreview) bool {
			return p.ExecutionId == otherID && p.Before != nil && p.After != nil &&
				deref(p.Before.Harness) == "antigravity" && deref(p.After.Harness) == "codex"
		}) {
			t.Fatalf("installation preview missed the other director: %+v", sharedPreview)
		}
		otherOrder := orders(assertStart(t, otherID, "antigravity", models["antigravity"], ""))
		if want := orders(standard); !slices.Equal(otherOrder, want) || len(want) == 0 || want[0] != "antigravity" {
			t.Fatalf("candidate orders differ across directors: owner %v, other %v", want, otherOrder)
		}
		var view contract.BalanceViewReply
		e.opInto(t, "balance_view", doc{"project": "balance-fixture"}, h, &view)
		// Antigravity is preferred now: preferring it again changes nothing, returning it to default puts Codex first.
		if view.StageOne == nil || !slices.ContainsFunc(view.StageOne.Agents, func(agent contract.BalanceStageOneAgent) bool {
			c := agent.CodingPreferences
			return agent.Id == "antigravity" && agent.Until != nil && *agent.Until == until && isTrue(agent.CanEdit) &&
				agent.EffectivePreference != nil && deref(agent.EffectivePreference.Source) == "inherited" &&
				c != nil && c.Prefer.Model == models["antigravity"] && !c.Prefer.ChangesOrder &&
				c.Default.Model == models["codex"] && c.Default.ChangesOrder
		}) || !slices.ContainsFunc(view.StageOne.Agents, func(agent contract.BalanceStageOneAgent) bool {
			return agent.Id == "claude" && agent.CodingPreferences != nil &&
				agent.CodingPreferences.Prefer.Model == models["claude"] && agent.CodingPreferences.Prefer.ChangesOrder
		}) {
			t.Fatalf("ordinary coding preference previews: %+v", view.StageOne)
		}
		var task contract.TaskCreateReply
		e.opInto(t, "task_create", doc{"projectId": "balance-fixture", "title": "Docs only: Update fixture", "held": false}, h, &task)
		var session contract.SessionStartReply
		e.opInto(t, "session_start", doc{"taskId": task.Id, "projectId": "balance-fixture", "profileId": "coding-worker",
			"requestId": "balance-routine", "text": "Run the invented routine fixture."}, h, &session)
		routineID, _ := jsonText(session.ExecutionId)
		assertStart(t, routineID, "antigravity", routineAntigravity, "")

		item := doc{"kind": "harness", "id": "antigravity"}
		e.opInto(t, "balance_set", doc{"item": item, "field": "preference", "value": "avoid"}, h, &preference)
		firstID, _ := jsonText(session.ExecutionId)
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', started_at=now(), ended_at=now() WHERE id=$1`, firstID)
		const native = "invented-antigravity-native-id"
		lifecycleSQL(t, e, `UPDATE session SET payload=payload || jsonb_build_object('nativeSessionId', $2::text) WHERE id=$1`, session.SessionId, native)
		var next struct {
			ExecutionID string `json:"executionId"`
		}
		e.opInto(t, "message_send", doc{"sessionId": session.SessionId, "requestId": "balance-continuation",
			"text": "Continue the invented coding fixture."}, h, &next)
		assertStart(t, next.ExecutionID, "antigravity", routineAntigravity, native)
		e.opInto(t, "balance_set", doc{"item": doc{"kind": "harness", "id": "claude"}, "field": "preference", "value": "prefer"}, h, &preference)
		start(t, "balance-standard-preferred", "coding-worker", "claude")
	})

	t.Run("preview leaves queue, settings and audit untouched", func(t *testing.T) {
		var run contract.SessionStartReply
		e.opInto(t, "session_start", doc{"projectId": "balance-fixture", "profileId": "coding-worker",
			"requestId": "balance-preview", "text": "Run the invented preview fixture."}, h, &run)
		id, _ := jsonText(run.ExecutionId)
		request := doc{"item": doc{"kind": "host", "id": "claude-test-host"}, "field": "intake",
			"value": "out", "until": nowMs() + hourMs, "reason": "Invented preview fixture", "dryRun": true}
		gen := e.app.currentDispatchReqGen()
		var preview contract.BalanceSetReply
		e.opInto(t, "balance_set", request, h, &preview)
		if preview.ChangeId != nil || len(preview.Preview) != 1 || preview.Preview[0].ExecutionId != id ||
			deref(preview.Preview[0].Before.HostId) != "claude-test-host" || deref(preview.Preview[0].After.HostId) != "codex-test-host" {
			t.Fatalf("unexpected preview: %+v", preview)
		}
		var hostID *string
		var audit int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT host_id,
		 (SELECT count(*) FROM audit_log WHERE target='host:claude-test-host' AND field='intake')
		 FROM execution WHERE id=$1`, id).Scan(&hostID, &audit); err != nil {
			t.Fatal(err)
		}
		if hostID != nil || audit != 0 || gen != e.app.currentDispatchReqGen() {
			t.Fatal("preview wrote a placement, audited a setting or woke dispatch")
		}
		delete(request, "dryRun")
		var change contract.BalanceSetReply
		e.opInto(t, "balance_set", request, h, &change)
		if change.ChangeId == nil || !sameJSON(jsonBytes(change.Preview), jsonBytes(preview.Preview)) {
			t.Fatalf("apply and preview differed: %+v vs %+v", change, preview)
		}
		var view contract.BalanceViewReply
		e.opInto(t, "balance_view", doc{"project": "balance-fixture"}, h, &view)
		if !slices.ContainsFunc(view.Queue, func(run contract.BalanceQueuedRun) bool {
			return run.Id == id && deref(run.ProjectId) == "balance-fixture" && run.At > 0
		}) {
			t.Fatalf("expected the queued run in the project balance view: %+v", view.Queue)
		}
		if !slices.ContainsFunc(view.Hosts, func(host contract.BalanceHost) bool {
			return host.Id == "claude-test-host" && host.Intake == "out" && isTrue(host.CanEdit) &&
				host.IntakeChange.Until != nil && deref(host.IntakeChange.Reason) == "Invented preview fixture"
		}) {
			t.Fatalf("temporary host intake missing: %+v", view.Hosts)
		}
		e.opInto(t, "balance_undo", doc{"change": *change.ChangeId}, h, &contract.BalanceUndoReply{})
		if code, _ := e.callJSON(t, "POST", "/api/ops/balance_undo", doc{"change": *change.ChangeId}, h); code != 409 {
			t.Fatalf("a stale undo returned %d", code)
		}
		assertStart(t, id, "claude", models["claude"], "")
	})

	t.Run("project only steers the queue and undo restores open placement", func(t *testing.T) {
		var run contract.SessionStartReply
		e.opInto(t, "session_start", doc{"projectId": "balance-fixture", "profileId": "coding-worker",
			"requestId": "balance-only", "text": "Run the invented restriction fixture."}, h, &run)
		id, _ := jsonText(run.ExecutionId)
		var change contract.BalanceSetReply
		e.opInto(t, "balance_set", doc{"item": doc{"kind": "project", "id": "balance-fixture"}, "field": "only",
			"value": doc{"hosts": []string{"codex-test-host"}, "subscriptions": []string{"codex-test-account"}}}, h, &change)
		if change.ChangeId == nil || len(change.Preview) != 1 || change.Preview[0].ExecutionId != id ||
			deref(change.Preview[0].After.HostId) != "codex-test-host" {
			t.Fatalf("project placement preview: %+v", change)
		}
		var view contract.BalanceViewReply
		e.opInto(t, "balance_view", doc{"project": "balance-fixture"}, h, &view)
		if len(view.Projects) != 1 || !slices.Equal(view.Projects[0].Only.Hosts, []string{"codex-test-host"}) || view.Projects[0].Change.SetAt == nil {
			t.Fatalf("project restriction readback: %+v", view.Projects)
		}
		assertStart(t, id, "codex", models["codex"], "")
		e.opInto(t, "balance_undo", doc{"change": *change.ChangeId}, h, &contract.BalanceUndoReply{})
		e.opInto(t, "balance_view", doc{"project": "balance-fixture"}, h, &view)
		if len(view.Projects) != 1 || len(view.Projects[0].Only.Hosts) != 0 || len(view.Projects[0].Only.Subscriptions) != 0 {
			t.Fatalf("undo left a project restriction: %+v", view.Projects)
		}
	})

	t.Run("subscription take rules preview, apply and undo", func(t *testing.T) {
		const id = "codex-test-account"
		request := doc{"item": doc{"kind": "subscription", "id": id}, "field": "take",
			"value": doc{"projects": []string{"balance-fixture"}}, "dryRun": true}
		read := func(want []string) {
			t.Helper()
			var view contract.BalanceViewReply
			e.opInto(t, "balance_view", doc{"project": "balance-fixture"}, h, &view)
			if !slices.ContainsFunc(view.Subscriptions, func(sub contract.BalanceSubscription) bool {
				return sub.Id == id && slices.Equal(sub.EditableTakeProjects, want) && sub.TakeChange != nil
			}) {
				t.Fatalf("unexpected take rule: %+v", view.Subscriptions)
			}
		}
		var preview contract.BalanceSetReply
		e.opInto(t, "balance_set", request, h, &preview)
		if preview.ChangeId != nil {
			t.Fatal("take preview wrote a change")
		}
		read(nil)
		delete(request, "dryRun")
		var applied contract.BalanceSetReply
		e.opInto(t, "balance_set", request, h, &applied)
		if applied.ChangeId == nil {
			t.Fatal("take rule was not journaled")
		}
		read([]string{"balance-fixture"})
		e.opInto(t, "balance_undo", doc{"change": *applied.ChangeId}, h, &contract.BalanceUndoReply{})
		read(nil)
	})

	t.Run("expiry restores the standing cap and audits it", func(t *testing.T) {
		until := nowMs() + hourMs
		var change contract.BalanceSetReply
		e.opInto(t, "balance_set", doc{"item": doc{"kind": "host", "id": "codex-test-host"}, "field": "cap", "value": 2, "until": until}, h, &change)
		if change.ChangeId == nil {
			t.Fatal("cap was not journaled")
		}
		if err := expireBalanceSettings(e.ctx, e.app, until); err != nil {
			t.Fatal(err)
		}
		var view contract.BalanceViewReply
		e.opInto(t, "balance_view", doc{"project": "balance-fixture"}, h, &view)
		if !slices.ContainsFunc(view.Hosts, func(host contract.BalanceHost) bool {
			return host.Id == "codex-test-host" && host.Cap == nil && deref(host.CapChange.Reason) == "Balance setting expired"
		}) {
			t.Fatalf("expiry did not restore and audit the standing cap: %+v", view.Hosts)
		}
	})

	t.Run("Antigravity placement in the standard tier", func(t *testing.T) {
		set := func(kind, id, field, value string) {
			t.Helper()
			e.opInto(t, "balance_set", doc{"item": doc{"kind": kind, "id": id}, "field": field, "value": value}, h, &contract.BalanceSetReply{})
		}
		skippedFor := func(candidates []candidate, harness, text string) bool {
			return slices.ContainsFunc(candidates, func(c candidate) bool {
				return c.Harness == harness && strings.Contains(c.Skipped, text)
			})
		}
		for _, harness := range []string{"codex", "claude", "antigravity"} {
			set("harness", harness, "preference", "default")
		}

		// The Antigravity host runs Antigravity only, so pausing the other two hosts leaves Codex and Claude no route.
		e.opInto(t, "hosts_update", doc{"id": "antigravity-test-host",
			"harnesses": doc{"codex": doc{"allowed": false}, "claude": doc{"allowed": false}}}, h, &contract.HostsUpdateReply{})

		// No preference: the third candidate takes the work when the first two cannot start.
		set("host", "codex-test-host", "intake", "out")
		set("host", "claude-test-host", "intake", "out")
		_, fallback := start(t, "antigravity-fallback", "coding-worker", "antigravity")
		if !skippedFor(fallback, "codex", "codex-test-host is Paused") || !skippedFor(fallback, "claude", "claude-test-host is Paused") ||
			slices.ContainsFunc(fallback, func(c candidate) bool { return c.Harness != "antigravity" && c.Skipped == "" }) {
			t.Fatalf("Codex and Claude were expected to be skipped: %+v", fallback)
		}
		set("host", "codex-test-host", "intake", "in")
		set("host", "claude-test-host", "intake", "in")

		// A preferred Antigravity still needs a host that can write in its sandbox and a login with a probed model list.
		set("harness", "antigravity", "preference", "prefer")
		poll(t, "antigravity-test-host", contract.CapabilityStartAccessV1)
		_, noWrite := start(t, "antigravity-no-sandbox-write", "coding-worker", "codex")
		if !skippedFor(noWrite, "antigravity", "sandbox write: unknown") {
			t.Fatalf("a host without the sandbox write capability was not skipped: %+v", noWrite)
		}
		poll(t, "antigravity-test-host", contract.CapabilityStartAccessV1, contract.CapabilityAntigravitySandboxWriteV1)
		lifecycleSQL(t, e, `UPDATE managed_account SET payload=payload #- '{bindings,0,models}' WHERE id=$1`, "antigravity-test-account")
		_, unprobed := start(t, "antigravity-unprobed", "coding-worker", "codex")
		if !skippedFor(unprobed, "antigravity", "has no probed model list") {
			t.Fatalf("a login without a probed model list was not skipped: %+v", unprobed)
		}

		// The rule is the standard tier's: routine work still starts on a login without a probed list.
		var routineTask contract.TaskCreateReply
		e.opInto(t, "task_create", doc{"projectId": "balance-fixture", "title": "Docs only: Unprobed routine fixture", "held": false}, h, &routineTask)
		var routine contract.SessionStartReply
		e.opInto(t, "session_start", doc{"taskId": routineTask.Id, "projectId": "balance-fixture", "profileId": "coding-worker",
			"requestId": "antigravity-unprobed-routine", "text": "Run the invented routine fixture."}, h, &routine)
		routineID, _ := jsonText(routine.ExecutionId)
		assertStart(t, routineID, "antigravity", routineAntigravity, "")

		// A run only the unprobed login could take waits. Its stall names the missing probe and what clears it, not a
		// setting, whether the login's skip is the run's wait reason (preferred) or ranks behind another skip (default).
		// An open Problem keeps its text, so each case starts with the cause closed.
		set("host", "codex-test-host", "intake", "out")
		set("host", "claude-test-host", "intake", "out")
		unprobedCause := "subscription:antigravity-test-account:model:" + models["antigravity"]
		var waiting contract.SessionStartReply
		e.opInto(t, "session_start", doc{"projectId": "balance-fixture", "profileId": "coding-worker",
			"requestId": "antigravity-unprobed-wait", "text": "Run the invented coding placement fixture."}, h, &waiting)
		waitingID, _ := jsonText(waiting.ExecutionId)
		stall := func(t *testing.T) (detail, text string) {
			t.Helper()
			lifecycleSQL(t, e, `UPDATE problem SET state='closed' WHERE cause=$1`, unprobedCause)
			if err := e.app.dispatchRun(e.ctx, ""); err != nil {
				t.Fatal(err)
			}
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'waitDetail',''),
			  coalesce((SELECT text FROM problem WHERE cause=$2 AND state='open'),'') FROM execution WHERE id=$1 AND host_id IS NULL`,
				waitingID, unprobedCause).Scan(&detail, &text); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(text, "has no probed model list") || !strings.Contains(text, unprobedModelFix) || strings.Contains(strings.ToLower(text), "change the setting") {
				t.Fatalf("stall text does not name the missing probe: %q", text)
			}
			return detail, text
		}
		// Antigravity is still preferred here: the unprobed login is the wait reason.
		if detail, _ := stall(t); !strings.Contains(detail, "has no probed model list, so Fleet cannot tell whether it offers "+models["antigravity"]) {
			t.Fatalf("the preferred unprobed login is not the wait reason: %q", detail)
		}
		set("harness", "antigravity", "preference", "default")
		if detail, _ := stall(t); detail == "" || strings.Contains(detail, "probed") {
			t.Fatalf("the default order waits on another skip first: %q", detail)
		}
		set("harness", "antigravity", "preference", "prefer")
		set("host", "codex-test-host", "intake", "in")
		set("host", "claude-test-host", "intake", "in")
		lifecycleSQL(t, e, `UPDATE managed_account SET payload=jsonb_set(payload, '{bindings,0,models}', $2::jsonb) WHERE id=$1`,
			"antigravity-test-account", jsonBytes([]string{routineAntigravity, models["antigravity"]}))

		// The harness preference decides between harnesses; a preferred Codex account orders Codex accounts only.
		set("subscription", "codex-test-account", "preference", "prefer")
		_, preferred := start(t, "antigravity-over-preferred-account", "coding-worker", "antigravity")
		if !slices.ContainsFunc(preferred, func(c candidate) bool { return c.Harness == "codex" && c.Skipped == "" }) {
			t.Fatalf("Codex was expected to stay eligible behind Antigravity: %+v", preferred)
		}
		set("subscription", "codex-test-account", "preference", "default")
		set("harness", "antigravity", "preference", "default")
	})

	t.Run("Codex-required profile stays on Codex", func(t *testing.T) {
		const profile = "balance-requires-codex"
		var created contract.DefinitionCreateReply
		e.opInto(t, "definition_create", doc{"kind": "agent", "id": profile, "message": "Invented required harness fixture",
			"content": doc{"agent": doc{"id": profile, "modelClass": "coding", "harness": "codex", "required": true,
				"instructions": "Run the placement fixture.", "mcpServers": []doc{}}}}, h, &created)
		_, candidates := start(t, "balance-required", profile, "codex")
		if !slices.ContainsFunc(candidates, func(c candidate) bool {
			return c.Harness == "claude" && c.Skipped == "profile requires codex"
		}) {
			t.Fatalf("the required harness skip was absent: %+v", candidates)
		}
	})
}

// B5: personal narrowing inherits installation settings for all other work.
// Check the operation boundary so a scoped caller cannot preview or edit the shared setting.
func TestInstallationBalancePreferenceScopes(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner, full, member := e.ownerHeaders(), e.ownerHeaders(), e.ownerHeaders()
	full["X-Fleet-Person"] = "agents@trial.test"
	member["X-Fleet-Person"] = "member@trial.test"
	item := doc{"kind": "model", "id": "sonnet"}
	request := doc{"item": item, "field": "preference", "value": "prefer", "dryRun": true}

	if code, _ := e.callJSON(t, "POST", "/api/ops/balance_set", request, member); code != 403 {
		t.Fatalf("preview of installation write by a scoped director returned %d", code)
	}
	var cursor contract.ChangesSinceReply
	e.opInto(t, "changes_since", doc{}, member, &cursor)
	checkSharedChange := func(receipt string) {
		t.Helper()
		var feed contract.ChangesSinceReply
		e.opInto(t, "changes_since", doc{"cursor": cursor.Cursor}, member, &feed)
		if !slices.ContainsFunc(feed.Changes, func(change contract.Change) bool {
			return change.Kind == "setting-change" && change.Id == receipt &&
				deref(change.SettingTarget) == installationBalanceTarget && slices.Contains(change.Touches, "balance_view")
		}) {
			t.Fatalf("scoped director's feed omitted the installation balance change: %+v", feed)
		}
		cursor.Cursor = feed.Cursor
	}
	delete(request, "dryRun")
	var shared contract.BalanceSetReply
	e.opInto(t, "balance_set", request, full, &shared)
	if shared.ChangeId == nil {
		t.Fatal("installation write lacks an audit receipt")
	}
	checkSharedChange(*shared.ChangeId)
	if code, _ := e.callJSON(t, "POST", "/api/ops/balance_undo", doc{"change": *shared.ChangeId}, member); code != 404 && code != 403 {
		t.Fatalf("undo of installation write by a scoped director returned %d", code)
	}
	e.opInto(t, "balance_set", doc{"item": doc{"kind": "harness", "id": "antigravity"}, "field": "preference",
		"scope": "personal", "value": "avoid"}, member, &contract.BalanceSetReply{})
	var memberView contract.BalanceViewReply
	e.opInto(t, "balance_view", doc{}, member, &memberView)
	if memberView.StageOne == nil || !slices.ContainsFunc(memberView.StageOne.Agents, func(agent contract.BalanceStageOneAgent) bool {
		p := agent.EffectivePreference
		return agent.Id == "antigravity" && agent.CanEdit != nil && !*agent.CanEdit &&
			agent.Value == "default" && p != nil && p.Value == contract.BalancePreferenceAvoid && deref(p.Source) == "personal"
	}) {
		t.Fatalf("scoped director must see both read-only installation preference and their own narrowing: %+v", memberView.StageOne)
	}

	check := func(headers map[string]string, source string, value contract.BalancePreference) {
		t.Helper()
		var view contract.BalanceViewReply
		e.opInto(t, "balance_view", doc{}, headers, &view)
		for _, class := range view.ModelClasses {
			if class.Id != "coding" {
				continue
			}
			for _, candidate := range class.Candidates {
				if candidate.Model == "sonnet" && candidate.ModelPreference.Value == value &&
					deref(candidate.ModelPreference.Source) == source {
					return
				}
			}
		}
		t.Fatalf("wanted sonnet preference %s from %s, got %+v", value, source, view.ModelClasses)
	}
	check(owner, "inherited", contract.BalancePreferencePrefer)
	check(full, "inherited", contract.BalancePreferencePrefer)
	checkMemberModel := func(source string, value contract.BalancePreference) {
		t.Helper()
		var view contract.BalanceViewReply
		e.opInto(t, "balance_view", doc{}, member, &view)
		p := view.ModelPreferences["sonnet"]
		if len(view.ModelClasses) != 0 || p.Value != value || deref(p.Source) != source {
			t.Fatalf("scoped read must expose %s/%s without the architect definitions: %+v", value, source, p)
		}
	}
	checkMemberModel("inherited", contract.BalancePreferencePrefer)
	request["scope"], request["value"] = "personal", "avoid"
	e.opInto(t, "balance_set", request, member, &contract.BalanceSetReply{})
	checkMemberModel("personal", contract.BalancePreferenceAvoid)

	request["scope"], request["value"] = "personal", "avoid"
	var personal contract.BalanceSetReply
	e.opInto(t, "balance_set", request, owner, &personal)
	check(owner, "personal", contract.BalancePreferenceAvoid)
	check(full, "inherited", contract.BalancePreferencePrefer)
	e.opInto(t, "balance_undo", doc{"change": *personal.ChangeId}, owner, &contract.BalanceUndoReply{})
	check(owner, "inherited", contract.BalancePreferencePrefer)

	delete(request, "scope")
	var avoid contract.BalanceSetReply
	e.opInto(t, "balance_set", request, owner, &avoid)
	request["scope"], request["value"] = "personal", "prefer"
	e.opInto(t, "balance_set", request, full, &personal)
	check(full, "inherited", contract.BalancePreferenceAvoid)
	var undone contract.BalanceUndoReply
	e.opInto(t, "balance_undo", doc{"change": *avoid.ChangeId}, full, &undone)
	checkSharedChange(undone.ChangeId)
	check(full, "personal", contract.BalancePreferencePrefer)
}
