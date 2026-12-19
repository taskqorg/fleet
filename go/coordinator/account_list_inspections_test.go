package main

import (
	"encoding/json"
	"testing"

	"fleet/contract"
)

func TestAccountListBatchInspectionVisibilityAndOrder(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	member := e.ownerHeaders()
	member["X-Fleet-Person"] = "member@trial.test"

	var list contract.AccountListReply
	e.opInto(t, "account_list", doc{}, owner, &list)
	if list.Accounts == nil || len(list.Accounts) != 0 {
		t.Fatalf("empty account list = %+v, want []", list.Accounts)
	}

	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,project_id,payload) VALUES
		('batch','batch','codex',$1,'all','desiign','{"bindings":[]}'),
		('empty','empty','codex',$1,'all','desiign','{"bindings":[]}')`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,data) VALUES
		('batch-native','host_job','succeeded','confirmed','desiign','{"actor":"program-worker","accountId":"batch"}'),
		('batch-legacy','tool_run','failed','confirmed','desiign','{"actor":"program-worker","accountId":"batch","error":"fixture"}'),
		('batch-hidden','host_job','succeeded','confirmed','hello-world','{"actor":"program-worker","accountId":"batch"}')`)
	lifecycleSQL(t, e, `INSERT INTO account_inspection(id,account_id,execution_id,host_id,project_id,payload) VALUES
		('z-native','batch','batch-native','host','desiign','{"binding":"native"}'),
		('a-legacy','batch','batch-legacy','host','desiign','{"binding":"legacy"}'),
		('m-hidden','batch','batch-hidden','host','hello-world','{"binding":"hidden"}')`)

	check := func(headers map[string]string, want []string) {
		t.Helper()
		var reply contract.AccountListReply
		e.opInto(t, "account_list", doc{}, headers, &reply)
		if len(reply.Accounts) != 2 {
			t.Fatalf("account_list returned %d accounts, want 2", len(reply.Accounts))
		}
		for _, account := range reply.Accounts {
			switch account.Id {
			case "empty":
				if string(account.Rest["inspections"]) != "[]" {
					t.Fatalf("empty inspections = %s, want []", account.Rest["inspections"])
				}
			case "batch":
				var inspections []struct {
					ID    string          `json:"id"`
					State string          `json:"state"`
					Error json.RawMessage `json:"error"`
				}
				if err := json.Unmarshal(account.Rest["inspections"], &inspections); err != nil {
					t.Fatal(err)
				}
				if len(inspections) != len(want) {
					t.Fatalf("inspections = %+v, want %v", inspections, want)
				}
				for i, id := range want {
					if inspections[i].ID != id {
						t.Fatalf("inspection order = %+v, want %v", inspections, want)
					}
				}
				if inspections[0].State != "succeeded" || string(inspections[0].Error) != "null" ||
					inspections[1].State != "failed" || string(inspections[1].Error) != `"fixture"` {
					t.Fatalf("inspection execution projection = %+v", inspections)
				}
			default:
				t.Fatalf("unexpected account %s", account.Id)
			}
		}
	}
	check(owner, []string{"z-native", "a-legacy", "m-hidden"})
	check(member, []string{"z-native", "a-legacy"})

	// A hidden inspection is omitted, but a visible inspection whose execution cannot
	// satisfy the original lookup still makes account_list return the same 404.
	lifecycleSQL(t, e, `INSERT INTO account_inspection(id,account_id,execution_id,host_id,project_id)
		VALUES('visible-mismatch','batch','batch-hidden','host','desiign')`)
	for _, headers := range []map[string]string{owner, member} {
		if code, body := e.callJSON(t, "POST", "/api/ops/account_list", doc{}, headers); code != 404 {
			t.Fatalf("account_list with visible mismatched inspection = %d %v, want 404", code, body)
		}
	}
}
