package main

import (
	"strings"
	"testing"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func TestZZLost(t *testing.T) {
	e := openTestCoordinator(t, false)
	conn, err := e.ownerStore.pool.Acquire(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"ALTER TABLE execution DISABLE TRIGGER USER", "ALTER TABLE command DISABLE TRIGGER USER", "ALTER TABLE event DISABLE TRIGGER USER", "ALTER TABLE host_observation DISABLE TRIGGER USER",
		`INSERT INTO host_observation(id,holder,last_seen_at,payload) SELECT h, '` + testOwnerEmail + `', now(), '{"activeExecutions":[],"outbox":{"executions":[]}}' FROM unnest(ARRAY['zh0','zh1','zh2']) h ON CONFLICT DO NOTHING`,
		`INSERT INTO execution(id,kind,state,observation,project_id,directed_by,host_id,harness,started_at,last_seen_at,ended_at,data)
		 SELECT 'zr'||n, (CASE WHEN n%100<70 THEN 'tool_run' WHEN n%100<86 THEN 'host_job' WHEN n%100<98 THEN 'agent_run' ELSE 'pipeline_step' END)::execution_kind,
		  (CASE WHEN n>249900 AND n%100 BETWEEN 80 AND 91 THEN 'running' WHEN n%100=5 THEN 'failed' ELSE 'succeeded' END)::execution_state, 'confirmed',
		  'zp'||(n%18), '` + testOwnerEmail + `', CASE WHEN n%100<70 THEN NULL ELSE 'zh'||(n%3) END, 'codex', now()-(250000-n)*interval '10 s', now(),
		  CASE WHEN n>249900 AND n%100 BETWEEN 80 AND 91 THEN NULL ELSE now()-(250000-n)*interval '9 s' END, jsonb_build_object('x',repeat(md5(n::text),20))
		 FROM generate_series(1,250000) n`,
		`INSERT INTO command(id,execution_id,host_id,project_id,kind,status,handed_out,payload)
		 SELECT 'zc'||n, 'zr'||n, 'zh'||(n%3), 'zp'||(n%18), CASE WHEN n%100<86 THEN 'script' ELSE 'start' END, (CASE WHEN n>249900 THEN 'started' ELSE 'completed' END)::command_status, true, '{}'
		 FROM generate_series(1,250000) n WHERE n%100>=70`,
		`INSERT INTO event(id,execution_id,project_id,event_seq,type,at,payload)
		 SELECT 'ze'||n||'-'||k, 'zr'||n, 'zp'||(n%18), k, (ARRAY['system','assistant','user','process.closed'])[1+k%4], now(), jsonb_build_object('data',jsonb_build_object('x',md5(n::text||k)))
		 FROM generate_series(1,250000) n, generate_series(1,12) k WHERE n%100>=70 AND NOT (n>249900 AND k%4=3)`,
		"ANALYZE execution", "ANALYZE command", "ANALYZE event", "ANALYZE host_observation",
	} {
		if _, err := conn.Exec(e.ctx, s); err != nil {
			conn.Release()
			t.Fatal(err, s[:min(60, len(s))])
		}
	}
	conn.Release()
	reads := map[string]func(*Request) (int, error){
		"lost": func(q *Request) (int, error) {
			rows, err := q.db().DispLostCandidates(q.ctx(), lostCandidateParams(nil))
			return len(rows), err
		},
		"stalled": func(q *Request) (int, error) {
			rows, err := q.db().DispStalledTurnShutdowns(q.ctx(), db.DispStalledTurnShutdownsParams{ClosedGraceSecs: lostClosedGrace().Seconds()})
			return len(rows), err
		},
		"stranded": func(q *Request) (int, error) {
			rows, err := q.db().CommandsStranded(q.ctx(), nil)
			return len(rows), err
		},
		"unhanded": func(q *Request) (int, error) {
			rows, err := q.db().DispPlacedUnhandedIDs(q.ctx())
			return len(rows), err
		},
	}
	owner := func(role, sql string) {
		c, err := pgx.Connect(e.ctx, testPGURL(role, e.dbName, e.sockDir, e.pgPort))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close(e.ctx)
		if _, err := c.Exec(e.ctx, sql); err != nil {
			t.Fatal(err, sql)
		}
	}
	marks := map[string][2]string{
		"lost":     {"WHERE state IN ('preparing','running','waiting')\n  AND execution.seq", "WHERE execution.zz_open AND execution.seq"},
		"stalled":  {"e.state='running'", "e.zz_open AND e.state='running'"},
		"unhanded": {"e.state='preparing'", "e.zz_open AND e.state='preparing'"},
	}
	show := func(phase string, column bool) {
		for _, name := range []string{"lost", "stalled", "unhanded", "stranded"} {
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				rec := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
				sub := *q
				sub.tx = rec
				if _, err := reads[name](&sub); err != nil {
					return err
				}
				s := rec.by[rec.order[0]]
				sql := s.sql
				if column {
					m, ok := marks[name]
					if !ok {
						return nil
					}
					if sql = strings.Replace(sql, m[0], m[1], 1); sql == s.sql {
						t.Log("NOT REPLACED", name)
						return nil
					}
				}
				for range 2 {
					p, err := explainOne(q, sql, s.args)
					if err != nil {
						return err
					}
					t.Log(phase, name, "\n"+zzShort(p))
				}
				return nil
			}); err != nil {
				t.Error(name, err)
			}
		}
	}
	show("TODAY", false)
	for _, sql := range []string{
		"ALTER TABLE execution ADD COLUMN zz_open boolean GENERATED ALWAYS AS (state IN ('preparing','running','waiting')) STORED",
		"CREATE INDEX zz_open_seq ON execution (seq) WHERE zz_open", "ANALYZE execution",
	} {
		owner("postgres", sql)
	}
	show("COLUMN", true)
	owner("postgres", "ALTER TABLE execution DROP COLUMN zz_open")
	owner("postgres", "ALTER FUNCTION pg_catalog.enum_eq(anyenum, anyenum) LEAKPROOF")
	owner("postgres", "ANALYZE execution")
	show("LEAKPROOF", false)
	t.Error("the plans above are the result")
}

// zzShort keeps the plan's nodes and times and drops the long filters.
func zzShort(p string) string {
	var out []string
	for _, l := range strings.Split(p, "\n") {
		if strings.Contains(l, "actual") || strings.Contains(l, "never executed") || strings.Contains(l, "Time:") || strings.Contains(l, "Removed") {
			out = append(out, l[:min(200, len(l))])
		}
	}
	return strings.Join(out, "\n")
}
