package main

import (
	"os"
	"strings"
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
		"ALTER TABLE execution DISABLE TRIGGER USER", "ALTER TABLE command DISABLE TRIGGER USER", "ALTER TABLE event DISABLE TRIGGER USER",
		`INSERT INTO execution(id,kind,state,observation,project_id,directed_by,host_id,started_at,ended_at,data)
		 SELECT 'zr'||n, (CASE WHEN n%18=0 THEN 'host_job' ELSE 'tool_run' END)::execution_kind, 'succeeded'::execution_state, 'confirmed',
		  'zp'||((n/18)%18), '` + testOwnerEmail + `', CASE WHEN n%18=0 THEN 'zh'||((n/324)%3) END, now()-(100000-n)*interval '10 s', now()-(100000-n)*interval '9 s',
		  jsonb_build_object('x',(SELECT string_agg(md5(n::text||i),'') FROM generate_series(1,20) i))
		 FROM generate_series(1,100000) n`,
		`INSERT INTO command(id,execution_id,host_id,project_id,kind,status,payload)
		 SELECT 'zc'||n, 'zr'||n, CASE WHEN n%18=0 THEN 'zh'||((n/324)%3) ELSE 'zh1' END, 'zp'||((n/18)%18),
		  CASE WHEN n%18<>0 THEN 'start' WHEN (n/972)%2=0 THEN 'readiness' ELSE 'prepare-checkout' END, 'completed',
		  jsonb_build_object('payload',jsonb_build_object('project',jsonb_build_object('repos',(SELECT string_agg(md5(n::text||i),'') FROM generate_series(1,60) i))))
		 FROM generate_series(1,100000) n`,
		`INSERT INTO event(id,execution_id,project_id,event_seq,type,at,payload)
		 SELECT 'ze'||n||'-'||k, 'zr'||n, 'zp'||((n/18)%18), k, CASE WHEN k=2 AND n%18=0 THEN 'readiness' ELSE 'system' END, now(),
		  jsonb_build_object('data',(SELECT string_agg(md5(n::text||k||i),'') FROM generate_series(1,CASE WHEN n%18=0 THEN 36 ELSE 2 END) i))
		 FROM generate_series(1,100000) n, generate_series(1,4) k`,
		"ANALYZE execution", "ANALYZE command", "ANALYZE event",
	} {
		if _, err := conn.Exec(e.ctx, s); err != nil {
			conn.Release()
			t.Fatal(err, s[:min(60, len(s))])
		}
	}
	conn.Release()
	text, err := os.ReadFile("queries/projects.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, sql, _ := strings.Cut(string(text), "-- name: ProjectHostPreparationLatest :many")
	sql, _, _ = strings.Cut(sql, ";")
	sql = strings.ReplaceAll(sql, "@project_ids", "$1")
	ids := []string{}
	for _, n := range strings.Fields("0 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17") {
		ids = append(ids, "zp"+n)
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		var role string
		if err := q.tx.QueryRow(q.ctx(), "SELECT current_user||' bypass='||rolbypassrls||' '||version() FROM pg_roles WHERE rolname=current_user").Scan(&role); err != nil {
			return err
		}
		t.Log("ROLE", role)
		_, err := walkingIndex(q, func() (int, error) {
			for range 2 {
				p, err := explainOne(q, sql, []any{ids})
				if err != nil {
					return 0, err
				}
				t.Log("PLAN WALKING\n" + p[:min(len(p), 9000)])
			}
			for range 8 {
				at := time.Now()
				rows, err := q.db().ProjectHostPreparationLatest(q.ctx(), ids)
				if err != nil {
					return 0, err
				}
				t.Log("CALL WALKING", len(rows), time.Since(at))
			}
			return 0, nil
		})
		if err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Error("the plans above are the result")
}
