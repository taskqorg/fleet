-- What a filter before the bot's wake would decide (problem_filter.go).

-- name: ProblemTypicalClear :one
-- How long this kind of signal (its rule, else its source) usually stays open: the median of its finished openings. One
-- that somebody worked on or closed by hand counts as "never by itself" (infinity). The row of a Problem that never
-- returned holds its one opening; a return overwrites the row, so the others are read from the audit: one
-- read by key for each Problem (OFFSET 0 keeps that order), whose rows count to the opening before them.
WITH signal AS (
  SELECT p.* FROM problem p WHERE coalesce(nullif(p.rule, ''), p.source) = @kind::text
), finished AS (
  SELECT extract(epoch FROM p.closed_at - p.opened_at)::float8 AS seconds,
    p.close_reason = 'cleared' AND p.phase = 'new' AND p.work = '' AS by_itself
  FROM signal p WHERE p.state = 'closed' AND p.reopened = 0
  UNION ALL
  SELECT extract(epoch FROM max(h.at) FILTER (WHERE h.field = 'close') - max(h.at) FILTER (WHERE h.field = 'open'))::float8,
    bool_and(CASE h.field WHEN 'close' THEN h.value #>> '{}' = 'cleared' ELSE h.field = 'open' END)
  FROM (SELECT p.seq AS problem, a.*, count(*) FILTER (WHERE a.field = 'open') OVER (PARTITION BY p.seq ORDER BY a.seq) AS opening
    FROM signal p CROSS JOIN LATERAL (SELECT l.seq, l.at, l.field, l.value FROM audit_log l
      WHERE l.target = 'problem:P-' || p.seq AND l.field IN ('open', 'close', 'phase', 'work') OFFSET 0) a
    WHERE p.reopened > 0) h
  WHERE h.opening > 0 GROUP BY h.problem, h.opening HAVING bool_or(h.field = 'close')
)
SELECT (count(*) > 0)::bool AS known,
  coalesce(percentile_disc(0.5) WITHIN GROUP (ORDER BY CASE WHEN by_itself THEN seconds ELSE 'infinity' END), 'infinity')::float8 AS seconds
FROM finished;

-- name: ProblemFilterPending :many
-- The openings of Problems seen since then whose decision waits for the usual clearing time of their kind.
SELECT a.id, a.at, a.value, coalesce(nullif(p.rule, ''), p.source)::text AS kind
FROM problem p CROSS JOIN LATERAL (SELECT l.id, l.at, l.value FROM audit_log l
  WHERE l.target = 'problem:P-' || p.seq AND l.field = 'wake-filter' AND l.previous IS NULL AND l.value->>'would' = 'pending' OFFSET 0) a
WHERE p.seen_at > @since::timestamptz ORDER BY a.at;

-- name: ProblemFilterDecide :exec
-- Fills in a decision that waited. The row keeps its time and place, those of the opening.
UPDATE audit_log SET value = @value::jsonb, payload = payload || jsonb_build_object('reason', @reason::text)
WHERE id = @id AND value->>'would' = 'pending';

-- name: ProblemFilterLast :one
-- The latest decision about this Problem, when its opening was, and whether the Problem closed after it.
SELECT value, at, EXISTS (SELECT 1 FROM audit_log d WHERE d.target = a.target AND d.field = 'wake-filter' AND d.previous IS NOT NULL AND d.seq > a.seq)::bool AS finished
FROM audit_log a WHERE a.target = @target::text AND a.field = 'wake-filter' AND a.previous IS NULL
ORDER BY a.seq DESC LIMIT 1;
