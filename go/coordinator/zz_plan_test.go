package main

import (
	"fleet/contract"
	"fmt"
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
		"ALTER TABLE execution DISABLE TRIGGER USER", "ALTER TABLE session DISABLE TRIGGER USER", "ALTER TABLE bot DISABLE TRIGGER USER", "ALTER TABLE bot_revision DISABLE TRIGGER USER",
		`INSERT INTO bot(id,project_id,director,revision) SELECT 'zb'||b,'specq','` + testOwnerEmail + `',1 FROM generate_series(1,9) b`,
		`INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
		 SELECT 'zb'||b,1,'Bot'||b,'','pm','','','','',false,'{}' FROM generate_series(1,9) b`,
		`INSERT INTO session(id,project_id,directed_by,bot_id,subject) SELECT 'zs'||n,'specq','` + testOwnerEmail + `',CASE WHEN n<=889 THEN 'zb1' WHEN n<=1229 THEN 'zb2' WHEN n<=1233 THEN 'zb3' WHEN n<=1307 THEN 'zb4' WHEN n<=1311 THEN 'zb5' WHEN n<=1323 THEN 'zb'||(6+n%4) END, CASE WHEN n%200=1 OR n>1229 THEN NULL ELSE 'x'||n END FROM generate_series(1,9580) n`,
		`INSERT INTO execution(id,kind,state,observation,project_id,directed_by,session_id,bot_id,started_at,data)
		 SELECT 'zr'||n, (CASE WHEN n%8=0 THEN 'agent_run' WHEN n%8=1 THEN 'host_job' ELSE 'tool_run' END)::execution_kind, (CASE WHEN n>204900 AND n%8=0 THEN 'running' ELSE 'succeeded' END)::execution_state,'confirmed','specq','` + testOwnerEmail + `',
		  'zs'||(1+(n/8)%9580), s.bot_id, now()-(246200-n)*interval '10 s', jsonb_build_object('x',repeat(md5(n::text),20))
		 FROM generate_series(1,205000) n LEFT JOIN session s ON s.id='zs'||(1+(n/8)%9580) AND n<0`,
		`INSERT INTO execution(id,kind,state,observation,project_id,directed_by,session_id,bot_id,started_at,data)
		 SELECT 'zq'||n, (CASE WHEN n%11<4 THEN 'agent_run' ELSE 'tool_run' END)::execution_kind, (CASE WHEN n=41404 THEN 'running' ELSE 'succeeded' END)::execution_state,'confirmed','specq','` + testOwnerEmail + `',
		  'zs'||x.s, CASE WHEN x.s<=889 THEN 'zb1' WHEN x.s<=1229 THEN 'zb2' WHEN x.s<=1233 THEN 'zb3' WHEN x.s<=1307 THEN 'zb4' WHEN x.s<=1311 THEN 'zb5' ELSE 'zb'||(6+x.s%4) END, now()-(41500-n)*interval '20 s', jsonb_build_object('x',repeat(md5(n::text),20))
		 FROM generate_series(1,41500) n CROSS JOIN LATERAL (SELECT CASE WHEN n%100<64 THEN 1+n%889 WHEN n%100<86 THEN 890+n%340 WHEN n%100<95 THEN 1230+n%4 WHEN n%100<98 THEN 1234+n%74 WHEN n%1000<999 THEN 1308+n%4 ELSE 1312+n%12 END AS s) x`,
		"ANALYZE execution", "ANALYZE session", "ANALYZE bot", "ANALYZE bot_revision", "ANALYZE artifact",
	} {
		at := time.Now()
		_, err := conn.Exec(e.ctx, s)
		t.Log(time.Since(at), s[:min(40, len(s))])
		if err != nil {
			conn.Release()
			t.Fatal(err, s[:min(60, len(s))])
		}
	}
	conn.Release()
	person := e.app.peopleSnapshot().person(testOwnerEmail)
	if err := e.app.store.Read(e.ctx, &Request{app: e.app, person: person}, func(q *Request) error {
		rec := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
		if st, ok := txLockStates.Load(q.tx); ok {
			txLockStates.Store(rec, st)
		}
		defer func() { txLockStates.Delete(rec); endHooks.Delete(rec) }()
		sub := *q
		sub.tx = rec
		at := time.Now()
		r, err := botList(&sub, &contract.BotListRequest{})
		t.Log("bots", len(r.Bots), time.Since(at), err)
		const join = `LEFT JOIN session cv ON cv.id = (
  SELECT cs.id FROM session cs WHERE cs.bot_id = b.id AND cs.subject IS NULL AND cs.start_request IS NULL AND cs.tombstoned_at IS NULL
  ORDER BY cs.archived_at NULLS FIRST, cs.seq DESC LIMIT 1
)
`
		const scalar = `(SELECT cs.id FROM session cs WHERE cs.bot_id = b.id AND cs.subject IS NULL AND cs.start_request IS NULL AND cs.tombstoned_at IS NULL
  ORDER BY cs.archived_at NULLS FIRST, cs.seq DESC LIMIT 1) AS conversation_id`
		alts := []string{"", "scalar", "coalesce"}
		_, err = walkingIndex(q, func() (int, error) {
			for _, sql := range []string{
				"SELECT e.id FROM execution e WHERE e.state IN ('preparing','running','waiting') ORDER BY e.seq DESC LIMIT 20",
				"SELECT e.id FROM execution e WHERE e.bot_id='zb1' AND e.state IN ('preparing','running','waiting') ORDER BY e.seq DESC LIMIT 20",
				"SELECT e.id FROM execution e WHERE e.bot_id='zb1' AND e.kind='agent_run' AND e.tombstoned_at IS NULL AND e.state IN ('preparing','running','waiting') ORDER BY e.seq DESC LIMIT 20",
				"SELECT version()||(SELECT string_agg(c.relname||' '||c.reltuples||' '||c.relpages||' '||i.indisvalid||i.indcheckxmin||pg_get_indexdef(c.oid),'; ') FROM pg_class c JOIN pg_index i ON i.indexrelid=c.oid WHERE c.relname IN ('execution_active_seq','execution_bot_seq')) FROM pg_sleep(0)",
			} {
				if strings.Contains(sql, "version()") {
					var v string
					err := q.tx.QueryRow(q.ctx(), sql).Scan(&v)
					t.Log("SMALL", v, err)
					continue
				}
				p, err := explainOne(q, sql, nil)
				t.Log("SMALL", sql, err, "\n"+p)
			}
			for _, sql := range rec.order {
				if !strings.Contains(sql, "-- name: BotList ") {
					continue
				}
				for i, alt := range alts {
					text := sql
					if i > 0 {
						_ = alt
						text = strings.Replace(strings.Replace(sql, join, "", 1), "cv.id AS conversation_id", scalar, 1)
						if i == 2 {
							const old = "WHERE e.bot_id = b.id AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL\n      AND e.state IN"
							if !strings.Contains(text, old) {
								return 0, fmt.Errorf("no active part: %s", text)
							}
							text = strings.Replace(text, old, strings.Replace(old, "e.bot_id = b.id", "coalesce(e.bot_id, '') = b.id", 1), 1)
						}
						if strings.Contains(text, "cv.id") {
							return 0, fmt.Errorf("not replaced: %s", text)
						}
					}
					for range 2 {
						p, err := explainOne(q, text, rec.by[sql].args)
						if err != nil {
							return 0, err
						}
						if strings.Contains(p, "Execution Time") {
							t.Log(i, p[strings.Index(p, "Planning Time"):])
						}
						defer t.Log("PLAN", i, "\n"+p)
					}
				}
			}
			return 0, nil
		})
		for _, sql := range rec.order {
			if strings.Contains(sql, "-- name: BotList ") {
				for _, text := range []string{sql, strings.Replace(sql, "WHERE e.bot_id = b.id AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL\n      AND e.state IN", "WHERE coalesce(e.bot_id, '') = b.id AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL\n      AND e.state IN", 1)} {
					p, err := explainOne(q, text, rec.by[sql].args)
					t.Log("SORTING ON", text != sql, err, "\n"+p)
				}
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	t.Error("the plans above are the result")
}
