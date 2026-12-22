package main

import (
	"strings"
	"testing"

	"fleet/contract"
)

// designStageTask is a visual Fleet task whose designer conversation ended a run with one stored draft picture.
func designStageTask(t *testing.T, e *testCoordEnv, title string) (task contract.TaskDetail, session, designer, picture string) {
	t.Helper()
	e.opInto(t, "task_create", doc{"title": title, "projectId": "fleet", "completionRequirements": doc{"visualImpact": "visual"}}, e.ownerHeaders(), &task)
	session, designer, picture = retainDesignStageRun(t, e, task.Id)
	return task, session, designer, picture
}

func retainDesignStageRun(t *testing.T, e *testCoordEnv, taskID string) (session, designer, picture string) {
	t.Helper()
	session, designer, picture = newID(), newID(), newID()
	lifecycleSQL(t, e, "INSERT INTO session (id,project_id,task_id,directed_by) VALUES ($1,'fleet',$2,$3)", session, taskID, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,project_id,task_id,session_id,profile_id,started_at,ended_at,data)
		VALUES ($1,'agent_run','succeeded','confirmed','fleet',$2,$3,$4,now(),now(),'{"report":{"outcome":"succeeded","summary":"Prepared design previews"}}')`,
		designer, taskID, session, designProfileID)
	lifecycleSQL(t, e, `INSERT INTO artifact (id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state)
		VALUES ($1,'fleet',$2,$3,'prod',$4,9,'image/png','draft.png','stored')`, picture, taskID, designer, strings.Repeat("a", 64))
	return session, designer, picture
}
