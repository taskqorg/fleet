package main

import (
	"strings"
	"testing"

	"fleet/coordinator/db"
)

func TestSessionsByStartRequestUsesPartialIndexes(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `
		INSERT INTO session (id, project_id, payload)
		SELECT 'sr-filler-' || i, 'a', jsonb_build_object('startRequest', 'req-filler-' || i, 'pad', repeat('x', 400))
		FROM generate_series(1, 500) i;
		INSERT INTO session (id, project_id, payload)
		VALUES
			('sr-direct', 'a', '{"startRequest":"req-direct-1"}'::jsonb),
			('sr-alias',  'a', '{"startRequest":"req-other","startAliases":["req-alias-1","req-alias-2"]}'::jsonb);
		ANALYZE session;
	`)

	cases := []struct {
		name    string
		req     string
		wantIDs []string
	}{
		{name: "direct startRequest match", req: "req-direct-1", wantIDs: []string{"sr-direct"}},
		{name: "alias startAliases match", req: "req-alias-2", wantIDs: []string{"sr-alias"}},
		{name: "no match", req: "req-missing", wantIDs: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var rows []db.Session
			var plan []string
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				var err error
				rows, err = q.db().SessionsByStartRequest(q.ctx(), tc.req)
				if err != nil {
					return err
				}
				rs, err := q.tx.Query(q.ctx(), `EXPLAIN SELECT * FROM session
					WHERE start_request = $1::text
					   OR (has_start_aliases AND payload->'startAliases' @> jsonb_build_array($1::text))
					ORDER BY seq`, tc.req)
				if err != nil {
					return err
				}
				defer rs.Close()
				for rs.Next() {
					var line string
					if err := rs.Scan(&line); err != nil {
						return err
					}
					plan = append(plan, line)
				}
				return rs.Err()
			}); err != nil {
				t.Fatalf("query/explain: %v", err)
			}
			if len(rows) != len(tc.wantIDs) {
				t.Fatalf("rows = %d, want %d", len(rows), len(tc.wantIDs))
			}
			for i, want := range tc.wantIDs {
				if rows[i].ID != want {
					t.Fatalf("row[%d].ID = %q, want %q", i, rows[i].ID, want)
				}
			}
			joined := strings.Join(plan, "\n")
			if strings.Contains(joined, "Seq Scan on session") {
				t.Fatalf("expected index plan without Seq Scan:\n%s", joined)
			}
			if !strings.Contains(joined, "session_start_request") || !strings.Contains(joined, "session_has_start_aliases") {
				t.Fatalf("expected both partial indexes in plan:\n%s", joined)
			}
		})
	}
}
