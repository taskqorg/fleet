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
SELECT id, reopened, cause, target_id AS issue_id, coalesce(project_id,'')::text AS project, phase, seen_at
 FROM problem WHERE target_kind = 'bugsink_issue' AND state = 'open' ORDER BY seq;

-- name: BugsinkProblemSeen :exec
-- A read of the issue: its last event becomes the watching problem's seen_at (Bugsink's time, not Fleet's receipt of an alert), and
-- the read time is recorded for the watch term (problemsWatch).
UPDATE problem SET seen_at = @seen::timestamptz, seen_read_at = @read_at::timestamptz
 WHERE id = @id AND state = 'open' AND phase = 'watching';

-- name: BugsinkClosedProblems :many
-- The newest closed row of each Bugsink cause without an open row. Quiet watches and audited
-- dispositions stay eligible because an unresolved issue may recur without an alert.
-- A duplicate counts only while its canonical problem (the note
-- "Duplicate of P-<seq>" problemUpdateOp writes) is closed too, so one error never holds two open problems.
SELECT id, cause::text AS cause, coalesce(project_id,'')::text AS project, closed_at::timestamptz AS closed_at,
 close_reason::text AS close_reason, coalesce(data->>'bugsinkProject','')::text AS bugsink_project
 FROM (SELECT DISTINCT ON (cause) * FROM problem WHERE cause LIKE @prefix::text || '%' AND state = 'closed'
  ORDER BY cause, closed_at DESC) p
 WHERE p.close_reason IN ('fixed','nothing-to-do','duplicate','quiet-watch','suppressed','cleared')
 AND (p.close_reason NOT IN ('cleared','suppressed') OR p.disposition_until IS NOT NULL)
 AND (p.disposition_until IS NULL OR p.disposition_until <= now())
 AND (p.closed_at > @since::timestamptz OR p.close_reason = 'quiet-watch' OR p.disposition_until IS NOT NULL)
 AND (p.close_reason IN ('fixed','nothing-to-do','quiet-watch','suppressed','cleared') OR EXISTS (SELECT 1 FROM problem c WHERE c.state = 'closed'
  AND c.seq = (substring(p.note FROM '^Duplicate of P-([0-9]+)'))::bigint))
 AND NOT EXISTS (SELECT 1 FROM problem o WHERE o.cause = p.cause AND o.state = 'open') ORDER BY p.seq;

-- name: BugsinkClosedProblemLock :one
-- The checked closed row, still the newest of its cause, closed at the same time and, for a duplicate, with its
-- canonical problem still closed; no row when anything moved.
SELECT p.id FROM problem p WHERE p.id = @id AND p.state = 'closed' AND p.closed_at = @closed_at::timestamptz
 AND (p.disposition_until IS NULL OR p.disposition_until <= now())
 AND NOT EXISTS (SELECT 1 FROM problem o WHERE o.cause = p.cause AND o.id <> p.id AND (o.state = 'open' OR o.closed_at > p.closed_at))
 AND (p.close_reason IN ('fixed','nothing-to-do','quiet-watch','suppressed','cleared') OR EXISTS (SELECT 1 FROM problem c WHERE c.state = 'closed'
  AND c.seq = (substring(p.note FROM '^Duplicate of P-([0-9]+)'))::bigint))
 FOR UPDATE OF p;

-- name: BugsinkWaitingUpsert :exec
-- Record a NEW Bugsink alert waiting for the 5 events/day threshold.
INSERT INTO bugsink_waiting_alert (issue_id, bugsink_project, project_id, first_alert_at, last_alert_at)
 VALUES (@issue_id::text, @bugsink_project::text, NULLIF(@project_id::text, ''), now(), now())
 ON CONFLICT (issue_id) DO UPDATE SET
  bugsink_project = EXCLUDED.bugsink_project,
  project_id = EXCLUDED.project_id,
  last_alert_at = now();

-- name: BugsinkBelowBar :many
-- The error issues that began to wait below the bar since the bot was last told of such errors, newest first; none within a day
-- of that. A bot that was never told gets those of the last day.
SELECT w.issue_id, w.bugsink_project, coalesce(w.project_id, '')::text AS project, s.said::timestamptz AS since
FROM bugsink_waiting_alert w CROSS JOIN (SELECT coalesce(max(a.at), now() - interval '1 day') AS said FROM audit_log a
 WHERE a.target = 'bot:' || @bot::text AND a.field = 'errors-below-bar') s
WHERE s.said <= now() - interval '1 day' AND w.first_alert_at > s.said ORDER BY w.first_alert_at DESC, w.issue_id;

-- name: BugsinkWaitingList :many
-- Waiting NEW Bugsink alerts ordered oldest first for the bugsink-waiting pass.
SELECT issue_id, bugsink_project, coalesce(project_id, '')::text AS project, first_alert_at, last_alert_at
 FROM bugsink_waiting_alert ORDER BY first_alert_at, issue_id;

-- name: BugsinkWaitingChecked :exec
-- Record the last check time and optional read error for a waiting alert without dropping it.
UPDATE bugsink_waiting_alert SET last_checked_at = @checked_at::timestamptz, last_error = NULLIF(@last_error::text, '')
 WHERE issue_id = @issue_id::text;

-- name: BugsinkWaitingDelete :execrows
-- Remove a waiting alert once its Problem opens, a Problem is already open, or Bugsink closes/deletes the issue.
DELETE FROM bugsink_waiting_alert WHERE issue_id = @issue_id::text;
