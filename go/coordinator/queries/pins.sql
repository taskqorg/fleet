-- Component pin watch (pins_watch.go, docs/designs/fleet-host-updates.md step 9): ended agent runs of the last 8 days per
-- host, harness and harness version, outside the Lab, with their failures and the first start of each version.

-- name: PinsWatchRuns :many
SELECT e.host_id::text AS host_id, e.harness::text AS harness, coalesce(e.harness_version,'')::text AS harness_version,
 (count(*) FILTER (WHERE e.state='failed'))::bigint AS failed, count(*)::bigint AS total, min(e.started_at)::timestamptz AS first_at
FROM execution e
WHERE e.kind IN ('agent_run','child_agent') AND e.started_at > now()-interval '8 days' AND e.ended_at IS NOT NULL
 AND e.host_id IS NOT NULL AND e.experiment_id IS NULL AND e.harness = ANY(@harnesses::text[])
GROUP BY 1,2,3;

-- name: PinsRunning :many
-- The host qualifications (pins_qualify.go) that have not ended, with their group (pins:cli:<head sha>), and the stopped
-- ones that still have a run without a start: it was at a host, or not created yet, when its qualification ended.
SELECT x.id, coalesce(x.lab_group,'')::text AS lab_group, (x.state='stopped')::boolean AS stopped, coalesce(x.stop_reason,'')::text AS stop_reason
FROM experiment x WHERE x.pipeline_id=sqlc.arg(pipeline)::text AND x.tombstoned_at IS NULL AND (x.state IN ('running','paused')
 OR x.state='stopped' AND EXISTS(SELECT 1 FROM execution e WHERE e.experiment_id=x.id AND e.kind='agent_run' AND e.state='preparing' AND e.tombstoned_at IS NULL))
ORDER BY x.seq;

-- name: PinsTrialAgents :many
-- The agent run of each trial of a host qualification: whether the CLI started, and why the run waits or ended.
SELECT id, coalesce(data->>'pipelineRunId','')::text AS run_id, state::text AS state, coalesce(problem,'')::text AS problem,
 (started_at IS NOT NULL)::boolean AS started, coalesce((data->>'createdAt')::numeric,0)::bigint AS created_at,
 coalesce(data->>'waitDetail','')::text AS wait_detail, coalesce(data->>'automaticStop','')::text AS automatic_stop, coalesce(data->'error'->>'message','')::text AS error
FROM execution WHERE experiment_id=sqlc.arg(experiment_id)::text AND kind='agent_run' AND tombstoned_at IS NULL AND NOT data ? 'hostFaultOf' ORDER BY seq;
