-- Bugsink error tracking (bugsink.go, docs/designs/fleet-error-tracking.md).

-- name: BugsinkFleetProject :one
-- The live Fleet project whose head revision's settings.errors.bugsink lists a Bugsink project name.
SELECT d.id FROM definition d JOIN definition_revision r ON r.kind=d.kind AND r.id=d.id AND r.revision=d.head
 WHERE d.kind='project' AND d.retired_at IS NULL AND jsonb_typeof(r.content::jsonb #> '{settings,errors,bugsink}')='array'
 AND (r.content::jsonb #> '{settings,errors,bugsink}') ? @name::text ORDER BY d.id LIMIT 1;

-- name: BugsinkIgnore :one
-- A live Fleet project's settings.errors.ignore: the title substrings of Bugsink issues that ask nothing.
SELECT coalesce(r.content::jsonb #> '{settings,errors,ignore}', '[]'::jsonb)::jsonb AS ignore FROM definition d
 JOIN definition_revision r ON r.kind=d.kind AND r.id=d.id AND r.revision=d.head
 WHERE d.kind='project' AND d.id=sqlc.arg(project_id)::text AND d.retired_at IS NULL;

-- name: BugsinkHeldProblems :many
-- The open problems of Bugsink issues, with their project ('' for none).
SELECT id, reopened, cause::text AS cause, coalesce(project_id,'')::text AS project, phase, seen_at
 FROM problem WHERE cause LIKE @prefix::text || '%' AND state = 'open' ORDER BY seq;

-- name: BugsinkProblemSeen :exec
-- A valid read: the issue's last event as the open problem's seen_at (so the watch term sees Bugsink events; never
-- moved back) and the read time as event_observed_at, in one statement, so a late event is on the row before a close.
UPDATE problem SET seen_at = greatest(seen_at, @seen::timestamptz), event_observed_at = @observed::timestamptz WHERE id = @id AND state = 'open';

-- name: BugsinkProblemSeenSet :exec
-- A problem opened or reopened from a read: the issue's own last event as seen_at (not the poll time) and the read time.
UPDATE problem SET seen_at = @seen::timestamptz, event_observed_at = @observed::timestamptz WHERE cause = @cause::text AND state = 'open';

-- name: BugsinkQuietClosedRow :one
-- The newest closed quiet-watch row of the cause within the window, with no open row: an alert reopens this row.
SELECT p.id FROM problem p WHERE p.cause = @cause::text AND p.state = 'closed' AND p.close_reason = 'quiet-watch'
 AND p.closed_at > @since::timestamptz AND NOT EXISTS (SELECT 1 FROM problem o WHERE o.cause = p.cause AND (o.state = 'open' OR o.closed_at > p.closed_at))
 ORDER BY p.closed_at DESC LIMIT 1 FOR UPDATE OF p;

-- name: BugsinkReopenWindow :one
-- Whether the cause's newest closed row is one the reopen pass still reads (and no row is open).
SELECT EXISTS (
 SELECT 1 FROM (SELECT DISTINCT ON (cause) * FROM problem WHERE cause = @cause::text AND state = 'closed' ORDER BY cause, closed_at DESC) p
 WHERE ((p.close_reason IN ('fixed','duplicate') AND p.closed_at > @since::timestamptz)
     OR (p.close_reason = 'quiet-watch' AND p.closed_at > @since_quiet::timestamptz))
)::bool AS held;

-- name: BugsinkPendingAdd :exec
-- A NEW alert below the events-per-day threshold waits here.
INSERT INTO bugsink_pending (issue, bugsink_project) VALUES (@issue::text, @bugsink_project::text) ON CONFLICT (issue) DO NOTHING;

-- name: BugsinkPendingList :many
SELECT issue, bugsink_project, alerted_at FROM bugsink_pending ORDER BY alerted_at;

-- name: BugsinkPendingDelete :exec
DELETE FROM bugsink_pending WHERE issue = @issue::text;

-- name: BugsinkClosedProblems :many
-- The newest closed row of each Bugsink cause without an open row, closed as fixed or duplicate after since, or quiet-watch after since_quiet: the
-- reopen check of the bugsink-reopen pass. A duplicate counts only while its canonical problem (the note
-- "Duplicate of P-<seq>" problemUpdateOp writes) is closed too, so one error never holds two open problems.
SELECT id, cause::text AS cause, coalesce(project_id,'')::text AS project, closed_at::timestamptz AS closed_at,
 close_reason::text AS close_reason, coalesce(data->>'bugsinkProject','')::text AS bugsink_project
 FROM (SELECT DISTINCT ON (cause) * FROM problem WHERE cause LIKE @prefix::text || '%' AND state = 'closed'
  ORDER BY cause, closed_at DESC) p
 WHERE ((p.close_reason IN ('fixed','duplicate') AND p.closed_at > @since::timestamptz)
  OR (p.close_reason = 'quiet-watch' AND p.closed_at > @since_quiet::timestamptz))
 AND (p.close_reason IN ('fixed','quiet-watch') OR EXISTS (SELECT 1 FROM problem c WHERE c.state = 'closed'
  AND c.seq = (substring(p.note FROM '^Duplicate of P-([0-9]+)$'))::bigint))
 AND NOT EXISTS (SELECT 1 FROM problem o WHERE o.cause = p.cause AND o.state = 'open') ORDER BY p.seq;

-- name: BugsinkClosedProblemLock :one
-- The checked closed row, still the newest of its cause, closed at the same time and, for a duplicate, with its
-- canonical problem still closed; no row when anything moved.
SELECT p.id FROM problem p WHERE p.id = @id AND p.state = 'closed' AND p.closed_at = @closed_at::timestamptz
 AND NOT EXISTS (SELECT 1 FROM problem o WHERE o.cause = p.cause AND o.id <> p.id AND (o.state = 'open' OR o.closed_at > p.closed_at))
 AND (p.close_reason IN ('fixed','quiet-watch') OR EXISTS (SELECT 1 FROM problem c WHERE c.state = 'closed'
  AND c.seq = (substring(p.note FROM '^Duplicate of P-([0-9]+)$'))::bigint))
 FOR UPDATE OF p;
