-- name: ScheduleDates :many
-- The dates that other records carry, soonest first (schedule_view): a task's start time, the end of a Problem's
-- snooze, the end day of an active connection key, the end of a balancing setting. Each table's row security decides
-- what the caller sees. A Problem gives its code, never its words.
SELECT 'task'::text AS kind, t.id::text AS id, coalesce(t.code, '')::text AS code, coalesce(t.project_id, '')::text AS project_id,
       t.title::text AS title, t.not_before::timestamptz AS due_at, coalesce(t.created_by, '')::text AS set_by
FROM task t WHERE t.state IN ('queued', 'waiting') AND t.not_before > now()
UNION ALL
SELECT 'problem'::text, p.id::text, ('P-' || p.seq)::text, coalesce(p.project_id, '')::text, ''::text, p.snoozed_until::timestamptz, ''::text
FROM problem p WHERE p.state = 'open' AND p.phase = 'snoozed' AND p.snoozed_until > now()
UNION ALL
SELECT 'key'::text, k.id::text, ''::text, coalesce(k.project_id, '')::text, k.connection_id::text, (k.payload->>'expiresAt')::date::timestamptz, ''::text
FROM connection_key k WHERE k.state = 'active' AND k.payload->>'expiresAt' ~ '^\d{4}-\d{2}-\d{2}$'
UNION ALL
SELECT 'balance'::text, a.id::text, ''::text, coalesce(a.project_id, '')::text, (a.target || ' ' || a.field)::text,
       to_timestamp(coalesce(a.payload->>'until', a.value->>'until')::bigint / 1000.0)::timestamptz, a.actor::text
FROM audit_log a
WHERE ((a.field IN ('intake', 'maxConcurrent', 'only', 'take', 'weights', 'switchPct') AND a.payload ? 'until' AND (a.payload->>'until')::bigint > (extract(epoch FROM now()) * 1000)::bigint)
    OR ((a.field = 'preference' OR a.field LIKE 'harnessPreferences.%' OR a.field LIKE 'modelPreferences.%')
        AND a.value ? 'until' AND (a.value->>'until')::bigint > (extract(epoch FROM now()) * 1000)::bigint))
  AND NOT EXISTS (SELECT 1 FROM audit_log n WHERE n.target = a.target AND n.field = a.field AND n.seq > a.seq)
ORDER BY due_at, id;
