package main

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

const zzOld = `CREATE OR REPLACE FUNCTION public.old_task_hidden(tid text)
 RETURNS bigint
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE
 prev text := current_setting('fleet.project_ids', true);
 vis_n bigint := 0;
 all_n bigint := 0;
 pass_n int;
 cur_n bigint;
BEGIN
 IF coalesce(tid, '') = '' OR NOT EXISTS (SELECT 1 FROM task WHERE id = tid) THEN
  RETURN 0;
 END IF;
 BEGIN
  FOR pass_n IN 0..1 LOOP
   IF pass_n = 1 THEN
    PERFORM set_config('fleet.project_ids', '*', true);
   END IF;
   WITH RECURSIVE
    candidate_sessions AS (
     SELECT DISTINCT session_id FROM execution WHERE task_id = tid AND session_id IS NOT NULL
    ),
    first_task AS (
     SELECT DISTINCT ON (e.session_id) e.session_id, e.task_id
     FROM execution e
     WHERE e.task_id IS NOT NULL AND e.session_id IN (SELECT session_id FROM candidate_sessions)
     ORDER BY e.session_id, e.seq
    ),
    direct_sessions AS (
     SELECT id AS session_id FROM session
     WHERE (task_id = tid OR (coalesce(nullif(task_id, ''), '') = '' AND id IN (SELECT session_id FROM first_task WHERE task_id = tid)))
       AND parent_execution_id IS NULL
    ),
    own_execs AS (
     SELECT e.id, e.session_id
     FROM execution e
     WHERE e.kind <> 'child_agent'
       AND e.delegation IS NULL
       AND (
         e.task_id = tid
         OR (e.task_id IS NULL AND e.session_id IN (SELECT session_id FROM direct_sessions))
         OR (e.kind = 'tool_run' AND e.parent_execution_id IN (
            SELECT p.id FROM execution p
            WHERE p.kind <> 'child_agent'
              AND p.delegation IS NULL
              AND (p.task_id = tid OR (p.task_id IS NULL AND p.session_id IN (SELECT session_id FROM direct_sessions)))
         ))
       )
    ),
    del_seed AS (
     SELECT e.id, e.session_id, (e.delegation IS NOT NULL) AS follow_session
     FROM execution e
     WHERE (e.parent_execution_id IN (SELECT id FROM own_execs) AND (e.kind = 'child_agent' OR e.delegation IS NOT NULL))
        OR (e.delegation IS NOT NULL AND (e.delegation->>'parentExecutionId' IN (SELECT id FROM own_execs) OR e.delegation->>'parentSessionId' IN (SELECT session_id FROM direct_sessions)))
     UNION
     SELECT e.id, e.session_id, true AS follow_session
     FROM execution e
     JOIN session s ON s.id = e.session_id
     WHERE s.parent_execution_id IN (SELECT id FROM own_execs)
        OR (s.created_by_execution_id IN (SELECT id FROM own_execs) AND coalesce(nullif(s.task_id, ''), '') = '')
        OR (s.created_by_session_id IN (SELECT session_id FROM direct_sessions) AND coalesce(nullif(s.task_id, ''), '') = '')
    ),
    del_tree AS (
     SELECT id, session_id, follow_session FROM del_seed
     UNION
     SELECT e.id, e.session_id, (dt.follow_session OR e.delegation IS NOT NULL) AS follow_session
     FROM execution e
     JOIN del_tree dt ON e.parent_execution_id = dt.id
        OR (dt.follow_session AND e.session_id IS NOT NULL AND dt.session_id IS NOT NULL AND e.session_id = dt.session_id AND e.session_id NOT IN (SELECT session_id FROM direct_sessions) AND e.task_id IS NULL)
        OR (e.delegation IS NOT NULL AND e.delegation->>'parentExecutionId' = dt.id)
    ),
    spawned_tasks AS (
     SELECT t.id
     FROM task t
     WHERE t.id <> tid
       AND (
         t.created_by_execution_id IN (SELECT id FROM own_execs UNION SELECT id FROM del_tree)
         OR t.created_by_session_id IN (
          SELECT session_id FROM direct_sessions
          UNION SELECT session_id FROM own_execs WHERE session_id IS NOT NULL
          UNION SELECT session_id FROM del_tree WHERE session_id IS NOT NULL
         )
       )
    ),
    spawned_task_ids AS MATERIALIZED (SELECT id FROM spawned_tasks),
    spawned_sessions AS MATERIALIZED (
     SELECT d.id AS session_id
     FROM spawned_task_ids st
     JOIN session d ON d.task_id = st.id
    ),
    spawned_runs AS MATERIALIZED (
     SELECT e.id FROM spawned_task_ids st JOIN execution e ON e.task_id = st.id
     UNION
     SELECT e.id FROM spawned_sessions ss JOIN execution e ON e.task_id IS NULL AND e.session_id = ss.session_id
    ),
    spawned_execs AS (
     SELECT id AS exec_id FROM spawned_runs
     UNION
     SELECT e.id AS exec_id FROM spawned_runs sr JOIN execution e ON e.kind = 'tool_run' AND e.parent_execution_id = sr.id
    )
   SELECT (SELECT count(DISTINCT id)::bigint FROM spawned_tasks)
        + (SELECT count(DISTINCT d.id)::bigint
           FROM del_tree d
           JOIN execution e ON e.id = d.id
           LEFT JOIN execution_totals t ON t.execution_id = e.id
           WHERE NOT EXISTS (SELECT 1 FROM spawned_execs s WHERE s.exec_id = d.id)
             AND e.kind NOT IN ('pipeline_run', 'pipeline_step')
             AND NOT (e.kind = 'child_agent' AND t.execution_id IS NULL))
   INTO cur_n;
   IF pass_n = 0 THEN
    vis_n := coalesce(cur_n, 0);
   ELSE
    all_n := coalesce(cur_n, 0);
   END IF;
  END LOOP;
 EXCEPTION WHEN OTHERS THEN
  PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
  RAISE;
 END;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN greatest(0::bigint, all_n - vis_n);
END $function$;
CREATE OR REPLACE FUNCTION public.old_session_hidden(sid text)
 RETURNS bigint
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $function$
DECLARE
 prev text := current_setting('fleet.project_ids', true);
 vis_n bigint := 0;
 all_n bigint := 0;
 pass_n int;
 cur_n bigint;
BEGIN
 IF coalesce(sid, '') = '' OR NOT EXISTS (SELECT 1 FROM session WHERE id = sid) THEN
  RETURN 0;
 END IF;
 BEGIN
  FOR pass_n IN 0..1 LOOP
   IF pass_n = 1 THEN
    PERFORM set_config('fleet.project_ids', '*', true);
   END IF;
   WITH RECURSIVE
    own_execs AS (
     SELECT e.id, e.session_id
     FROM execution e
     WHERE e.kind <> 'child_agent'
       AND e.delegation IS NULL
       AND (e.session_id = sid OR (e.kind = 'tool_run' AND e.parent_execution_id IN (SELECT id FROM execution WHERE session_id = sid AND kind <> 'child_agent' AND delegation IS NULL)))
    ),
    del_seed AS (
     SELECT e.id, e.session_id, (e.delegation IS NOT NULL) AS follow_session
     FROM execution e
     WHERE (e.parent_execution_id IN (SELECT id FROM own_execs) AND (e.kind = 'child_agent' OR e.delegation IS NOT NULL))
        OR (e.delegation IS NOT NULL AND (e.delegation->>'parentSessionId' = sid OR e.delegation->>'parentExecutionId' IN (SELECT id FROM own_execs)))
     UNION
     SELECT e.id, e.session_id, true AS follow_session
     FROM execution e
     JOIN session s ON s.id = e.session_id
     WHERE e.session_id <> sid
       AND (
         s.parent_execution_id IN (SELECT id FROM own_execs)
         OR (s.created_by_execution_id IN (SELECT id FROM own_execs) AND coalesce(nullif(s.task_id, ''), '') = '')
         OR (s.created_by_session_id = sid AND coalesce(nullif(s.task_id, ''), '') = '')
       )
    ),
    del_tree AS (
     SELECT id, session_id, follow_session FROM del_seed
     UNION
     SELECT e.id, e.session_id, (dt.follow_session OR e.delegation IS NOT NULL) AS follow_session
     FROM execution e
     JOIN del_tree dt ON e.parent_execution_id = dt.id
        OR (dt.follow_session AND e.session_id IS NOT NULL AND dt.session_id IS NOT NULL AND e.session_id = dt.session_id AND e.session_id <> sid AND e.task_id IS NULL)
        OR (e.delegation IS NOT NULL AND e.delegation->>'parentExecutionId' = dt.id)
    ),
    primary_task AS (
     SELECT nullif(task_id, '') AS task_id FROM session WHERE id = sid
    ),
    spawned_tasks AS (
     SELECT t.id
     FROM task t
     WHERE t.id IS DISTINCT FROM (SELECT task_id FROM primary_task)
       AND (
         t.created_by_session_id = sid
         OR t.created_by_execution_id IN (SELECT id FROM own_execs UNION SELECT id FROM del_tree)
         OR t.created_by_session_id IN (SELECT session_id FROM del_tree WHERE session_id IS NOT NULL)
       )
    ),
    spawned_task_ids AS MATERIALIZED (SELECT id FROM spawned_tasks),
    spawned_sessions AS MATERIALIZED (
     SELECT d.id AS session_id
     FROM spawned_task_ids st
     JOIN session d ON d.task_id = st.id
    ),
    spawned_runs AS MATERIALIZED (
     SELECT e.id FROM spawned_task_ids st JOIN execution e ON e.task_id = st.id
     UNION
     SELECT e.id FROM spawned_sessions ss JOIN execution e ON e.task_id IS NULL AND e.session_id = ss.session_id
    ),
    spawned_execs AS (
     SELECT id AS exec_id FROM spawned_runs
     UNION
     SELECT e.id AS exec_id FROM spawned_runs sr JOIN execution e ON e.kind = 'tool_run' AND e.parent_execution_id = sr.id
    )
   SELECT (SELECT count(DISTINCT id)::bigint FROM spawned_tasks)
        + (SELECT count(DISTINCT d.id)::bigint
           FROM del_tree d
           JOIN execution e ON e.id = d.id
           LEFT JOIN execution_totals t ON t.execution_id = e.id
           WHERE NOT EXISTS (SELECT 1 FROM spawned_execs s WHERE s.exec_id = d.id)
             AND e.kind NOT IN ('pipeline_run', 'pipeline_step')
             AND NOT (e.kind = 'child_agent' AND t.execution_id IS NULL))
   INTO cur_n;
   IF pass_n = 0 THEN
    vis_n := coalesce(cur_n, 0);
   ELSE
    all_n := coalesce(cur_n, 0);
   END IF;
  END LOOP;
 EXCEPTION WHEN OTHERS THEN
  PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
  RAISE;
 END;
 PERFORM set_config('fleet.project_ids', coalesce(prev, ''), true);
 RETURN greatest(0::bigint, all_n - vis_n);
END $function$;
`

func TestMigrationZZ(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx := context.Background()
	c, err := pgx.Connect(ctx, testPGURL("postgres", e.dbName, e.sockDir, e.pgPort))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	x := func(sql string) {
		if _, err := c.Exec(ctx, sql); err != nil {
			t.Fatal(sql[:min(len(sql), 90)], err)
		}
	}
	one := func(sql string) (s string) {
		if err := c.QueryRow(ctx, sql).Scan(&s); err != nil {
			t.Fatal(sql[:min(len(sql), 90)], err)
		}
		return
	}
	x(zzOld)
	x(`ALTER FUNCTION old_task_hidden(text) OWNER TO fleet; ALTER FUNCTION old_session_hidden(text) OWNER TO fleet;
SET session_replication_role=replica; SELECT setseed(0.42);
CREATE FUNCTION pg_temp.near(i int, n int) RETURNS int LANGUAGE sql VOLATILE AS $$ SELECT greatest(1, least(n, (i/60 + CASE WHEN random()<0.03 THEN 1 ELSE 0 END)*60 + (random()*59)::int)) $$;
INSERT INTO task(id,title,state,priority,completion_requirements,created_at,updated_at,seq,state_at,project_id,created_by_execution_id,created_by_session_id)
 SELECT 't'||i,'t','queued','normal','[]',now(),now(),i,now(),CASE WHEN random()<0.6 THEN 'p1' ELSE 'p2' END,
  CASE WHEN random()<0.5 THEN 'e'||pg_temp.near(i*30,60000) END, CASE WHEN random()<0.3 THEN 's'||pg_temp.near(i*30,60000)/6 END FROM generate_series(1,2000) i;
INSERT INTO session(id,title_attempts,payload,seq,updated_at,project_id,task_id,parent_execution_id,created_by_execution_id,created_by_session_id)
 SELECT 's'||i,0,'{}',i,now(),CASE WHEN random()<0.6 THEN 'p1' ELSE 'p2' END, CASE WHEN random()<0.5 THEN 't'||greatest(1,pg_temp.near(i*6,60000)/30) WHEN random()<0.3 THEN '' END,
  CASE WHEN random()<0.15 THEN 'e'||pg_temp.near(i*6,60000) END, CASE WHEN random()<0.2 THEN 'e'||pg_temp.near(i*6,60000) END, CASE WHEN random()<0.1 THEN 's'||greatest(1,pg_temp.near(i*6,60000)/6) END
 FROM generate_series(1,10000) i;
INSERT INTO execution(id,kind,state,observation,project_id,session_id,task_id,parent_execution_id,delegation,review_task_id,started_at,updated_at,data,seq)
 SELECT 'e'||i,k::execution_kind,'succeeded','confirmed',CASE WHEN random()<0.6 THEN 'p1' ELSE 'p2' END,CASE WHEN random()<0.8 THEN 's'||greatest(1,pg_temp.near(i,60000)/6) END,
  CASE WHEN random()<0.4 THEN 't'||greatest(1,pg_temp.near(i,60000)/30) END, CASE WHEN random()<0.6 THEN 'e'||pg_temp.near(i,60000) END,
  CASE WHEN random()<0.08 THEN jsonb_strip_nulls(jsonb_build_object('parentExecutionId',CASE WHEN random()<0.6 THEN 'e'||pg_temp.near(i,60000) END,'parentSessionId',CASE WHEN random()<0.5 THEN 's'||greatest(1,pg_temp.near(i,60000)/6) END)) END,
  NULL,now(),now(),jsonb_build_object('x',repeat(md5(i::text),30)),i
 FROM (SELECT i,CASE WHEN r<0.2 THEN 'agent_run' WHEN r<0.8 THEN 'tool_run' WHEN r<0.93 THEN 'child_agent' ELSE 'pipeline_step' END k FROM (SELECT i,random() r FROM generate_series(1,60000) i) a) b;
INSERT INTO execution_totals(execution_id,project_id) SELECT id,project_id FROM execution WHERE seq%2=0;
SET session_replication_role=origin; ANALYZE; SET jit=off;`)
	for _, k := range []string{"task", "session"} {
		n := map[string]string{"task": "2000", "session": "10000"}[k]
		for _, scope := range []string{"p1", "p2", "", "*"} {
			x("SET fleet.project_ids='" + scope + "'")
			ids := "FROM generate_series(7," + n + "," + map[string]string{"task": "40", "session": "200"}[k] + ") i"
			call := func(f string) (string, time.Duration) {
				s := time.Now()
				r := one("SELECT string_agg(n::text,',' ORDER BY i) FROM (SELECT i, " + f + "('" + k[:1] + "'||i) n " + ids + " OFFSET 0) z")
				return r, time.Since(s) / 50
			}
			a, ta := call("old_" + k + "_hidden")
			b, tb := call("fleet_" + k + "_hidden_lineage_count")
			t.Errorf("ZZ %s scope=%q same=%v old=%v new=%v per call; %.60s", k, scope, a == b, ta, tb, b)
		}
	}
	x("SET fleet.project_ids='*'")
	x(`SET session_replication_role=replica;
INSERT INTO execution(id,kind,state,observation,started_at,ended_at,last_seen_at,updated_at,data,seq) SELECT 'r'||lpad(i::text,6,'0'),'agent_run','succeeded','confirmed',now()-interval '2 days',now()-interval '1 day',now(),now(),'{}',i+1000000 FROM generate_series(1,3200) i;
INSERT INTO event(id,execution_id,type,at,updated_at,payload,seq) SELECT 'v'||i||'-'||g,'r'||lpad(i::text,6,'0'),'item.completed',now()-interval '1 day',now(),
 jsonb_build_object('data',jsonb_build_object('fleetNormalized',jsonb_build_object('blocks',jsonb_build_array(jsonb_build_object('kind','tool','name','mcp__x__y','state',CASE WHEN g=1 AND i%4=0 THEN 'failed' ELSE 'done' END,'output','touch: Operation not permitted'))))),i*30+g+5000000
 FROM generate_series(1,3200) i, generate_series(1,5) g;
INSERT INTO agent_gap(id,execution_id,source,at,class,family,tool,line,rules) SELECT 'v'||i||'-1#0','r'||lpad(i::text,6,'0'),'agent',now()-interval '1 day','other','other','x/y','l','old' FROM generate_series(4,3200,4) i;
SET session_replication_role=origin; ANALYZE;`)
	state := `SELECT count(*)||' rows, '||count(*) FILTER (WHERE rules='old')||' old, '||md5(string_agg(id||class||tool||line||rules,',' ORDER BY id)) FROM agent_gap`
	t.Errorf("ZZ gaps start %s", one(state))
	stop, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	_, err = reclassifyGaps(stop, e.app, nil, 30, true)
	cancel()
	t.Errorf("ZZ gaps stopped err=%v %s", err, one(state))
	for _, stale := range []bool{true, true, false} {
		s := time.Now()
		out, err := reclassifyGaps(ctx, e.app, nil, 30, stale)
		t.Errorf("ZZ gaps staleOnly=%v runs=%d gaps=%d %v err=%v %s", stale, out.Executions, out.Gaps, time.Since(s), err, one(state))
	}
}
