package main

import (
	"fleet/contract"
	"fleet/coordinator/db"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestExternalHandoffOperatorExecutionPrincipal(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	var roster contract.PeopleSetReply
	e.opInto(t, "people_set", doc{"people": []doc{
		{"email": testOwnerEmail, "name": "Owner", "roles": []string{"operator", "architect"}, "owner": true},
		{"email": "operator@trial.test", "name": "Operator", "roles": []string{"operator"}, "grants": []doc{{"kind": "*", "id": "*"}}},
	}}, e.ownerHeaders(), &roster)
	task, _, run := seedWriterTask(t, e, "handoff target", "deliver")
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, run)
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,directed_by,payload) VALUES ('operator-session','fleet','operator@trial.test','{"access":"write","role":"pm","agentConfig":{"id":"pm"}}')`)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,session_id,directed_by) VALUES ('operator-run','agent_run','running','confirmed','fleet','operator-session','operator@trial.test')`)
	const head = "0123456789abcdef0123456789abcdef01234567"
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value) VALUES ($1,'publishing:org/repo','publish_draft','fleet',$2,jsonb_build_object('sourceExecutionId',$3::text,'provider','github','host','github.com','repo','org/repo','number',23,'branch','fleet/branch','headSha',$4::text))`, newID(), testOwnerEmail, run, head)
	lifecycleSQL(t, e, `INSERT INTO external_handoff(task_id,project_id,execution_id,provider,host,repository,pull_number,branch,head_sha,observed_at,generation,active) VALUES($1,'fleet',$2,'github','github.com','org/repo',23,'fleet/branch',$3,now(),1,true)`, task, run, head)
	lifecycleSQL(t, e, `INSERT INTO external_handoff_request(project_id,request_id,task_id,payload_sha,generation,actor) VALUES ('fleet','actor','`+task+`',repeat('a',64),1,'execution:operator-run')`)
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		q.person = q.app.peopleSnapshot().person("operator@trial.test")
		q.agent = "execution:operator-run"
		if err := externalHandoffAuthority(q, "fleet"); err != nil {
			t.Fatalf("expected admitted operator execution: %v", err)
		}
		if actor(q, "") != "execution:operator-run" {
			t.Fatal("unexpected recorded actor")
		}
		current, err := q.db().TaskGet(q.ctx(), task)
		if err != nil {
			return err
		}
		valid, err := externalHandoffValid(q, current, run, time.Now(), true)
		if err != nil {
			return err
		}
		if valid {
			t.Fatal("expected recorded actor not to resolve to a person")
		}
		_, err = q.tx.Exec(q.ctx(), `UPDATE external_handoff_request SET principal='operator@trial.test' WHERE project_id='fleet' AND request_id='actor'`)
		if err != nil {
			return err
		}
		valid, err = externalHandoffValid(q, current, run, time.Now(), true)
		if err != nil {
			return err
		}
		if !valid {
			t.Fatal("valid execution principal did not cover handoff")
		}
		_, err = q.tx.Exec(q.ctx(), `UPDATE external_handoff_request SET principal='other@trial.test' WHERE project_id='fleet' AND request_id='actor'`)
		if err != nil {
			return err
		}
		valid, err = externalHandoffValid(q, current, run, time.Now(), true)
		if err != nil {
			return err
		}
		if valid {
			t.Fatal("mismatched recorded principal was accepted")
		}
		_, err = q.tx.Exec(q.ctx(), `UPDATE external_handoff_request SET principal='operator@trial.test' WHERE project_id='fleet' AND request_id='actor'`)
		if err != nil {
			return err
		}
		_, err = q.tx.Exec(q.ctx(), `UPDATE session SET payload = jsonb_set(payload, '{role}', '"worker"') WHERE id='operator-session'`)
		if err != nil {
			return err
		}
		valid, err = externalHandoffValid(q, current, run, time.Now(), true)
		if err != nil {
			return err
		}
		if valid {
			t.Fatal("non-PM actor covered a handoff")
		}
		_, err = q.tx.Exec(q.ctx(), `UPDATE session SET payload = jsonb_set(payload, '{role}', '"pm"') WHERE id='operator-session'`)
		if err != nil {
			return err
		}
		q.app.publishPeople(map[string]*Person{})
		valid, err = externalHandoffValid(q, current, run, time.Now(), true)
		if err != nil {
			return err
		}
		if valid {
			t.Fatal("revoked operator covered a handoff")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestExternalHandoffPrincipalReplayFence(t *testing.T) {
	person := &Person{Email: "operator@trial.test"}
	q := &Request{person: person}
	original := "operator@trial.test"
	other := "other@trial.test"
	for _, tc := range []struct {
		name, actor string
		principal   *string
		want        bool
	}{
		{"bound execution", "execution:run", &original, true},
		{"reassigned execution", "execution:run", &other, false},
		{"legacy execution", "execution:run", nil, false},
		{"legacy direct", "operator@trial.test", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := handoffReceiptPrincipalMatches(q, db.ExternalHandoffRequest{Actor: tc.actor, Principal: tc.principal}); got != tc.want {
				t.Fatalf("got %v", got)
			}
		})
	}
}

func TestExternalHandoffOperatorGateway(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	t.Setenv("FLEET_GATEWAY_DIR", t.TempDir())
	var roster contract.PeopleSetReply
	e.opInto(t, "people_set", doc{"people": []doc{
		{"email": testOwnerEmail, "name": "Owner", "roles": []string{"operator", "architect"}, "owner": true},
		{"email": "operator@trial.test", "name": "Operator", "roles": []string{"operator"}, "grants": []doc{{"kind": "*", "id": "*"}}},
	}}, e.ownerHeaders(), &roster)
	var ignored doc
	e.opInto(t, "connections_create", doc{"name": "github", "provider": "github"}, e.ownerHeaders(), &ignored)
	e.opInto(t, "connections_set_access", doc{"connection": "github", "access": doc{"projects": []string{"fleet"}}}, e.ownerHeaders(), &ignored)
	e.opInto(t, "connections_key_add", doc{"connection": "github", "value": "invented-token"}, e.ownerHeaders(), &ignored)
	const head = "0123456789abcdef0123456789abcdef01234567"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Fleet-Call-Id", "fixture")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"number":23,"state":"open","head":{"sha":"%s","ref":"fleet/branch","repo":{"full_name":"org/repo"}},"base":{"repo":{"full_name":"org/repo"}}}`, head)
	}))
	defer server.Close()
	t.Setenv("FLEET_GATEWAY_URL", server.URL)
	task, _, run := seedWriterTask(t, e, "gateway handoff", "deliver")
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, run)
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value) VALUES ($1,'publishing:org/repo','publish_draft','fleet',$2,jsonb_build_object('sourceExecutionId',$3::text,'provider','github','host','github.com','repo','org/repo','number',23,'branch','fleet/branch','headSha',$4::text))`, newID(), testOwnerEmail, run, head)
	host, caller, cmd := "handoff-pm-host", newID(), newID()
	token := e.registerHost(t, host)
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,directed_by,payload) VALUES ('gateway-pm','fleet','operator@trial.test','{"access":"write","role":"pm","agentConfig":{"id":"pm"}}')`)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,session_id,directed_by,host_id) VALUES ($1,'agent_run','running','confirmed','fleet','gateway-pm','operator@trial.test',$2)`, caller, host)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,project_id,kind,status,payload) VALUES ($1,$2,$3,'fleet','start','started','{}')`, cmd, caller, host)
	code, body := e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{HostId: host, CommandId: cmd, ExecutionId: &caller, Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{"name": "task_external_handoff", "arguments": doc{"projectId": "fleet", "taskId": task, "executionId": run, "requestId": "gateway-pm"}}})}, map[string]string{"Authorization": "Bearer " + token})
	if code != 200 || strings.Contains(string(jsonBytes(body)), `"isError":true`) {
		t.Fatalf("agent tools %d %s", code, jsonBytes(body))
	}
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		receipt, err := q.db().ExternalHandoffGenerationReceipt(q.ctx(), db.ExternalHandoffGenerationReceiptParams{ProjectID: "fleet", TaskID: task, Generation: 1})
		if err != nil {
			return err
		}
		if receipt.Actor != "execution:"+caller || deref(receipt.Principal) != "operator@trial.test" {
			t.Fatalf("wrong actor/principal %+v", receipt)
		}
		taskRow, err := taskLoad(q, task)
		if err != nil {
			return err
		}
		valid, err := externalHandoffValid(q, taskRow, run, time.Now(), true)
		if err != nil {
			return err
		}
		if !valid {
			t.Fatal("gateway handoff has no coverage")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestExternalHandoffOwnerDutyExecutionKeepsAuthority(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	lifecycleSQL(t, e, `INSERT INTO bot(id,project_id,director,revision) VALUES('handoff-duty','fleet',$1,1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty) VALUES ('handoff-duty',1,'Duty','Recovery','pm','','','','UTC',false,'{"problems":{"projects":["fleet"]}}')`)
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,bot_id,directed_by,payload) VALUES ('duty-session','fleet','handoff-duty',$1,'{"agentConfig":{"id":"pm"}}')`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,session_id,bot_id,directed_by,data,config_ref) VALUES ('duty-run','agent_run','running','fleet','duty-session','handoff-duty',$1,'{}','{}')`, testOwnerEmail)
	host := "duty-fallback-host"
	e.registerHost(t, host)
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		principal := testOwnerEmail
		receipt := db.ExternalHandoffRequest{Actor: "execution:duty-run", Principal: &principal}
		if !externalHandoffExecutionPrincipal(q, receipt, "fleet") {
			t.Fatal("authorized owner-directed duty lost its authority")
		}
		_, err := q.tx.Exec(q.ctx(), `UPDATE bot_revision SET profile_id='nonexistent-untrusted-profile' WHERE bot_id='handoff-duty'`)
		if err != nil {
			return err
		}
		if externalHandoffExecutionPrincipal(q, receipt, "fleet") {
			t.Fatal("duty with an unavailable trusted profile retained authority")
		}
		_, err = q.tx.Exec(q.ctx(), `UPDATE bot_revision SET profile_id='pm' WHERE bot_id='handoff-duty'`)
		if err != nil {
			return err
		}
		if externalHandoffExecutionPrincipal(q, receipt, "other-project") {
			t.Fatal("duty gained another project")
		}
		_, err = q.tx.Exec(q.ctx(), `INSERT INTO session(id,project_id,bot_id,payload) VALUES ('duty-fallback-session','fleet','handoff-duty','{"agentConfig":{"id":"pm"}}')`)
		if err != nil {
			return err
		}
		_, err = q.tx.Exec(q.ctx(), `INSERT INTO execution(id,kind,state,project_id,session_id,bot_id,host_id,data,config_ref) VALUES ('duty-fallback-run','agent_run','running','fleet','duty-fallback-session','handoff-duty',$1,'{}','{}')`, host)
		if err != nil {
			return err
		}
		receipt.Actor = "execution:duty-fallback-run"
		if !externalHandoffExecutionPrincipal(q, receipt, "fleet") {
			t.Fatal("authorized host-holder fallback lost its authority")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
