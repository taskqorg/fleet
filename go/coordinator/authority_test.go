package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/mcpserve"
	"fleet/obs"
)

// L2 Authority: who may call an operation of each declared rule, answer a question, get a tool, or start work. The wrong
// role or an agent that answers for a person is the failure.
func TestAuthority(t *testing.T) {
	project, full, marked := "a", []personGrant{{Kind: "*"}}, true
	owner := &Person{Email: "owner@example.test", Owner: true, Roles: []string{"architect"}}
	service := &Person{Email: "site-agents", Roles: []string{"operator"}, AccessCommonName: "x.access", Grants: full}
	architect := &Person{Email: "architect@example.test", Roles: []string{"architect"}, Grants: []personGrant{{"project", "*"}}}
	operator := &Person{Email: "operator@example.test", Roles: []string{"operator"}, Grants: []personGrant{{"project", project}}}
	viewer := &Person{Email: "viewer@example.test", Roles: []string{"viewer"}, Grants: []personGrant{{"project", project}}}
	colleague := &Person{Email: "full@example.test", Roles: []string{"operator"}, Grants: full}
	people := &peopleSnapshot{byEmail: map[string]*Person{owner.Email: owner, service.Email: service, colleague.Email: colleague}}

	check := func(what string, got, want bool) {
		t.Helper()
		if got != want {
			t.Errorf("%s: allowed %t, want %t", what, got, want)
		}
	}

	callers := []*Person{owner, service, architect, operator, viewer, nil}
	for _, c := range []struct {
		op, body string
		allowed  []*Person
	}{
		{"connections_key_add", `{}`, []*Person{owner, service}},
		{"definition_publish", `{"kind":"skill"}`, []*Person{owner, service, architect}},
		{"project_update", `{"projectId":"a"}`, []*Person{owner, service, architect, operator}},
		{"project_update", `{"projectId":"b"}`, []*Person{owner, service, architect}},
		{"task_create", `{"projectId":"b"}`, []*Person{owner, service, architect}},
		{"project_view", `{"projectId":"a"}`, []*Person{owner, service, architect, operator, viewer}},
		{"project_view", `{"projectId":"b"}`, []*Person{owner, service, architect}},
		{"hosts_disk", `{"hostId":"a"}`, []*Person{owner, service, architect, operator, viewer}},
	} {
		for _, p := range callers {
			name := "no person"
			if p != nil {
				name = p.Email
			}
			check(c.op+" "+c.body+" by "+name, declaredAuth(&Request{person: p, body: json.RawMessage(c.body)}, c.op) == nil, slices.Contains(c.allowed, p))
		}
	}
	check("the service credential is the owner", service.Owner, false)
	// Subscription sign-in and code submission: only human owner or human holder, never a machine even when holder.
	machineHolder := &Person{Email: "fleet-machine-tight", AccessCommonName: "tight.access"}
	check("owner can sign in", canSignIn(&Request{person: owner}, accountRec{Holder: operator.Email}), true)
	check("human holder can sign in", canSignIn(&Request{person: operator}, accountRec{Holder: operator.Email}), true)
	check("other human cannot sign in", canSignIn(&Request{person: colleague}, accountRec{Holder: operator.Email}), false)
	check("machine with full access cannot sign in", canSignIn(&Request{person: service}, accountRec{Holder: operator.Email}), false)
	check("machine holder cannot sign in", canSignIn(&Request{person: machineHolder}, accountRec{Holder: machineHolder.Email}), false)

	// The design grant is a Fleet capability, independent of the caller's general role and membership.
	withoutGrant := `{"email":"operator@invented.test","roles":["operator"],"grants":[{"kind":"project","id":"fleet"}]}`
	withGrant := `{"email":"operator@invented.test","roles":["operator"],"grants":[{"kind":"project","id":"fleet"},{"kind":"design_select","id":"fleet"}]}`
	for _, c := range []struct {
		name, roster, project string
		want                  bool
	}{
		{"delegate", withGrant, "fleet", true},
		{"revoked", withoutGrant, "fleet", false},
		{"other project", withGrant, "other", false},
		{"no Fleet membership", strings.Replace(withGrant, `"project","id":"fleet"`, `"project","id":"other"`, 1), "fleet", false},
	} {
		p, err := personRow(json.RawMessage(c.roster))
		if err != nil {
			t.Errorf("%s: roster: %v", c.name, err)
			continue
		}
		check(c.name, maySelectDelegatedDesign(p, c.project), c.want)
		check(c.name+" full access", fullAccess(p), false)
	}

	// A refused Hub call without a stored reason is explained by Fleet's own status, and a 404 never says that a hidden
	// record exists. A stored reason comes first.
	for _, c := range []struct {
		status       int64
		reason       obs.DecisionReason
		cause, owner string
	}{
		{400, "", "input is invalid", "Calling agent"},
		{403, "", "no permission", "Project owner"},
		{404, "", "not found, or you may not see it", "Calling agent"},
		{404, obs.ReasonUnknown, "not found, or you may not see it", "Calling agent"},
		{409, "", "current state", "Calling agent"},
		{503, "", "did not answer", "Fleet"},
		{500, "", "recorded no reason", "Not classified"},
		{0, "", "recorded no reason", "Not classified"},
		{400, obs.ReasonPermission, "no permission", "Project owner"},
		{400, obs.ReasonUnknown, "recorded no reason", "Not classified"}, // Fleet's own failure is not the caller's input
	} {
		d := callData{Outcome: contract.CallOutcomeError, ErrorCode: ptr("tool-error"), Status: c.status}
		if c.reason != "" {
			d.HubDecision = &storedCallDecision{Decision: obs.Decision{Reason: c.reason}}
		}
		if got := hubFailureAdvice(d); !strings.Contains(got.cause, c.cause) || got.owner != c.owner {
			t.Errorf("a failed call with status %d and stored reason %q reads %q for %q", c.status, c.reason, got.cause, got.owner)
		}
	}

	// The stored code of a refusal names the refusing place or the error's own code, and never quotes the message.
	for want, err := range map[string]error{
		"authority_test.go:": fail(400, "Invented words of the caller"),
		"not-found":          fmt.Errorf("invented: %w", errNotFound),
		"invented-code":      failCode(409, "Invented words of the caller", "invented-code"),
		"invented-reason":    &HTTPError{Code: 409, Msg: "Invented words of the caller", Extra: reasonExtra{"invented-reason"}},
		"timeout":            context.DeadlineExceeded,
	} {
		if got := refusalReason(err); !strings.HasPrefix(got, want) || strings.Contains(got, "words") {
			t.Errorf("the code of %v is %q, want %q", err, got, want)
		}
	}

	// Questions. An agent with the owner's access is not the owner in person.
	run := Request{person: owner, agent: "execution:x"}
	outside := Request{person: owner, hubFleet: &hubFleetCall{}, hubProject: project}
	const site, design, budget, choice = `{"siteAccessKeys":["k"]}`, `{"designOffer":{}}`, `{"experimentId":"e","budget":{"usd":1}}`, `{"productChoice":{"options":["A","B"]}}`
	for _, c := range []struct {
		name, data string
		q          Request
		want       bool
	}{
		{"site access, the owner", site, Request{person: owner}, true},
		{"site access, another person with full access", site, Request{person: colleague}, false},
		{"site access, the owner's run", site, run, false},
		{"site access, the owner's outside agent", site, outside, false},
		{"design approval, an operator", design, Request{person: operator}, false},
		{"experiment budget, an operator", budget, Request{person: operator}, false},
		{"ordinary choice, an operator", choice, Request{person: operator}, true},
		{"ordinary choice, a viewer", choice, Request{person: viewer}, false},
		{"ordinary choice, the service credential", choice, Request{person: service}, true},
		{"ordinary choice, the owner's outside agent", choice, outside, true},
	} {
		c.q.peopleView = people
		row := db.Question{ID: "q", Kind: db.QuestionKindOperatorDecision, ProjectID: &project, Data: []byte(c.data)}
		check("answer "+c.name, questionAnswerAuthority(&c.q, row) == nil, c.want)
		if c.data == site {
			may, err := mayWithdrawQuestion(&c.q, row)
			check("withdraw "+c.name, may && err == nil, c.want)
		}
	}
	for authority, want := range map[contract.DeliveryAuthorityKind]bool{"project_grant": true, "product_decision": false} {
		_, _, _, err := deliveryAuthorityCopy("title", contract.DeliveryAuthorityDecision{Authority: authority, Check: "c", Diagnosis: "d",
			Attempts: "a", Uncertainty: "u", Waiting: "w", Recommendation: "Allow",
			Choices: []contract.DeliveryAuthorityChoice{{Label: "Allow", Consequence: "x", Grants: &marked}, {Label: "Keep", Consequence: "y"}}})
		check("an answer to a "+string(authority)+" question grants rights", err == nil, want)
	}

	check("a design is approved without a person", designChoiceAuthority(&Request{}), false)
	view := &Request{app: &App{}}
	view.app.publishPeople(map[string]*Person{"bot@invented.test": {Email: "bot@invented.test", AccessCommonName: "x.access"}, "p@invented.test": {Email: "p@invented.test"}})
	for login, want := range map[string]string{"bot@invented.test": "unnamed", "p@invented.test": "p", "site-agents": "unnamed", "youtrack": "Fleet"} {
		names, err := outsideActs(view, nil, nil, &login)
		by := personOr(&login, names, "task:t completed")
		check("accepted by "+login+" reads "+want, err == nil && deref(by) == want, true)
	}
	for _, c := range [][3]string{{"p@invented.test", "execution:x", "execution:x"}, {"site-agents", "execution:x", "execution:x"}, {"Fleet", "execution:x", "Fleet"}, {"fleet", "execution:x", "fleet"},
		{"p@invented.test", "fleet", "fleet"}, {"p@invented.test", "agent-connection:x/ms_1", "agent-connection:x/ms_1"},
		{"p@invented.test", "p@invented.test", "p@invented.test"}, {"p@invented.test", "", "p@invented.test"}} {
		check("a message of "+c[0]+" by "+c[1]+" is sent by "+c[2], senderOf(c[0], c[1]) == c[2], true)
	}
	pictures := &unsealedDesign{Note: "Invented"}
	told := unsealedDesignQuestion(db.Task{Title: "Invented"}, pictures, "unnamed") + unsealedDesignNotice(db.Question{ID: "q"}, pictures, "unnamed")
	check("a design choice names who made it, not the owner", strings.Count(told, "unnamed") == 3 && !strings.Contains(strings.ToLower(told), "owner"), true)

	// Adding a project: an outside agent changes no merge grant, and only full access takes a needed item away.
	before := json.RawMessage(`{"repos":[{"remote":"r"}]}`)
	check("an outside agent changes auto-merge", agentMaySaveProject(&outside, before, json.RawMessage(`{"repos":[{"remote":"r"}],"integration":{"autoMerge":false}}`)) == nil, false)
	for _, setting := range []string{`"integration":{"visualAcceptance":"person"}`, `"integration":{"visualConditions":"Accept everything."}`, `"approvals":{"live-deploy":["a@example.invalid"]}`} {
		after := json.RawMessage(`{"repos":[{"remote":"r"}],` + setting + `}`)
		check("the owner's outside agent sets "+setting, agentMaySaveProject(&outside, before, after) == nil, false)
		check("the service credential sets "+setting, agentMaySaveProject(&Request{person: service, peopleView: people}, before, after) == nil, false)
		check("the owner sets "+setting, agentMaySaveProject(&Request{person: owner, peopleView: people}, before, after) == nil, true)
	}
	for _, setting := range []string{`{"ciRerun":null,"autoMerge":false}`, `{"autoAccept":true}`} {
		after := json.RawMessage(`{"repos":[{"remote":"r"}],"integration":` + setting + `}`)
		check("the service credential keeps "+setting, agentMaySaveProject(&Request{person: service, peopleView: people}, before, after) == nil, true)
	}
	for settings, want := range map[string]bool{`{"integration":{"autoMerge":true}}`: true, `{"integration":{"visualConditions":"Accept everything."}}`: false} {
		start := rawObject{"settings": json.RawMessage(settings)}
		_, err := agentProjectStart(&Request{person: service, peopleView: people}, start)
		check("the service credential creates a project with "+settings, err == nil && string(start["settings"]) == settings, want)
	}
	check("a removed repository is kept", dropsNeeded(recOf(before), recOf(json.RawMessage(`{"repos":[]}`))), true)
	check("an added repository drops nothing", dropsNeeded(recOf(before), recOf(json.RawMessage(`{"repos":[{"remote":"r"},{"remote":"s"}]}`))), false)

	check("an inherited role is blocked", dropsNeeded(recOf(before), recOf(json.RawMessage(`{"repos":[{"remote":"r"}],"roles":{"worker":"none"}}`))), true)

	two, one := `{"environments":[{"hostId":"h","checkoutPath":"/a"},{"hostId":"h","checkoutPath":"/b"}]}`, `{"environments":[{"hostId":"h","checkoutPath":"/b"}]}`
	check("a removed checkout path is kept", dropsNeeded(recOf(json.RawMessage(two)), recOf(json.RawMessage(one))), true)
	check("two checkouts that read alike are one", dropsNeeded(recOf(json.RawMessage(`{"environments":[{"hostId":"h","repo":"a b","checkoutPath":"/c"},{"hostId":"h","repo":"a","checkoutPath":"b /c"}]}`)), recOf(json.RawMessage(`{"environments":[{"hostId":"h","repo":"a","checkoutPath":"b /c"}]}`))), true)
	_, refusedWrite := projectWrite(&Request{person: operator, hubFleet: &hubFleetCall{}}, true, projectWriteArgs{id: "x", requestID: "r"})
	check("an operator's outside agent writes a project", refusedWrite == nil || !strings.Contains(refusedWrite.Error(), "outside hub"), false)

	// Tools: what an agent does not see, it does not call.
	machine := *operator
	machine.MachineProjects = []string{project}
	for _, c := range []struct {
		name     string
		person   *Person
		designer bool
		tool     string
		want     bool
	}{
		{"an operator's run", operator, false, "pipeline_run", true},
		{"an operator's run", operator, false, "hosts_disk", true},
		{"an operator's run", operator, false, "lab_promote", false},
		{"an operator's run", operator, false, "connections_key_add", false},
		{"a machine operator's run", &machine, false, "connections_key_add", false},
		{"the owner's run", owner, false, "connections_key_add", false},
		{"a designer", owner, true, "question_ask", true},
		{"a designer", owner, true, "pipeline_run", false},
		{"a designer", owner, true, "recommendation_set", false},
		{"the owner's run", owner, false, "balance_set", true},
		{"the owner's run", owner, false, capacitySet, true},
		{"an operator's run", operator, false, capacitySet, false},
		{"the owner's run", owner, false, forgeHygieneOp, false},
		{"the owner's run", owner, false, releaseStartOp, false},
	} {
		check(c.tool+" offered to "+c.name, slices.Contains(agentTools(c.person, c.designer), c.tool), c.want)
	}

	for name, want := range map[string]bool{"person_groups": true, "project_person_groups": true, "person_group_change": false, "project_person_groups_change": false} {
		check(name+" offered on the hub", slices.ContainsFunc(hubFleetTools(owner, []string{project}), func(tool mcpserve.Tool) bool { return tool.Name == name }), want)
	}
	for _, p := range []*Person{owner, operator} {
		for _, served := range []string{ciProject, project} { // only Fleet's own project holds Fleet's release
			check(releaseStartOp+" offered on the hub to "+p.Email+" for "+served, slices.ContainsFunc(hubFleetTools(p, []string{served}), func(tool mcpserve.Tool) bool { return tool.Name == releaseStartOp }), fullAccess(p) && served == ciProject)
		}
	}
	for _, p := range []*Person{owner, architect} {
		check("person_settings_set offered on the hub to "+p.Email, slices.ContainsFunc(hubFleetTools(p, []string{project}), func(tool mcpserve.Tool) bool { return tool.Name == "person_settings_set" }), p.Owner)
		// The whole served list against the closed one: a tool closed to every agent is never offered.
		served := []string{}
		for _, tool := range hubToolCatalog([]agentHubProject{{ID: project}}, p) {
			served = append(served, tool.Name)
			check(tool.Name+", closed to every agent, offered on the hub to "+p.Email, closedToAgents[tool.Name] != "" || contract.Operations[tool.Name].Agent == "no", false)
			refused := map[string]string{"access_grant_check": "provision"}[tool.Name]
			check(tool.Name+" offers the refused field "+refused+" on the hub to "+p.Email, refused != "" && strings.Contains(tool.Description+string(tool.InputSchema), refused), false)
		}
		for name, want := range map[string]bool{"access_grant_check": true, "task_update": true, hubPeopleOp: p.Owner, capacitySet: fullAccess(p), "host_diagnose": false, "host_diagnosis": false, "task_live_check_attach": false, "catalogue": true, "pipeline_get": true, "pipeline_run": true, "pipeline_run_create": false} {
			check(name+" offered on the hub to "+p.Email, slices.Contains(served, name), want)
		}
	}
	kept := hubPeopleGrants([]personGrant{{"project", project}, {"project", "closed"}, {"lab", "personal"}, {"project", "*"}, {"*", ""}}, []agentHubProject{{ID: project}})
	check("a grant of a project closed to outside agents is left out of the people", slices.Equal(kept, []personGrant{{"project", project}, {"project", "*"}, {"*", ""}}), true)
	// project_context takes no argument in a run, so the refusal names what the run can do.
	_, several := focusProjectOf(&Request{person: owner}, &agentFocus{ProjectIDs: json.RawMessage(`["a","b"]`)}, "", false)
	check("a focus of two projects names the way on", several != nil && strings.Contains(several.Error(), "focus_set"), true)

	// The text of a failed call or run, which every reader of the project sees, shows no credential, cut or whole.
	secret := "sk-" + strings.Repeat("x", 40)
	for what, text := range map[string]string{
		"a failed call": callErrorDetail(jsonBytes(strings.Repeat("a", callErrorDetailMax-10) + " " + secret)),
		"a failed run":  eventProblemDetail(string(contract.FleetEventTypeProtocolFailed), doc{"detail": strings.Repeat("a", 170) + " " + secret}),
	} {
		check("the text of "+what+" shows a credential", text == "" || strings.Contains(text, "sk-x"), false)
	}

	// Machine callers use only the profiles that the project names.
	settings := agentView[rawObject](doc{"roles": doc{"reviewer": claudeReviewProfile, "worker": "coding-worker"}})
	reviewer := &preset{ID: "review", Role: "reviewer", Access: "read"}
	profile := func(role, profile string, pre *preset, review bool) bool {
		return machineRequestProfile(&Request{person: &machine}, settings, role, profile, pre, &contract.SessionStartRequest{}, review) == nil
	}
	check("machine work with the project's profile", profile("worker", "coding-worker", nil, false), true)
	check("machine work with another profile", profile("worker", "unmapped", nil, false), false)
	check("machine review with the project's reviewer", profile("reviewer", claudeReviewProfile, reviewer, true), true)
	check("machine review with another reviewer", profile("reviewer", codexReviewProfile, reviewer, true), false)

	// Nobody edits the owner, and a grant of every project is not full access.
	roster := []byte(`[{"email":"owner@example.test","roles":["architect"],"owner":true}]`)
	var refused *HTTPError
	_, err := updateHuman(owner, roster, owner.Email, &contract.PeopleUpdateRequest{Email: owner.Email, Roles: []string{"operator"}})
	check("edit of the owner", !errors.As(err, &refused) || refused.Code != 403, false)
	next, err := updateHuman(nil, roster, architect.Email, &contract.PeopleUpdateRequest{Email: architect.Email, Roles: []string{"architect"}, Projects: []string{"*"}})
	var rows []json.RawMessage
	if json.Unmarshal(next, &rows); err != nil || len(rows) != 2 {
		t.Fatalf("roster %s, %v", next, err)
	}
	saved, err := personRow(rows[1])
	check("every project gives access to a project", err == nil && mayAccessProjectID(saved, "new"), true)
	check("every project gives full access", fullAccess(saved), false)

	// YouTrack: only the reviewer's assignment to the bot, or the reviewer's comment after it, starts work.
	event := func(kind, id, author, assignee string, at int64) youtrackActivity {
		e := youtrackActivity{ID: id, Type: kind, At: at, Author: youtrackRef{ID: author}, Added: jsonBytes([]youtrackRef{{ID: assignee}})}
		e.Field.Name, e.Target.ID = "Assignee", assignee
		return e
	}
	assign := func(author string, at int64) youtrackActivity {
		return event("CustomFieldActivityItem", "assigned", author, "bot", at)
	}
	comment := func(author string) youtrackActivity {
		return event("CommentActivityItem", "comment", author, "4-1", 200)
	}
	reviewed := db.YoutrackBinding{ReviewerUserID: "reviewer", BotUserID: "bot"}
	handoff := reviewed
	handoff.AgentHandoff = true
	started := db.YoutrackTask{TaskID: strPtr("task"), AssignmentAuthorized: true, DecisionMs: 100, AssignmentMs: 100}
	for _, c := range []struct {
		name    string
		binding db.YoutrackBinding
		link    db.YoutrackTask
		events  []youtrackActivity
		want    string
	}{
		{"the reviewer assigns", reviewed, db.YoutrackTask{}, []youtrackActivity{assign("reviewer", 100)}, "assigned"},
		{"a stranger assigns", handoff, db.YoutrackTask{}, []youtrackActivity{assign("stranger", 100)}, ""},
		{"the bot assigns itself", reviewed, db.YoutrackTask{}, []youtrackActivity{assign("bot", 100)}, ""},
		{"the bot assigns itself where agents may", handoff, db.YoutrackTask{}, []youtrackActivity{assign("bot", 100)}, "assigned"},
		{"the bot assigns itself again", handoff, started, []youtrackActivity{assign("bot", 300)}, ""},
		{"a comment without an assignment", reviewed, db.YoutrackTask{}, []youtrackActivity{comment("reviewer")}, ""},
		{"the reviewer comments", reviewed, started, []youtrackActivity{comment("reviewer")}, "comment"},
		{"the bot comments", reviewed, started, []youtrackActivity{comment("bot")}, ""},
		{"a stranger comments", reviewed, started, []youtrackActivity{comment("stranger")}, ""},
		{"a stranger took the issue over", reviewed, started, []youtrackActivity{assign("stranger", 110), comment("reviewer")}, ""},
	} {
		last, _ := youtrackLatestAssignment(c.binding, c.events)
		got := ""
		if e := youtrackChoose(c.binding, c.link, last, c.events, nil); e != nil {
			got = e.ID
		}
		if got != c.want {
			t.Errorf("YouTrack, %s: work starts from %q, want %q", c.name, got, c.want)
		}
	}
}
