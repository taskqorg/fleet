package main

import (
	"fmt"
	"testing"

	"fleet/coordinator/db"
)

func TestTaskRunBudgetLazyReverseReferenceParity(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)

	seed := func(slots ...string) string {
		t.Helper()
		task := newID()
		lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state) VALUES ($1,$1,'fleet','paused')`, task)
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id)
			VALUES ($1||'-live-1','agent_run','succeeded','fleet',$1),
			       ($1||'-live-2','agent_run','succeeded','fleet',$1)`, task)
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,data)
			SELECT id,'agent_run','cancelled','confirmed','fleet',$1,
			       '{"automaticStop":"superseded","stopDetail":"stopped before dispatch"}'::jsonb
			FROM unnest($2::text[]) id`, task, slots)
		lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,kind,status,project_id,handed_out)
			SELECT 'lazy-release-command-'||id,id,'start','stopped','fleet',false
			FROM unnest($1::text[]) id`, slots)
		return task
	}
	malformed := []string{"77", "true", "null", `["control"]`, `{"kind": "control"}`, "raw-container"}
	valid := []string{"lazy-host", "lazy-native", "lazy-same", "lazy-mixed-host", "lazy-no-match"}
	visibility := []string{"lazy-cross-project", "lazy-tombstone", "lazy-visible-release"}
	malformedTask := seed(malformed...)
	validTask := seed(valid...)
	visibleTask := seed(visibility...)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,data,tombstoned_at)
		VALUES
		  ('lazy-numeric-link','agent_run','succeeded','fleet','{"hostFaultOf":77,"nativeResumeOf":"irrelevant"}',NULL),
		  ('lazy-bool-link','agent_run','succeeded','fleet','{"nativeResumeOf":true}',NULL),
		  ('lazy-null-link','agent_run','succeeded','fleet','{"hostFaultOf":null}',NULL),
		  ('lazy-array-link','agent_run','succeeded','fleet','{"hostFaultOf":"lazy-mixed-host","nativeResumeOf":["control"]}',NULL),
		  ('lazy-object-link','agent_run','succeeded','fleet','{"hostFaultOf":{"kind":"control"}}',NULL),
		  ('lazy-top-array','agent_run','succeeded','fleet','["hostFaultOf","nativeResumeOf","raw-container"]',NULL),
		  ('lazy-top-string','agent_run','succeeded','fleet','"hostFaultOf"',NULL),
		  ('lazy-dual-links','agent_run','succeeded','fleet','{"hostFaultOf":"lazy-host","nativeResumeOf":"lazy-native"}',NULL),
		  ('lazy-same-links','agent_run','succeeded','fleet','{"hostFaultOf":"lazy-same","nativeResumeOf":"lazy-same"}',NULL),
		  ('lazy-cross-link','agent_run','succeeded','specq','{"hostFaultOf":"lazy-cross-project"}',NULL),
		  ('lazy-tombstone-link','agent_run','succeeded','fleet','{"nativeResumeOf":"lazy-tombstone"}',now())`)

	for _, scope := range []struct {
		name, projects, deleted string
		visibleExact            int64
	}{
		{"wildcard", "*", "off", 3},
		{"wildcard deleted", "*", "on", 4},
		{"fleet", "fleet", "off", 2},
		{"fleet deleted", "fleet", "on", 3},
	} {
		for _, fixture := range []struct {
			name, task string
			slots      []string
			want       int64
		}{
			{"non-string values match only their textual rendering", malformedTask, malformed, 2},
			{"valid dual, repeated and mixed references", validTask, valid, 6},
			{"cross-project and tombstoned replacements", visibleTask, visibility, scope.visibleExact},
		} {
			t.Run(scope.name+"/"+fixture.name, func(t *testing.T) {
				err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
					if _, err := q.tx.Exec(q.ctx(), "SELECT set_config('fleet.project_ids',$1,true), set_config('fleet.deleted',$2,true)", scope.projects, scope.deleted); err != nil {
						return err
					}
					var role string
					var rls bool
					if err := q.tx.QueryRow(q.ctx(), `SELECT current_user,
						row_security_active('execution') AND row_security_active('command')
						AND (SELECT bool_and(relforcerowsecurity) FROM pg_class WHERE oid IN ('execution'::regclass,'command'::regclass))`).Scan(&role, &rls); err != nil {
						return err
					}
					if role != "fleet_app" || !rls {
						return fmt.Errorf("expected FORCE RLS under fleet_app, got %s/%t", role, rls)
					}
					exact, err := q.db().TaskAgentRunCount(q.ctx(), db.TaskAgentRunCountParams{TaskID: fixture.task})
					if err != nil {
						return err
					}
					if exact != fixture.want {
						return fmt.Errorf("original exact count %d, want %d", exact, fixture.want)
					}
					const lower int64 = 2
					upper := lower + int64(len(fixture.slots))
					for _, audited := range []int64{exact - 1, exact, upper} {
						result, err := q.db().TaskRunBudgetAuditedLiveNoop(q.ctx(), db.TaskRunBudgetAuditedLiveNoopParams{
							TaskID: fixture.task, Budget: 1, Audited: audited,
						})
						if err != nil {
							return err
						}
						if result.Noop != (exact <= audited) || result.IntervalNoop != (upper <= audited) ||
							result.ReleaseThresholdEligible != (lower <= audited && audited < upper) {
							return fmt.Errorf("audited %d, exact %d, bounds %d–%d: %+v", audited, exact, lower, upper, result)
						}
					}
					for _, budget := range []int64{exact, exact + 1, upper + 1} {
						outcome, err := q.db().TaskRunBudgetUnauditedLiveNoop(q.ctx(), db.TaskRunBudgetUnauditedLiveNoopParams{
							TaskID: fixture.task, Budget: budget,
						})
						if err != nil {
							return err
						}
						want := "at_or_over"
						if exact < budget {
							want = "below_clear"
						}
						if outcome != want {
							return fmt.Errorf("budget %d, exact %d: %s, want %s", budget, exact, outcome, want)
						}
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
