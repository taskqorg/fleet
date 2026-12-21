package main

import (
	"fleet/coordinator/db"
	"fmt"
	"testing"
)

func TestTaskRunBudgetLateralEquivalence(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	const oldSQL = `-- name: TaskAgentRunCount :one
WITH runs AS (
  SELECT x.id FROM execution x WHERE x.task_id = $3::text
  UNION
  SELECT x.id FROM execution x WHERE x.review_task_id = $3::text
  UNION
  SELECT x.id FROM execution x WHERE x.data ? 'pipelineRunId' AND x.data->>'pipelineRunId' = ANY(ARRAY(
    SELECT p.id FROM execution p WHERE p.task_id = $3::text AND p.kind = 'pipeline_run' AND p.tombstoned_at IS NULL)))
SELECT count(*)::bigint
FROM runs JOIN execution e ON e.id = runs.id
WHERE e.kind = 'agent_run'
  AND e.tombstoned_at IS NULL
  AND NOT (e.data ? 'hostFaultOf')
  AND NOT (e.data ? 'resumeReplacedBy')
  AND NOT (e.state = 'cancelled' AND coalesce(e.data->>'automaticStop', '') = 'review-not-converging')
  AND NOT (e.state = 'failed' AND e.started_at IS NULL AND coalesce(e.problem, '') LIKE 'preparation failed%')
  AND ($1::boolean OR NOT (e.state IS NOT DISTINCT FROM 'cancelled' AND e.observation IS NOT DISTINCT FROM 'confirmed' AND e.started_at IS NULL AND e.tombstoned_at IS NULL
    AND e.data->>'automaticStop' IS NOT DISTINCT FROM 'superseded'
    AND e.data->>'stopDetail' IS NOT DISTINCT FROM 'stopped before dispatch'
    AND NOT (e.data ? 'hostOfflineLost')
    AND NOT (e.data ? 'hostFaultOf') AND NOT (e.data ? 'nativeResumeOf') AND NOT (e.data ? 'resumeReplacedBy')
    AND NOT EXISTS (SELECT 1 FROM execution r WHERE r.data @> jsonb_build_object('hostFaultOf', e.id) OR r.data @> jsonb_build_object('nativeResumeOf', e.id))
    AND (
      (EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind IN ('start', 'script'))
       AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind IN ('start', 'script')
         AND NOT (c.handed_out IS FALSE AND c.status IN ('pending', 'stopped'))))
      OR (e.host_id IS NULL AND EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind = 'stop')
       AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id
         AND (c.kind <> 'stop' OR c.handed_out IS TRUE OR c.status NOT IN ('pending', 'stopped')))))))
  AND (NOT (e.data ? 'nativeLaunchRejected') OR ($2::boolean
    AND NOT EXISTS (SELECT 1 FROM execution r WHERE r.data @> jsonb_build_object('nativeResumeOf', e.id) AND r.tombstoned_at IS NULL)))
`
	readOld := func(q *Request, task string, released, rejected bool) (int64, error) {
		return unscoped(q, func() (int64, error) {
			var n int64
			err := q.tx.QueryRow(q.ctx(), oldSQL, released, rejected, task).Scan(&n)
			return n, err
		})
	}
	// Additional exclusions, malformed JSON values and overlapping attribution.
	fixture, fs, _ := seedWriterTask(t, e, "equivalence cases", "result")
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,session_id,data) VALUES
 ('eq-hostfault','agent_run','succeeded','confirmed','fleet',$1,$2,'{"hostFaultOf":"old"}'),
 ('eq-replaced','agent_run','succeeded','confirmed','fleet',$1,$2,'{"resumeReplacedBy":"new"}'),
 ('eq-native','agent_run','failed','confirmed','fleet',$1,$2,'{"nativeLaunchRejected":true}'),
 ('eq-malformed','agent_run','succeeded','confirmed','fleet',$1,$2,'{"hostFaultOf":false,"nativeLaunchRejected":null}'),
 ('eq-not-converged','agent_run','cancelled','confirmed','fleet',$1,$2,'{"automaticStop":"review-not-converging"}'),
 ('eq-cancel-unknown','agent_run','cancelled','unconfirmed','fleet',$1,$2,'{"automaticStop":"superseded","stopDetail":"stopped before dispatch"}')`, fixture, fs)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,data) VALUES('eq-pipeline','pipeline_run','succeeded','fleet',$1,'{}')`, fixture)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,review_task_id,data) VALUES('eq-pipeline-step','agent_run','succeeded','fleet',$1,$1,'{"pipelineRunId":"eq-pipeline"}')`, fixture)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,data)
		SELECT id,'agent_run','cancelled','confirmed','fleet',$1,
		       '{"automaticStop":"superseded","stopDetail":"stopped before dispatch"}'::jsonb
		FROM unnest(ARRAY['eq-release','eq-hidden-replacement','eq-tombstone-replacement','123']) id`, fixture)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,kind,status,project_id,handed_out)
		SELECT 'eq-stop-'||id,id,'stop','stopped','fleet',false
		FROM unnest(ARRAY['eq-release','eq-hidden-replacement','eq-tombstone-replacement','123']) id`)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,data,tombstoned_at) VALUES
		('eq-visible-dual','agent_run','succeeded','fleet','{"hostFaultOf":"eq-release","nativeResumeOf":"eq-release"}',NULL),
		('eq-other-project','agent_run','succeeded','specq','{"nativeResumeOf":"eq-hidden-replacement"}',NULL),
		('eq-deleted','agent_run','succeeded','fleet','{"hostFaultOf":"eq-tombstone-replacement","nativeResumeOf":"eq-native"}',now()),
		('eq-not-string','agent_run','succeeded','fleet','{"hostFaultOf":123,"nativeResumeOf":["123"]}',NULL)`)
	// All four modes compare the legacy and candidate query.
	compareTasks := []string{fixture}
	for _, task := range compareTasks {
		err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			for _, released := range []bool{false, true} {
				for _, rejected := range []bool{false, true} {
					old, err := readOld(q, task, released, rejected)
					if err != nil {
						return err
					}
					got, err := unscoped(q, func() (int64, error) {
						return q.db().TaskAgentRunCount(q.ctx(), db.TaskAgentRunCountParams{TaskID: task, WithReleased: released, WithPendingRejected: rejected})
					})
					if err != nil {
						return err
					}
					if old != got {
						return fmt.Errorf("count mismatch old %d new %d", old, got)
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	// Check both statements under actual fleet_app RLS, rather than unscoped.
	for _, scope := range []string{"fleet", "unrelated-project"} {
		err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			if _, err := q.tx.Exec(q.ctx(), `SELECT set_config('fleet.project_ids',$1,true)`, scope); err != nil {
				return err
			}
			for _, released := range []bool{false, true} {
				for _, rejected := range []bool{false, true} {
					var old int64
					if err := q.tx.QueryRow(q.ctx(), oldSQL, released, rejected, fixture).Scan(&old); err != nil {
						return err
					}
					got, err := q.db().TaskAgentRunCount(q.ctx(), db.TaskAgentRunCountParams{TaskID: fixture, WithReleased: released, WithPendingRejected: rejected})
					if err != nil {
						return err
					}
					if old != got || (scope == "fleet" && got == 0) || (scope != "fleet" && got != 0) {
						return fmt.Errorf("RLS scope %s old=%d new=%d", scope, old, got)
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

}
