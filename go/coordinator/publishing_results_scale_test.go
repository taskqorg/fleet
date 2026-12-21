package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/coordinator/db"
)

// The query before P-4078 / T-FLT-1199: every publishing audit row was read once per linked execution (14.6 s on
// 17k rows in production). Kept as the reference the indexed query must agree with.
const oldThreadPublishingResults = `WITH observations AS (
  SELECT p.id, p.seq, p.project_id, p.value,
    p.value->>'sourceExecutionId' AS source_id,
    jsonb_build_array(p.value->>'provider', lower(p.value->>'host'),
      lower(p.value->>'repo'), p.value->'number') AS request_key
  FROM audit_log p
  WHERE split_part(p.target, ':', 1)='publishing'
    AND jsonb_typeof(p.value->'number')='number' AND p.value->'number' > '0'::jsonb
    AND coalesce(p.value->>'error','')=''
    AND p.project_id IN (SELECT e.project_id FROM execution e WHERE e.id=ANY($2::text[]))
), linked AS (
  SELECT DISTINCT ON (e.id) e.id AS execution_id, p.project_id, p.request_key
  FROM execution e JOIN observations p ON p.project_id=e.project_id AND p.source_id=e.id
  WHERE e.id=ANY($2::text[])
  ORDER BY e.id, p.seq DESC
)
SELECT l.execution_id, p.value FROM linked l
CROSS JOIN LATERAL (
  SELECT x.value FROM observations x
  WHERE x.project_id=l.project_id AND x.request_key=l.request_key
  ORDER BY x.seq DESC LIMIT 1
) p
WHERE cardinality($1::text[])=0 OR EXISTS (
  SELECT 1 FROM observations c WHERE c.id=ANY($1::text[])
    AND c.project_id=l.project_id AND c.request_key=l.request_key
);`

// Production-sized publishing history: 17k audit rows over 600 acceptance executions, as a questions_list of every
// acceptance question reads them. The reply must equal the reference query's and fit the inbox read budget.
func TestThreadPublishingResultsAtProductionSize(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, kind, state)
		SELECT 'pr-exec-' || i, (ARRAY['hello-world','specq','hello-world'])[1 + i % 3], 'agent_run', 'succeeded'
		FROM generate_series(1, 600) i`)
	lifecycleSQL(t, e, `INSERT INTO audit_log (id, target, field, value, actor, project_id)
		SELECT 'pr-audit-' || i, 'publishing:o/r' || (i % 200), 'status',
		 jsonb_build_object('provider','github','host','GitHub.com','repo','o/R' || (i % 200),'number', 1 + i % 200,
		  'sourceExecutionId','pr-exec-' || (1 + (i % 600)), 'state','open') ||
		 CASE WHEN i % 13 = 0 THEN '{"error":"invented"}'::jsonb ELSE '{}'::jsonb END,
		 'invented', (ARRAY['hello-world','specq','hello-world'])[1 + (1 + (i % 600)) % 3]
		FROM generate_series(1, 17000) i`)
	lifecycleSQL(t, e, `ANALYZE audit_log, execution`)
	ids := make([]string, 0, 600)
	for i := 1; i <= 600; i++ {
		ids = append(ids, fmt.Sprintf("pr-exec-%d", i))
	}
	read := func(q *Request, sql string, changed []string) (map[string]string, error) {
		rows, err := q.tx.Query(q.ctx(), sql, changed, ids)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var id string
			var v []byte
			if err := rows.Scan(&id, &v); err != nil {
				return nil, err
			}
			out[id] = string(v)
		}
		return out, rows.Err()
	}
	q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
	err := e.appStore.Read(e.ctx, q, func(q *Request) error {
		for _, changed := range [][]string{{}, {"pr-audit-17", "pr-audit-9999"}} {
			want, err := read(q, oldThreadPublishingResults, changed)
			if err != nil {
				return err
			}
			rs, err := db.New(q.tx).ThreadPublishingResults(q.ctx(), db.ThreadPublishingResultsParams{Ids: ids, Changed: changed})
			if err != nil {
				return err
			}
			got := map[string]string{}
			for _, r := range rs {
				got[r.ExecutionID] = string(r.Value)
			}
			if len(got) == 0 || len(got) != len(want) {
				t.Fatalf("changed=%v: %d rows, reference %d", changed, len(got), len(want))
			}
			for id, v := range want {
				if got[id] != v {
					t.Fatalf("changed=%v: %s = %s, reference %s", changed, id, got[id], v)
				}
			}
		}
		var samples []time.Duration
		for range 20 {
			start := time.Now()
			if _, err := db.New(q.tx).ThreadPublishingResults(q.ctx(), db.ThreadPublishingResultsParams{Ids: ids, Changed: []string{}}); err != nil {
				return err
			}
			samples = append(samples, time.Since(start))
		}
		slices.Sort(samples)
		t.Logf("new query p95 %s over %d calls", samples[19], len(samples))
		if samples[19] > 100*time.Millisecond {
			t.Errorf("ThreadPublishingResults p95 %s exceeds the 100 ms inbox read budget", samples[19])
		}
		start := time.Now()
		if _, err := read(q, oldThreadPublishingResults, []string{}); err != nil {
			return err
		}
		t.Logf("reference query %s", time.Since(start))
		rec := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
		if _, err := db.New(rec).ThreadPublishingResults(q.ctx(), db.ThreadPublishingResultsParams{Ids: ids, Changed: []string{}}); err != nil {
			return err
		}
		rows, err := q.tx.Query(q.ctx(), "EXPLAIN "+rec.order[0], []string{}, ids)
		if err != nil {
			return err
		}
		defer rows.Close()
		var plan []string
		for rows.Next() {
			var l string
			rows.Scan(&l)
			plan = append(plan, l)
		}
		if p := strings.Join(plan, "\n"); strings.Contains(p, "Seq Scan on audit_log") {
			t.Errorf("publishing results are not read through an index:\n%s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
