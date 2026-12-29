-- name: ProblemTypicalClear :one
-- How long this kind of signal (its rule, else its source) usually stays open: the median of its finished openings. One
-- that somebody worked on or closed by hand counts as "never by itself" (infinity). The row of a Problem that never
-- returned holds its one opening; a return overwrites the row, so the others are read from the audit: one
-- read by key for each Problem (OFFSET 0 keeps that order), whose rows count to the opening before them. The key is
-- finished in the materialized step: built beside the comparison, row security takes the index away (S2a). The quiet time
-- before the close of a rule's Problem (problemQuiet) does not count.
WITH signal AS MATERIALIZED (
  SELECT p.*, 'problem:P-' || p.seq AS target FROM problem p WHERE coalesce(nullif(p.rule, ''), p.source) = @kind::text
), finished AS (
  SELECT extract(epoch FROM CASE WHEN p.source = 'rules' THEN least(p.closed_at, p.seen_at) ELSE p.closed_at END - p.opened_at)::float8 AS seconds,
    p.close_reason = 'cleared' AND p.phase = 'new' AND p.work = '' AS by_itself
  FROM signal p WHERE p.state = 'closed' AND p.reopened = 0
  UNION ALL
  SELECT extract(epoch FROM max(h.at - CASE WHEN h.why LIKE '% has not reported it for 30 minutes.' THEN interval '30 minutes' ELSE '0' END) FILTER (WHERE h.field = 'close') - max(h.at) FILTER (WHERE h.field = 'open'))::float8,
    bool_and(CASE h.field WHEN 'close' THEN h.value #>> '{}' = 'cleared' ELSE h.field = 'open' END)
  FROM (SELECT p.seq AS problem, a.*, count(*) FILTER (WHERE a.field = 'open') OVER (PARTITION BY p.seq ORDER BY a.seq) AS opening
    FROM signal p CROSS JOIN LATERAL (SELECT l.seq, l.at, l.field, l.value, l.payload->>'reason' AS why FROM audit_log l
      WHERE l.target = p.target AND l.field IN ('open', 'close', 'phase', 'work') OFFSET 0) a
    WHERE p.reopened > 0) h
  WHERE h.opening > 0 GROUP BY h.problem, h.opening HAVING bool_or(h.field = 'close')
)
SELECT (count(*) > 0)::bool AS known,
  coalesce(percentile_disc(0.5) WITHIN GROUP (ORDER BY CASE WHEN by_itself THEN seconds ELSE 'infinity' END), 'infinity')::float8 AS seconds
FROM finished;

-- name: ProblemFilterWait :exec
UPDATE problem SET wake_reason = 'filter-wait' WHERE id = $1 AND wake_reason = 'back';

-- name: ProblemFilterPending :many
SELECT id, phase_at, reopened, coalesce(nullif(rule, ''), source)::text AS kind
FROM problem WHERE state = 'open' AND wake_reason = 'filter-wait' AND misses < 2;

-- name: ProblemFilterRelease :exec
UPDATE problem SET wake_reason = 'back'
WHERE id = $1 AND reopened = $2 AND state = 'open' AND wake_reason = 'filter-wait';

-- name: ProblemWakeFamilies :many
-- Keep the individual Problem codes so duty can inspect and act on each reason.
SELECT p.id, coalesce(p.data->>'taskId', '')::text AS task_id,
 coalesce(E'\nOther open reasons:' || string_agg(E'\nP-' || s.seq || ': ' || to_json(left(s.text, 300)), '' ORDER BY s.seq), '')::text AS reasons
FROM problem p LEFT JOIN problem s ON s.state = 'open' AND s.tombstoned_at IS NULL AND s.id <> p.id
 AND nullif(p.data->>'taskId', '') = s.data->>'taskId'
 AND s.project_id IS NOT DISTINCT FROM p.project_id
WHERE p.id = ANY(@ids::text[]) AND p.state = 'open' AND p.tombstoned_at IS NULL
 AND (p.severity = 'critical' OR p.wake_reason IS DISTINCT FROM 'filter-wait')
GROUP BY p.id HAVING p.severity = 'critical'
 OR NOT coalesce(bool_or(s.woken_at IS NOT NULL AND (p.woken_at IS NULL OR s.seq < p.seq)), false);
