package main

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"fleet/coordinator/db"
)

// The receipt queries execute under GLOBAL. Test the actual sqlc statements under the application role and RLS.
func TestPublishingReceiptAuditPlansUnderRLS(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,value,actor,project_id)
 SELECT 'receipt-plan-'||n,
  CASE WHEN n%4=0 THEN 'publishing:taskqorg/fleet' WHEN n%2=0 THEN 'publishing:TaskQOrg/Fleet' ELSE 'publishing:org/repo-'||(n%40) END,
  CASE WHEN n%3=0 THEN 'close_pr' ELSE 'publish_draft' END,
  jsonb_build_object('number',(n%1000)::text,'provider','github','host','github.com','repo','taskqorg/fleet','headSha',repeat('a',40),'state','CLOSED','commandId',n::text),
  'fixture',CASE WHEN n%10=0 THEN 'other' ELSE 'fleet' END
 FROM generate_series(1,60000) n`)
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,value,actor,project_id)
 SELECT id||'-unknown',target,'publish_draft_time_unknown',value,actor,project_id FROM audit_log
 WHERE id LIKE 'receipt-plan-%' AND publishing_number='12' AND field='publish_draft' LIMIT 12`)
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,value,actor,project_id,at) VALUES
 ('receipt-exact-original','publishing:taskqorg/fleet','publish_draft','{"commandId":"s2a-candidate","headSha":"original"}','fixture','fleet','2026-12-17T00:00:01Z'),
 ('receipt-exact-marker','publishing:taskqorg/fleet','publish_draft_superseded','{"commandId":"s2a-candidate","headSha":"original"}','fixture','fleet','2026-12-17T00:00:02Z'),
 ('receipt-other-json','publishing:taskqorg/fleet','publish_draft','{"commandId":"s2a-candidate","headSha":"different"}','fixture','fleet','2026-12-17T00:00:00Z'),
 ('receipt-legacy-missing','publishing:taskqorg/fleet','publish_draft','{"number":4,"legacy":true}','fixture','fleet','2026-12-17T00:00:03Z'),
 ('receipt-legacy-numeric','publishing:taskqorg/fleet','publish_draft','{"commandId":42,"number":4}','fixture','fleet','2026-12-17T00:00:04Z'),
 ('receipt-legacy-null','publishing:taskqorg/fleet','publish_draft','{"commandId":null,"number":4}','fixture','fleet','2026-12-17T00:00:05Z')`)
	// Reapply the exact migration after filling the table, with the coordinator's statement timeout.
	body, err := migrationFS.ReadFile("migrations/20261217T0519Z_audit_publishing_identity_index.sql")
	if err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `DROP INDEX audit_log_publishing_identity`)
	lifecycleSQL(t, e, `ALTER TABLE audit_log DROP COLUMN publishing_target, DROP COLUMN publishing_number, DROP COLUMN publishing_command_key`)
	started := time.Now()
	if err := e.ownerStore.Write(e.ctx, nil, nil, func(q *Request) error {
		if _, err := q.tx.Exec(q.ctx(), `SET LOCAL statement_timeout='20s'`); err != nil {
			return err
		}
		_, err := q.tx.Exec(q.ctx(), string(body))
		return err
	}); err != nil {
		t.Fatalf("populated migration: %v", err)
	}
	t.Logf("migration on 60000 rows: %s", time.Since(started))
	lifecycleSQL(t, e, `ANALYZE audit_log`)
	generated, err := os.ReadFile("db/audit.sql.go")
	if err != nil {
		t.Fatal(err)
	}
	statement := func(name string) string {
		t.Helper()
		_, tail, ok := strings.Cut(string(generated), "const "+name+" = `")
		if !ok {
			t.Fatalf("missing generated %s", name)
		}
		sql, _, ok := strings.Cut(tail, "`")
		if !ok {
			t.Fatal("missing statement end")
		}
		return sql
	}
	request := scopedRequest(e.ctx, e.app, &Person{Email: testOwnerEmail, Owner: true})
	if err := e.appStore.Write(e.ctx, request, []string{GLOBAL}, func(q *Request) error {
		var role string
		var rls bool
		if err := q.tx.QueryRow(q.ctx(), `SELECT current_user,row_security_active('audit_log'::regclass)`).Scan(&role, &rls); err != nil {
			return err
		}
		if role != "fleet_app" || !rls {
			return fmt.Errorf("expected fleet_app with RLS, got %s rls=%v", role, rls)
		}
		for _, tc := range []struct {
			name         string
			args         []any
			minIndexUses int
		}{
			{"auditOtherPublications", []any{"fleet", "publishing:taskqorg/fleet", int64(12), "github", "github.com", "taskqorg/fleet", []byte(`{"headSha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}`)}, 2},
			{"auditClosePublications", []any{"fleet", "publishing:taskqorg/fleet", int64(12), "github", "github.com", "taskqorg/fleet"}, 1},
		} {
			rows, err := q.tx.Query(q.ctx(), "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF, TIMING OFF) "+statement(tc.name), tc.args...)
			if err != nil {
				return err
			}
			var plan strings.Builder
			for rows.Next() {
				var line string
				if err := rows.Scan(&line); err != nil {
					rows.Close()
					return err
				}
				plan.WriteString(line + "\n")
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			text := plan.String()
			t.Logf("%s plan:\n%s", tc.name, text)
			bounded := 0
			for _, line := range strings.Split(text, "\n") {
				if strings.Contains(line, "Index Cond:") && strings.Contains(line, "project_id") && strings.Contains(line, "publishing_target") && strings.Contains(line, "publishing_number") {
					bounded++
				}
			}
			if strings.Count(text, "audit_log_publishing_identity") < tc.minIndexUses || bounded < tc.minIndexUses || strings.Contains(text, "Seq Scan on audit_log") {
				return fmt.Errorf("unbounded audit plan: %s", text)
			}
		}
		if _, err := q.tx.Exec(q.ctx(), "SET LOCAL plan_cache_mode='force_generic_plan'"); err != nil {
			return err
		}
		if _, err := q.tx.Exec(q.ctx(), "PREPARE receipt_exact_plan(jsonb,text,text) AS "+statement("auditPublishingReceiptAt")); err != nil {
			return err
		}
		defer func() { _, _ = q.tx.Exec(q.ctx(), "DEALLOCATE receipt_exact_plan") }()
		for _, tc := range []struct {
			status, payload string
			want            string
		}{
			{"exact", `{"commandId":"s2a-candidate","headSha":"original"}`, "2026-12-17T00:00:01Z"},
			{"same command different JSON", `{"commandId":"s2a-candidate","headSha":"missing"}`, ""},
			{"missing command", `{"number":4.0,"legacy":true}`, "2026-12-17T00:00:03Z"},
			{"numeric command", `{"commandId":42.0,"number":4.0}`, "2026-12-17T00:00:04Z"},
			{"null command", `{"commandId":null,"number":4.0}`, "2026-12-17T00:00:05Z"},
		} {
			at, err := q.db().AuditPublishingReceiptAt(q.ctx(), db.AuditPublishingReceiptAtParams{
				ProjectID: "fleet", Target: "publishing:taskqorg/fleet", Value: []byte(tc.payload),
			})
			if err != nil {
				return err
			}
			var got string
			if at.Valid {
				got = at.Time.UTC().Format(time.RFC3339)
			}
			if got != tc.want {
				return fmt.Errorf("%s: receipt time %q, want %q", tc.status, got, tc.want)
			}
		}
		rows, err := q.tx.Query(q.ctx(), `EXPLAIN (ANALYZE, BUFFERS, COSTS OFF, TIMING OFF)
 EXECUTE receipt_exact_plan('{"commandId":"s2a-candidate","headSha":"original"}','fleet','publishing:taskqorg/fleet')`)
		if err != nil {
			return err
		}
		var commandIndex, commandCondition bool
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				rows.Close()
				return err
			}
			t.Log(line)
			if strings.Contains(line, "audit_log_publishing_receipt_command") && strings.Contains(line, "actual rows=") {
				commandIndex = true
			}
			if strings.Contains(line, "Index Cond:") && strings.Contains(line, "publishing_command_key =") {
				commandCondition = true
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if !commandIndex || !commandCondition {
			return fmt.Errorf("typed receipt did not execute the command index under a generic plan and RLS")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
