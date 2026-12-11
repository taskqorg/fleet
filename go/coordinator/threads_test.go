package main

import "testing"

// A thread count includes one result per visible end event even with multiple qualifying observations or an artifact.
func TestThreadEntriesCountsScopedPublishingResultsOnce(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, "INSERT INTO session(id,project_id) VALUES ('count-thread','desiign')")
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,session_id,seq) VALUES
		('count-published','agent_run','succeeded','desiign','count-thread',218806300),
		('count-both','agent_run','succeeded','desiign','count-thread',218806310),
		('count-wrong-project','agent_run','succeeded','desiign','count-thread',218806320),
		('count-failed-publish','agent_run','succeeded','desiign','count-thread',218806330),
		('count-string-number','agent_run','succeeded','desiign','count-thread',218806340),
		('count-hidden','agent_run','succeeded','fleet','count-thread',218806350)`)
	lifecycleSQL(t, e, `INSERT INTO event(id,type,execution_id,session_id,project_id,seq)
		SELECT id || '-end','execution.ended',id,session_id,project_id,seq+7 FROM execution WHERE session_id='count-thread'`)
	lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,execution_id,scope,name,media_type,content_hash,size,state)
		VALUES ('count-artifact','desiign','count-both','prod','report.txt','text/plain','invented',1,'stored')`)
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,actor,project_id,value) VALUES
		('count-a','publishing:test','publish','fixture','desiign','{"sourceExecutionId":"count-published","number":1}'),
		('count-b','publishing:test','publish','fixture','desiign','{"sourceExecutionId":"count-published","number":1}'),
		('count-c','publishing:test','publish','fixture','desiign','{"sourceExecutionId":"count-both","number":2}'),
		('count-d','publishing:test','publish','fixture','fleet','{"sourceExecutionId":"count-wrong-project","number":3}'),
		('count-e','publishing:test','publish','fixture','desiign','{"sourceExecutionId":"count-failed-publish","number":4,"error":"invented failure"}'),
		('count-f','publishing:test','publish','fixture','desiign','{"sourceExecutionId":"count-string-number","number":"5"}'),
		('count-g','publishing:test','publish','fixture','fleet','{"sourceExecutionId":"count-hidden","number":6}')`)

	headers := e.ownerHeaders()
	headers["X-Fleet-Person"] = "member@trial.test"
	var page struct {
		Entries []struct{ Key, Kind string }
		Total   *int
	}
	args := doc{"key": doc{"session": "count-thread"}, "limit": 3, "around": "218806317:0"}
	e.opInto(t, "thread_entries", args, headers, &page)
	if page.Total == nil || *page.Total != 7 {
		t.Fatalf("member page %+v, want five boundaries and two results in total", page)
	}
	if len(page.Entries) != 3 || page.Entries[0].Key != "218806310:0" ||
		page.Entries[1].Key != "218806317:0" || page.Entries[1].Kind != "result" ||
		page.Entries[2].Key != "218806320:0" {
		t.Fatalf("around page %+v, want boundary, cursor result and next boundary", page.Entries)
	}

	e.opInto(t, "thread_entries", args, e.ownerHeaders(), &page)
	if page.Total == nil || *page.Total != 9 {
		t.Fatalf("owner page %+v, want six boundaries and three same-project results in total", page)
	}
}
