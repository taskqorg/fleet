package main

import (
	"testing"
	"time"
)

func seedUnownedProblem(t *testing.T, e *testCoordEnv, source, project, data string, phaseAt time.Time) string {
	t.Helper()
	id := newID()
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,phase,phase_at)
		VALUES ($1,$2,$3,$4,'Nobody moves this.',$5::jsonb,'working',$6)`,
		id, "invented-deadline:"+id, source, project, data, phaseAt)
	return id
}

// sinceDeploy lets rows older than the test process count toward their limits.
func sinceDeploy(t *testing.T) {
	t.Helper()
	before := coordinatorStart
	coordinatorStart = time.Time{}
	t.Cleanup(func() { coordinatorStart = before })
}
