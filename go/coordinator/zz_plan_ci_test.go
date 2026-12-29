package main

import (
	"testing"
	"time"
)

func TestZZPlan(t *testing.T) {
	e := openTestCoordinator(t, false)
	conn, err := e.ownerStore.pool.Acquire(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"ALTER TABLE execution DISABLE TRIGGER USER", "ALTER TABLE command DISABLE TRIGGER USER",
		`INSERT INTO execution(id,kind,state,observation,project_id,directed_by,host_id,started_at,data)
		 SELECT 'zr'||n, (CASE WHEN n%100<70 THEN 'tool_run' WHEN n%100<86 THEN 'host_job' WHEN n%100<98 THEN 'agent_run' ELSE 'pipeline_step' END)::execution_kind,
		  (CASE WHEN n>249900 AND n%100 BETWEEN 80 AND 91 THEN 'running' WHEN n%100=5 THEN 'failed' ELSE 'succeeded' END)::execution_state,'confirmed','specq','` + testOwnerEmail + `',
		  CASE WHEN n%100<70 THEN NULL WHEN n%30<16 THEN 'pds18-native' WHEN n%30<24 THEN 'windows' ELSE 'owner-mac' END, now()-(250000-n)*interval '10 s', jsonb_build_object('x',repeat(md5(n::text),20))
		 FROM generate_series(1,250000) n`,
		"ANALYZE execution", "ANALYZE command",
	} {
		_, err := conn.Exec(e.ctx, s)
		if err != nil {
			conn.Release()
			t.Fatal(err, s[:min(60, len(s))])
		}
	}
	conn.Release()
	const runOld = `SELECT e.host_id::text AS host_id, count(*)::int AS n, count(*) FILTER (WHERE e.kind = 'agent_run')::int AS agent_runs FROM execution e
WHERE e.host_id IS NOT NULL AND e.kind IN ('agent_run','host_job') AND e.state IN ('preparing','running')
 AND (e.kind <> 'host_job' OR e.state = 'running' OR EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.host_id = e.host_id
  AND c.kind = 'script' AND c.status IN ('pending', 'accepted') AND c.handed_out = true)) GROUP BY 1`
	const runNew = `SELECT e.host_id::text AS host_id, count(*)::int AS n, count(*) FILTER (WHERE e.kind = 'agent_run')::int AS agent_runs FROM (SELECT r.host_id, r.kind FROM execution r
WHERE r.host_id IS NOT NULL AND r.kind IN ('agent_run','host_job') AND r.state IN ('preparing','running')
 AND (r.kind <> 'host_job' OR r.state = 'running' OR EXISTS (SELECT 1 FROM command c WHERE c.execution_id = r.id AND c.host_id = r.host_id
  AND c.kind = 'script' AND c.status IN ('pending', 'accepted') AND c.handed_out = true)) ORDER BY r.seq) e GROUP BY 1`
	const memOld = `SELECT coalesce(e.host_id, '')::text AS host_id, e.started_at FROM execution e WHERE e.host_id IS NOT NULL AND e.state IN ('preparing','running')
 AND (e.kind='agent_run' OR e.kind='host_job' AND EXISTS (SELECT 1 FROM command c WHERE c.execution_id=e.id AND c.kind='script'))`
	person := e.app.peopleSnapshot().person(testOwnerEmail)
	for who, as := range map[string]*Request{"coordinator": nil, "person": {app: e.app, person: person}} {
		if err := e.app.store.Read(e.ctx, as, func(q *Request) error {
			var role string
			if err := q.tx.QueryRow(q.ctx(), "SELECT current_user||' bypass='||rolbypassrls||' '||version() FROM pg_roles WHERE rolname=current_user").Scan(&role); err != nil {
				return err
			}
			t.Log("ROLE", who, role)
			show := func(name, sql string) error {
				for range 2 {
					p, err := explainOne(q, sql, nil)
					if err != nil {
						return err
					}
					t.Log("PLAN", who, name, "\n"+p)
				}
				return nil
			}
			if err := show("running, before", runOld); err != nil {
				return err
			}
			if err := show("memory, before", memOld); err != nil {
				return err
			}
			_, err := walkingIndex(q, func() (int, error) {
				if err := show("running, after", runNew); err != nil {
					return 0, err
				}
				return 0, show("memory, after", memOld+" ORDER BY e.seq")
			})
			if err != nil {
				return err
			}
			at := time.Now()
			rows, err := runningByHost(q)
			t.Log("runningByHost", rows, time.Since(at), err)
			return err
		}); err != nil {
			t.Fatal(who, err)
		}
	}
	t.Error("the plans above are the result")
}
