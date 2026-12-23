-- What a filter before the bot's wake would decide (problem_filter.go).

-- name: ProblemTypicalClear :one
-- How long this kind of signal (its rule, else its source) usually stays open: the median of its finished openings. One
-- that somebody worked on or closed by hand counts as "never by itself" (infinity). The row of a Problem that never
-- returned holds its one opening; a return overwrites the row, so the others are read from the audit.
WITH signal AS (
  SELECT p.* FROM problem p WHERE coalesce(nullif(p.rule, ''), p.source) = @kind::text
), finished AS (
  SELECT extract(epoch FROM p.closed_at - p.opened_at)::float8 AS seconds,
    p.close_reason = 'cleared' AND p.phase = 'new' AND p.work = '' AS by_itself
  FROM signal p WHERE p.state = 'closed' AND p.reopened = 0
  UNION ALL
  SELECT extract(epoch FROM c.at - o.at)::float8,
    c.value #>> '{}' = 'cleared' AND NOT EXISTS (SELECT 1 FROM audit_log w
      WHERE w.target = c.target AND w.field IN ('phase', 'work') AND w.seq BETWEEN o.seq AND c.seq)
  FROM signal p JOIN audit_log c ON c.target = 'problem:P-' || p.seq AND c.field = 'close'
  CROSS JOIN LATERAL (SELECT b.at, b.seq FROM audit_log b
    WHERE b.target = c.target AND b.field = 'open' AND b.seq < c.seq ORDER BY b.seq DESC LIMIT 1) o
  WHERE p.reopened > 0
)
SELECT (count(*) > 0)::bool AS known,
  coalesce(percentile_disc(0.5) WITHIN GROUP (ORDER BY CASE WHEN by_itself THEN seconds ELSE 'infinity' END), 'infinity')::float8 AS seconds
FROM finished;

-- name: ProblemFilterLast :one
-- The latest decision about this Problem, when its opening was, and whether the Problem closed after it.
SELECT value, at, EXISTS (SELECT 1 FROM audit_log d WHERE d.target = a.target AND d.field = 'wake-filter' AND d.previous IS NOT NULL AND d.seq > a.seq)::bool AS finished
FROM audit_log a WHERE a.target = @target::text AND a.field = 'wake-filter' AND a.previous IS NULL
ORDER BY a.seq DESC LIMIT 1;
