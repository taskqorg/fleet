-- Problems (problems.go, docs/designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner): problems.go
-- alone writes these rows.

-- name: ProblemOpenByCause :one
SELECT id, misses, project_id FROM problem WHERE cause = $1 AND state = 'open' FOR UPDATE;

-- name: ProblemRecentClosed :one
-- The newest closed row of cause closed after since (after quiet_since for a quiet-watch close): a returning cause reopens it.
SELECT id, coalesce(disposition_until > now(), false)::bool AS in_cooldown
FROM problem WHERE cause = @cause AND state = 'closed'
 AND (sqlc.narg(lifecycle)::text IS NULL OR lifecycle = sqlc.narg(lifecycle)::text)
 AND ((@incident::bool AND lifecycle = 'incident') OR disposition_until > now() OR closed_at > @since::timestamptz OR (close_reason = 'quiet-watch' AND closed_at > @quiet_since::timestamptz))
 AND (NOT @match_project::bool OR project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text)
ORDER BY closed_at DESC LIMIT 1 FOR UPDATE;

-- name: ProblemInsert :one
-- No row for a deleted project: nobody would see it, and RETURNING an invisible row fails the caller's transaction.
INSERT INTO problem(id, cause, source, rule, project_id, text, data, owner_bot_id, severity, lifecycle, target_kind, target_id, defect_class)
SELECT @id, @cause, @source, @rule, sqlc.narg(project_id), @text, @data::jsonb, sqlc.narg(owner_bot_id), @severity, @lifecycle, @target_kind, @target_id, @defect_class
WHERE fleet_show_deleted() OR sqlc.narg(project_id)::text IS NULL OR sqlc.narg(project_id)::text <> ALL (fleet_deleted_projects())
RETURNING seq;

-- name: ProblemRunEditDiagnostic :exec
UPDATE problem SET text = @text, data=(data - 'url') || @classification::jsonb
WHERE cause = @cause AND tombstoned_at IS NULL
 AND (text IS DISTINCT FROM @text OR data IS DISTINCT FROM (data - 'url') || @classification::jsonb);

-- name: ProblemLinkAutoWork :exec
UPDATE problem SET work = @work::text, phase = 'watching', phase_at = now(), wake_reason = NULL,
 note = CASE WHEN note = '' THEN @note::text ELSE note END
WHERE id = @id AND state = 'open' AND trim(work) = '';

-- name: ProblemRepairFailed :one
-- A watched Problem whose cause returned while it was clearing (problemClearing) goes back to New when the watch rests on a
-- repair that is over: its work names something, and nothing in it is still under way. A watch on a finding expects a short return.
UPDATE problem p SET phase = 'new', phase_at = now(), quiet_wakes = 0, wake_reason = 'repair-failed'
WHERE p.id = @id AND p.state = 'open' AND p.phase = 'watching' AND p.misses >= 2 AND trim(p.work) <> ''
 AND problem_waits_for(p) IS NULL AND problem_paused_task(p) IS NULL
RETURNING p.seq, p.project_id;

-- name: ProblemReopen :exec
-- Reopen a recently closed Problem. When work is set, keep work and snoozed_until and wake the bot
-- only if severity gets worse, the linked task closed, or a non-task fix closed as fixed regresses (D3).
UPDATE problem SET
 state = 'open', disposition_until = NULL,
 phase = CASE
   WHEN @severity::text = 'critical' OR trim(work) = '' THEN 'new'
   WHEN (severity = 'info' AND @severity::text IN ('normal', 'critical'))
     OR (severity = 'normal' AND @severity::text = 'critical')
     OR EXISTS (
       SELECT 1 FROM task t
       LEFT JOIN entity_code c ON c.entity_id = t.id AND c.type = 'T'
       WHERE (upper(t.code) = upper(trim(problem.work)) OR upper(c.code) = upper(trim(problem.work)) OR t.id = trim(problem.work))
         AND (t.state IN ('completed', 'failed', 'cancelled') OR t.tombstoned_at IS NOT NULL)
     )
     OR (
       close_reason = 'fixed'
       AND NOT EXISTS (
         SELECT 1 FROM task t
         LEFT JOIN entity_code c ON c.entity_id = t.id AND c.type = 'T'
         WHERE (upper(t.code) = upper(trim(problem.work)) OR upper(c.code) = upper(trim(problem.work)) OR t.id = trim(problem.work))
           AND t.state NOT IN ('completed', 'failed', 'cancelled')
           AND t.tombstoned_at IS NULL
       )
     )
     THEN 'new'
   WHEN phase IN ('working', 'review', 'watching', 'snoozed') THEN phase
   WHEN source = 'task-recovery' THEN 'working'
   ELSE 'watching'
 END,
 phase_at = now(), woken_at = NULL, closed_at = NULL, close_reason = NULL, misses = 0, empty_run_by = NULL,
 count = count + 1, seen_at = now(), reopened = reopened + 1, text = @text, question_id = NULL, held_by = NULL, held_need = NULL,
 -- The stall episode ended with the close. A new opening starts without its stage.
 stall_since = NULL, stall_stage = NULL, stall_deadline = NULL, stall_pass_id = NULL,
 data = CASE WHEN data ? sqlc.narg(preserve_data_key)::text
   THEN jsonb_set(@data::jsonb, ARRAY[sqlc.narg(preserve_data_key)::text], data->sqlc.narg(preserve_data_key)::text)
   ELSE @data::jsonb END,
 severity = @severity,
 snoozed_until = CASE WHEN trim(work) <> '' THEN snoozed_until ELSE NULL END,
 owner_bot_id = CASE WHEN source IN ('reader-watch', 'connection-health') THEN sqlc.narg(owner_bot_id) ELSE coalesce(owner_bot_id, sqlc.narg(owner_bot_id)) END,
 wake_reason = CASE
   WHEN source = 'reader-watch' THEN NULL
   WHEN @severity::text = 'critical' OR trim(work) = '' THEN 'back'
   WHEN (severity = 'info' AND @severity::text IN ('normal', 'critical'))
     OR (severity = 'normal' AND @severity::text = 'critical')
     OR EXISTS (
       SELECT 1 FROM task t
       LEFT JOIN entity_code c ON c.entity_id = t.id AND c.type = 'T'
       WHERE (upper(t.code) = upper(trim(problem.work)) OR upper(c.code) = upper(trim(problem.work)) OR t.id = trim(problem.work))
         AND (t.state IN ('completed', 'failed', 'cancelled') OR t.tombstoned_at IS NOT NULL)
     )
     OR (
       close_reason = 'fixed'
       AND NOT EXISTS (
         SELECT 1 FROM task t
         LEFT JOIN entity_code c ON c.entity_id = t.id AND c.type = 'T'
         WHERE (upper(t.code) = upper(trim(problem.work)) OR upper(c.code) = upper(trim(problem.work)) OR t.id = trim(problem.work))
           AND t.state NOT IN ('completed', 'failed', 'cancelled')
           AND t.tombstoned_at IS NULL
       )
     )
     THEN 'back'
   ELSE NULL
 END
WHERE problem.id = @id;

-- name: ProblemObserve :exec
-- A raise increments the count, a tally replaces it, and a sync leaves it unchanged.
-- Apply a severity regression and its wake atomically against the stored observation.
-- Preserve the scheduler's last attempt within an open occurrence except on a rise to critical.
UPDATE problem SET
 count = coalesce(sqlc.narg(tally)::int, count + CASE WHEN @increment_count::bool THEN 1 ELSE 0 END),
 seen_at = coalesce(sqlc.narg(observed_at)::timestamptz, now()), misses = 0,
 text = coalesce(sqlc.narg(text)::text, text),
 data = CASE
   WHEN severity <> 'critical' AND sqlc.narg(severity)::text = 'critical' THEN
     jsonb_set(
       CASE
         WHEN @data_only_when_snoozed::bool AND phase <> 'snoozed' THEN data
         WHEN sqlc.narg(data)::jsonb IS NULL THEN data
         WHEN data ? 'readerMovedAt' AND NOT (sqlc.narg(data)::jsonb ? 'readerMovedAt')
           THEN jsonb_set(
             CASE WHEN data ? sqlc.narg(preserve_data_key)::text
               THEN jsonb_set(sqlc.narg(data)::jsonb, ARRAY[sqlc.narg(preserve_data_key)::text], data->sqlc.narg(preserve_data_key)::text)
               ELSE sqlc.narg(data)::jsonb END,
             '{readerMovedAt}', data->'readerMovedAt', true)
         WHEN data ? sqlc.narg(preserve_data_key)::text
           THEN jsonb_set(sqlc.narg(data)::jsonb, ARRAY[sqlc.narg(preserve_data_key)::text], data->sqlc.narg(preserve_data_key)::text)
         ELSE sqlc.narg(data)::jsonb
       END,
       '{criticalRiseSeq}', to_jsonb(coalesce((data->>'criticalRiseSeq')::int, 0) + 1), true)
     - ARRAY['ownerDeadlineAt', 'ownerDeadlineRung']
   WHEN @data_only_when_snoozed::bool AND phase <> 'snoozed' THEN data
   WHEN sqlc.narg(data)::jsonb IS NULL THEN data
   ELSE
     (
       CASE WHEN data ? 'readerMovedAt' AND NOT (sqlc.narg(data)::jsonb ? 'readerMovedAt')
         THEN jsonb_set(
           CASE WHEN data ? sqlc.narg(preserve_data_key)::text
             THEN jsonb_set(sqlc.narg(data)::jsonb, ARRAY[sqlc.narg(preserve_data_key)::text], data->sqlc.narg(preserve_data_key)::text)
             ELSE sqlc.narg(data)::jsonb END,
           '{readerMovedAt}', data->'readerMovedAt', true)
         WHEN data ? sqlc.narg(preserve_data_key)::text
           THEN jsonb_set(sqlc.narg(data)::jsonb, ARRAY[sqlc.narg(preserve_data_key)::text], data->sqlc.narg(preserve_data_key)::text)
         ELSE sqlc.narg(data)::jsonb END
     ) - ARRAY['ownerDeadlineAt', 'ownerDeadlineRung']
     || jsonb_strip_nulls(jsonb_build_object('ownerDeadlineAt', data->'ownerDeadlineAt', 'ownerDeadlineRung', data->'ownerDeadlineRung'))
     || CASE WHEN data ? 'criticalRiseSeq' AND NOT (sqlc.narg(data)::jsonb ? 'criticalRiseSeq')
       THEN jsonb_build_object('criticalRiseSeq', data->'criticalRiseSeq')
       ELSE '{}'::jsonb END
   END
   -- Back while it was clearing: the time to act on it starts again, once per opening.
   || CASE WHEN misses >= 2 AND phase = 'new' AND coalesce((data->>'readerMovedAt')::timestamptz < phase_at, true) THEN jsonb_build_object('readerMovedAt', now()) ELSE '{}'::jsonb END,
 severity = coalesce(sqlc.narg(severity)::text, severity),
 question_id = CASE WHEN severity <> 'critical' AND sqlc.narg(severity)::text = 'critical'
   AND NOT EXISTS (SELECT 1 FROM question q WHERE q.id = problem.question_id AND q.state = 'open')
   THEN NULL ELSE question_id END,
 phase = CASE WHEN phase IN ('snoozed', 'watching') AND severity <> 'critical' AND sqlc.narg(severity)::text = 'critical' THEN 'new' ELSE phase END,
 phase_at = CASE WHEN phase IN ('snoozed', 'watching') AND severity <> 'critical' AND sqlc.narg(severity)::text = 'critical' THEN now() ELSE phase_at END,
 snoozed_until = CASE WHEN phase = 'snoozed' AND severity <> 'critical' AND sqlc.narg(severity)::text = 'critical' THEN NULL ELSE snoozed_until END,
 quiet_wakes = CASE WHEN phase IN ('snoozed', 'watching') AND severity <> 'critical' AND sqlc.narg(severity)::text = 'critical' THEN 0 ELSE quiet_wakes END,
 wake_reason = CASE WHEN phase IN ('snoozed', 'watching') AND severity <> 'critical' AND sqlc.narg(severity)::text = 'critical' THEN 'severity-regressed' ELSE wake_reason END
WHERE problem.id = @id AND problem.state = 'open';

-- name: ProblemForgetWork :exec
-- The next raise of the cause is new to the one who looks, whatever work or snooze an earlier occurrence had (ProblemReopen).
UPDATE problem SET work = '', snoozed_until = NULL WHERE cause = $1 AND (work <> '' OR snoozed_until IS NOT NULL);

-- name: ProblemMissed :exec
UPDATE problem SET misses = @misses, text = coalesce(sqlc.narg(text), text),
 data = CASE WHEN sqlc.narg(data)::jsonb IS NULL THEN data
   ELSE (CASE WHEN state = 'open' THEN sqlc.narg(data)::jsonb - ARRAY['ownerDeadlineAt', 'ownerDeadlineRung']
           || jsonb_strip_nulls(jsonb_build_object('ownerDeadlineAt', data->'ownerDeadlineAt', 'ownerDeadlineRung', data->'ownerDeadlineRung'))
         ELSE sqlc.narg(data)::jsonb END)
     || CASE WHEN data ? 'criticalRiseSeq' AND NOT (sqlc.narg(data)::jsonb ? 'criticalRiseSeq')
          THEN jsonb_build_object('criticalRiseSeq', data->'criticalRiseSeq') ELSE '{}'::jsonb END
     || CASE WHEN data ? 'readerMovedAt' AND NOT (sqlc.narg(data)::jsonb ? 'readerMovedAt')
          THEN jsonb_build_object('readerMovedAt', data->'readerMovedAt') ELSE '{}'::jsonb END
   END
WHERE id = @id AND (misses <> @misses OR text <> sqlc.narg(text)::text
 OR CASE WHEN state = 'open' THEN data - ARRAY['ownerDeadlineAt', 'ownerDeadlineRung']
           <> sqlc.narg(data)::jsonb - ARRAY['ownerDeadlineAt', 'ownerDeadlineRung']
         ELSE data <> sqlc.narg(data)::jsonb END);

-- name: ProblemsClose :many
UPDATE problem SET state = 'closed', closed_at = now(), close_reason = @reason::text,
 held_at = NULL, -- who held it and why stays for a return with the same evidence (problemReopen)
 disposition_until = CASE WHEN @cooldown_hours::int > 0 AND lifecycle = 'incident'
   THEN now() + make_interval(hours => @cooldown_hours::int) END,
 watch_noisy_at = NULL,
 note = CASE WHEN @close_note::text = '' THEN note ELSE concat_ws(E'\n', nullif(note, ''), @close_note::text) END,
 data = CASE
   WHEN cause = 'problem:digest:owner-question-routing' AND data ? 'questionIds' THEN
     jsonb_set(data, '{coveredQuestionIds}', (
       SELECT coalesce(jsonb_agg(DISTINCT qid), '[]'::jsonb)
       FROM (
         SELECT jsonb_array_elements_text(coalesce(data->'coveredQuestionIds', '[]'::jsonb)) AS qid
         UNION
         SELECT jsonb_array_elements_text(coalesce(data->'questionIds', '[]'::jsonb)) AS qid
       ) u
     ), true)
   ELSE data
 END
WHERE id = ANY(@ids::text[]) AND state = 'open'
RETURNING id, seq, project_id, note, cause;

-- name: ProblemClearReaderWatchOwner :exec
UPDATE problem SET owner_bot_id = NULL, wake_reason = NULL
WHERE id = @id AND state = 'open' AND source = 'reader-watch'
  AND (owner_bot_id IS NOT NULL OR wake_reason IS NOT NULL);

-- name: ProblemsOpenOf :many
-- Open problems holding one of causes, a cause starting with prefix, or a cause matching pattern.
SELECT id, cause, misses, target_kind, target_id, defect_class, seen_at FROM problem WHERE state = 'open'
 AND (sqlc.narg(source)::text IS NULL OR source = sqlc.narg(source)::text)
 AND (cause = ANY(sqlc.narg(causes)::text[]) OR starts_with(cause, sqlc.narg(prefix)::text) OR cause ~ sqlc.narg(pattern)::text)
ORDER BY id FOR UPDATE;

-- name: ProblemsOpenOfSource :many
SELECT id, cause, misses, coalesce(data->'opening', 'null')::jsonb AS opening, data, seen_at FROM problem WHERE state = 'open' AND source = @source::text ORDER BY id;

-- name: ProblemsSlow :many
-- The open slowness cards. What the database does names other projects' work, so a card of a project is left out.
SELECT id, rule, text FROM problem WHERE state = 'open' AND source = 'rules' AND rule = ANY(@rules::text[]) AND project_id IS NULL;

-- name: ProblemSetText :exec
UPDATE problem SET text = @text::text WHERE id = @id::text;

-- name: OpenPlacementDefectCauses :many
SELECT cause, project_id, severity FROM problem
WHERE state = 'open' AND source = 'placement-defect' AND starts_with(cause, 'placement-defect:');

-- name: ProblemIsOpen :one
SELECT EXISTS(SELECT 1 FROM problem WHERE cause = $1 AND state = 'open');

-- name: ProblemBadInstall :one
-- An installation on this host was refused, rolled back or failed, and none was clean since (updateQuestion). The update of
-- an agent CLI or tool shares the cause and says nothing about the release.
SELECT EXISTS(SELECT 1 FROM problem WHERE starts_with(cause, @prefix::text) AND state = 'open' AND strpos(text, '(managed ') = 0);

-- name: ProblemsList :many
-- What each row shows beside the Problem comes with it, once per listed row: what it waits for (problemOut) and, in the
-- waiting list, since when it waits, the paused task at which it rests, the lost run that it waits for and what a held one waited
-- for and has ended (problemWaiting).
SELECT sqlc.embed(problem), CASE WHEN problem.state = 'open' THEN coalesce(problem_waits_for(problem, false), '') ELSE '' END::text AS waits_for,
 w.since::timestamptz AS waiting_since, CASE WHEN @waiting::bool AND problem.held_at IS NULL THEN coalesce(problem_paused_task(problem), '') ELSE '' END::text AS paused_task,
 CASE WHEN @waiting::bool AND problem.held_at IS NULL THEN coalesce(problem_lost_run(problem), '') ELSE '' END::text AS lost_run,
 CASE WHEN @waiting::bool THEN coalesce((SELECT e.label || ' at ' || to_char(e.ended_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI') || ' UTC' FROM problem_wait_ended(problem) e), '') ELSE '' END::text AS wait_ended,
 (CASE WHEN @include_impact::bool AND problem.question_id IS NOT NULL THEN EXISTS (
   SELECT 1 FROM question q WHERE q.id = problem.question_id AND q.state <> 'open' AND q.tombstoned_at IS NULL
 ) ELSE false END)::boolean AS linked_question_closed
FROM problem CROSS JOIN LATERAL (SELECT CASE WHEN @waiting::bool AND problem.state = 'open' THEN problem_waiting_since(problem) END AS since OFFSET 0) w
WHERE (sqlc.narg(state)::text IS NULL OR state = sqlc.narg(state)::text)
 AND (sqlc.narg(phase)::text IS NULL OR phase = sqlc.narg(phase)::text)
 AND (coalesce(sqlc.narg(include_snoozed)::bool, true) OR phase <> 'snoozed')
 AND CASE sqlc.narg(min_severity)::text
  WHEN 'critical' THEN severity = 'critical'
  WHEN 'normal' THEN severity IN ('normal', 'critical')
  ELSE true END
 AND (sqlc.narg(owner_bot_id)::text IS NULL OR owner_bot_id = sqlc.narg(owner_bot_id)::text)
 AND (sqlc.narg(project_id)::text IS NULL OR project_id = sqlc.narg(project_id)::text)
 AND (cardinality(@include::text[])=0 OR coalesce(project_id,'-')=ANY(@include::text[]))
 AND NOT (coalesce(project_id,'-')=ANY(@exclude::text[]))
 AND (sqlc.narg(before)::bigint IS NULL OR seq < sqlc.narg(before)::bigint)
 AND (NOT @waiting::bool OR w.since IS NOT NULL)
ORDER BY seq DESC LIMIT NULLIF(@lim::int, 0);

-- name: ProblemGet :one
SELECT * FROM problem WHERE id = $1;

-- name: ProblemDetail :one
SELECT sqlc.embed(problem),
 CASE WHEN problem.state = 'open' THEN coalesce(problem_waits_for(problem, false), '') ELSE '' END::text AS waits_for
FROM problem
WHERE id = sqlc.narg(id)::text OR seq = sqlc.narg(seq)::bigint
 OR (cause = sqlc.narg(cause)::text AND state = 'open');

-- name: ProblemLock :one
SELECT * FROM problem WHERE id = $1 FOR UPDATE;

-- name: ProblemBySeq :one
SELECT * FROM problem WHERE seq = $1;

-- name: ProblemOpenGet :one
SELECT * FROM problem WHERE cause = $1 AND state = 'open';

-- name: ProblemUpdate :exec
-- An update counts as activity. Only changes from outside the owner bot request a wake.
UPDATE problem SET phase = coalesce(sqlc.narg(phase)::text, phase),
 snoozed_until = CASE WHEN sqlc.narg(phase)::text = 'snoozed' THEN sqlc.narg(snoozed_until)::timestamptz
                      WHEN sqlc.narg(phase)::text IS NOT NULL THEN NULL ELSE snoozed_until END,
 phase_at = CASE WHEN coalesce(sqlc.narg(phase)::text, phase) <> phase OR (phase = 'stuck' AND
  coalesce(sqlc.narg(work)::text, work) <> work)
  THEN now() ELSE phase_at END,
 note_at = CASE WHEN coalesce(sqlc.narg(note)::text, note) <> note THEN now() ELSE note_at END,
 note = coalesce(sqlc.narg(note)::text, note), work = coalesce(sqlc.narg(work)::text, work),
 observation = coalesce(sqlc.narg(observation)::jsonb, observation),
 watch_noisy_at = CASE WHEN sqlc.narg(phase)::text IN ('watching', 'escalated') THEN NULL ELSE watch_noisy_at END,
 quiet_wakes = CASE WHEN sqlc.narg(phase)::text IS NOT NULL OR sqlc.narg(work)::text IS NOT NULL THEN 0 ELSE quiet_wakes END,
 question_id = CASE WHEN @clear_question::bool THEN NULL ELSE coalesce(sqlc.narg(question_id)::text, question_id) END,
 wake_reason = CASE WHEN coalesce(sqlc.narg(phase)::text, phase) = 'snoozed' THEN NULL
 WHEN @answer_received::bool OR (@wake_owner::bool AND
  (coalesce(sqlc.narg(phase)::text, phase) <> phase OR coalesce(sqlc.narg(note)::text, note) <> note
   OR coalesce(sqlc.narg(work)::text, work) <> work OR (@clear_question::bool AND question_id IS NOT NULL)))
  THEN coalesce(nullif(wake_reason, 'idle'), 'changed') ELSE wake_reason END
WHERE problem.id = @id;

-- name: TaskHasOwnedOpenProblem :one
-- No row for a task outside the target session's project.
SELECT EXISTS (
 SELECT 1 FROM problem p
 WHERE p.owner_bot_id = sqlc.arg(bot_id)::text AND p.state = 'open' AND p.tombstoned_at IS NULL
 AND (p.project_id IS NULL OR p.project_id = t.project_id)
 AND (
  p.data->>'taskId' = t.id
  OR (
   EXISTS (SELECT 1 FROM entity_code c WHERE c.code = p.work AND c.type = 'T'
    AND c.entity_id = t.id AND c.project_id = t.project_id)
   AND (p.project_id IS NOT NULL OR EXISTS (
    SELECT 1 FROM bot b WHERE b.id = p.owner_bot_id AND b.project_id = t.project_id AND b.tombstoned_at IS NULL
   ))
  )
  OR EXISTS (
   SELECT 1 FROM execution e WHERE e.id = p.data->>'executionId' AND e.task_id = t.id
   AND e.project_id = t.project_id AND e.tombstoned_at IS NULL
  )
 )
)
FROM task t
WHERE t.id = sqlc.arg(task_id)::text AND t.project_id = sqlc.arg(project_id)::text AND t.tombstoned_at IS NULL;

-- name: ProblemsSetOwner :exec
-- Problems without an owner get one (a duty saved after they opened).
-- Watchdog, breaker and reader-watch Problems are never routed to a duty bot (D4). A task past its run mark is the coordinator's.
UPDATE problem SET owner_bot_id = @bot::text WHERE state = 'open' AND owner_bot_id IS NULL AND held_at IS NULL
 AND source NOT IN ('reader-watch', 'watchdog', 'breaker', 'connection-health', 'task-run-budget')

 AND (CASE WHEN @system::bool THEN project_id IS NULL OR NOT (project_id = ANY(@claimed::text[])) ELSE false END
  OR project_id = ANY(@projects::text[]));

-- name: RulesReaderWatch :many
SELECT cause,
 CASE
   WHEN sqlc.narg(project_id)::text IS NULL THEN count
   ELSE coalesce((data->'projectCounts'->>sqlc.narg(project_id)::text)::int, 0)
 END::int AS count,
 coalesce(data->>'reason', '')::text AS reason,
 (data ? 'projectCounts')::bool AS has_project_counts
FROM problem
WHERE state = 'open' AND tombstoned_at IS NULL AND source = 'reader-watch' AND misses < 2
  AND (
    sqlc.narg(project_id)::text IS NULL
    OR NOT (data ? 'projectCounts')
    OR coalesce((data->'projectCounts'->>sqlc.narg(project_id)::text)::int, 0) > 0
  )
ORDER BY cause;

-- name: ProblemQuietWake :exec
-- A delivered batch consumes exactly its locked rows. What the run leaves without an outcome comes back (problem_outcome.go).
UPDATE problem SET woken_at = now(), wake_reason = NULL, quiet_wakes = quiet_wakes + 1
WHERE id = ANY(@ids::text[]) AND state = 'open';

-- name: ProblemsStale :exec
-- Mark stale individual Problems stuck and restore older stuck summaries to working.
UPDATE problem SET phase = CASE WHEN source = 'stuck-cluster' THEN 'working' ELSE 'stuck' END, phase_at = now()
WHERE state = 'open' AND (
 (source <> 'stuck-cluster' AND phase = 'working' AND phase_at < now() - make_interval(hours => @stuck_hours::int))
 OR (source = 'stuck-cluster' AND phase = 'stuck')
);

-- name: ProblemsExpireWatching :execrows
-- A watch term that ended with an event inside it (seen_at after the watch began): back to working with a wake,
-- marked until an open fix task is linked or the Problem is escalated (watch_noisy_at). A Bugsink Problem needs a read
-- of its issue made after the term ended, as for a quiet one.
UPDATE problem SET phase = 'working', phase_at = now(), quiet_wakes = 0, wake_reason = 'watch-expired', watch_noisy_at = now()
WHERE state = 'open' AND phase = 'watching' AND phase_at <= @watch_before::timestamptz AND seen_at > phase_at
 AND (cause NOT LIKE 'problem:bugsink:%' OR seen_read_at >= phase_at + make_interval(secs => @term_secs::float8));

-- name: ProblemsQuietWatch :many
-- Watches whose term ended with no event after the watch began: they close as quiet-watch. A Bugsink Problem needs a
-- read of its issue made after the term ended: a stale or missing read proves nothing.
SELECT id, seen_at FROM problem
WHERE state = 'open' AND lifecycle = 'incident' AND phase = 'watching' AND phase_at <= @watch_before::timestamptz AND seen_at <= phase_at
 AND (cause NOT LIKE 'problem:bugsink:%' OR seen_read_at >= phase_at + make_interval(secs => @term_secs::float8))
ORDER BY seq FOR UPDATE;

-- name: ProblemWorkOpenTask :one
-- Whether one of the task codes names an open task.
SELECT EXISTS (
 SELECT 1 FROM task t LEFT JOIN entity_code c ON c.entity_id = t.id AND c.type = 'T'
 WHERE (upper(t.code) = ANY(@codes::text[]) OR upper(c.code) = ANY(@codes::text[]))
   AND t.state NOT IN ('completed', 'failed', 'cancelled') AND t.tombstoned_at IS NULL
)::bool AS open;

-- name: ProblemsExpireSnoozed :execrows
UPDATE problem SET phase = 'new', phase_at = now(), snoozed_until = NULL, quiet_wakes = 0, wake_reason = 'snooze-expired'
WHERE state = 'open' AND phase = 'snoozed' AND snoozed_until <= now();

-- name: ProblemsCriticalDue :many
SELECT p.* FROM problem p
WHERE p.state = 'open' AND p.misses < 2 AND p.phase <> 'snoozed' AND p.source <> 'reader-watch'
 AND (
   (p.severity = 'critical' AND (p.owner_bot_id IS NULL
     -- A person-only stage: the owner bot is kept but nobody acts until the person answers.
     OR p.stall_stage = 'owner'
     OR GREATEST(p.phase_at, coalesce((p.data->>'readerMovedAt')::timestamptz, p.phase_at)) <= @before::timestamptz))
   OR (
     (p.source <> 'reader-watch' OR p.severity = 'critical')
     AND EXISTS (
       SELECT 1 FROM question q WHERE q.id = p.question_id AND q.state = 'withdrawn'
         AND NOT (
           coalesce(q.asked_by, '') = 'fleet'
           AND coalesce(q.data->>'escalation', '') = 'only-you'
           AND p.source NOT IN ('watchdog', 'reader-watch')
           AND coalesce((p.data->>'readerMovedAt')::timestamptz > q.asked_at, false)
         )
     )
   )
 )
 AND NOT EXISTS (
   SELECT 1 FROM bot b WHERE b.id = p.owner_bot_id
     AND (
       b.tombstoned_at IS NOT NULL
       OR (b.paused AND NOT (
         position('@' in coalesce(b.paused_by, '')) > 0 AND position(':' in coalesce(b.paused_by, '')) = 0
         AND p.severity = 'critical'
         AND GREATEST(p.phase_at, coalesce((p.data->>'readerMovedAt')::timestamptz, p.phase_at)) <= @before::timestamptz
       ))
     )
 )
 AND NOT EXISTS (
   SELECT 1 FROM question q WHERE q.id = p.question_id
     AND (
       q.state = 'answered'
       OR (q.state = 'open' AND NOT (
         p.severity = 'critical'
         AND (
           coalesce(q.data->>'notifySeverity', '') IN ('info', 'normal')
           OR (
             coalesce((p.data->>'criticalRiseSeq')::int, 0) > 0
             AND coalesce((q.data->>'notifyRiseSeq')::int, 0) < coalesce((p.data->>'criticalRiseSeq')::int, 0)
           )
         )
       ))
     )
 )
 AND NOT (
   p.source = 'task-recovery'
   AND EXISTS (
     SELECT 1 FROM task t
     WHERE t.id = p.data->>'taskId' AND t.state = 'cancelled'
       AND p.cause = 'problem:task-recovery:' || t.id || ':delivery-nonconvergence'
   )
 )
ORDER BY p.id FOR UPDATE OF p SKIP LOCKED;

-- name: ProblemsBotAddressees :many
-- Open non-snoozed Problems owned by a bot, with the bot's availability for reader-availability checks.
SELECT p.*,
 GREATEST(p.opened_at, coalesce((p.data->>'readerMovedAt')::timestamptz, p.opened_at))::timestamptz AS reader_since,
 coalesce(br.name, '')::text AS owner_name,
 coalesce(b.director, '')::text AS owner_director,
 (b.id IS NULL)::boolean AS owner_missing,
 (b.id IS NULL OR b.tombstoned_at IS NOT NULL)::boolean AS owner_stopped,
 coalesce(b.paused, false)::boolean AS owner_paused,
 coalesce(b.paused_by, '')::text AS owner_paused_by,
 EXISTS (
   SELECT 1 FROM execution e JOIN session s ON s.id = e.session_id
   WHERE e.bot_id = p.owner_bot_id AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
     AND e.state IN ('preparing', 'running', 'waiting')
     AND s.subject IN ('problems', 'problem:' || p.id)
 )::boolean AS owner_active,
 EXISTS (
   SELECT 1 FROM question q WHERE q.id = p.question_id AND q.state = 'open'
 )::boolean AS has_open_escalation
FROM problem p
LEFT JOIN bot b ON b.id = p.owner_bot_id
LEFT JOIN bot_revision br ON br.bot_id = b.id AND br.revision = b.revision
WHERE p.state = 'open' AND p.misses < 2 AND p.tombstoned_at IS NULL AND p.phase <> 'snoozed' AND p.owner_bot_id IS NOT NULL AND p.held_at IS NULL
  AND p.source NOT IN ('reader-watch', 'watchdog', 'breaker')
  AND NOT (
    p.source = 'task-recovery'
    AND EXISTS (
      SELECT 1 FROM task t
      WHERE t.id = p.data->>'taskId' AND t.state = 'cancelled'
        AND p.cause = 'problem:task-recovery:' || t.id || ':delivery-nonconvergence'
    )
  )
ORDER BY p.seq;

-- name: QuestionsBotAddressees :many
-- Open questions addressed to a bot, with the bot's availability for reader-availability checks.
SELECT q.id, coalesce(q.code, '')::text AS code, q.project_id,
 coalesce(q.project_id, t.project_id, s.project_id) AS effective_project_id,
 q.task_id, q.text, q.asked_at,
 GREATEST(q.asked_at, coalesce((q.data->>'readerMovedAt')::timestamptz, q.asked_at))::timestamptz AS reader_since,
 substr(q.addressed_to, 5)::text AS bot_id,
 coalesce(br.name, '')::text AS bot_name,
 coalesce(b.director, '')::text AS bot_director,
 (b.id IS NULL OR b.tombstoned_at IS NOT NULL)::boolean AS bot_stopped,
 coalesce(b.paused, false)::boolean AS bot_paused,
 coalesce(b.paused_by, '')::text AS bot_paused_by,
 EXISTS (
   SELECT 1 FROM execution e JOIN session s ON s.id = e.session_id
   WHERE e.bot_id = substr(q.addressed_to, 5) AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
     AND e.state IN ('preparing', 'running', 'waiting')
     AND (s.subject = 'question:' || q.id OR (q.task_id IS NOT NULL AND s.subject = 'task:' || q.task_id) OR e.id = q.data->>'batchRun')
 )::boolean AS bot_active
FROM question q
LEFT JOIN task t ON t.id = q.task_id
LEFT JOIN session s ON s.id = q.session_id
LEFT JOIN bot b ON b.id = substr(q.addressed_to, 5)
LEFT JOIN bot_revision br ON br.bot_id = b.id AND br.revision = b.revision
WHERE q.state = 'open' AND q.tombstoned_at IS NULL AND q.addressed_to LIKE 'bot:%'
ORDER BY q.asked_at, q.seq;

-- name: QuestionOpenByCause :one
SELECT * FROM question WHERE cause = @cause::text AND state = 'open' AND tombstoned_at IS NULL FOR UPDATE;

-- name: QuestionSetCause :exec
UPDATE question SET cause = @cause::text WHERE id = @id::text AND state = 'open';

-- name: QuestionUpdateInPlace :exec
-- Never overwrite existing non-null options so delivered Telegram button indices stay bound to their original labels.
-- Preserve suppressTelegram, notifyCycle, and notifySeverity delivery state when updating decision data in place.
-- A new ask that reuses the open card (asked_by given) sets holds_work when that ask holds work: a decision may take
-- over Fleet's informational card (never the 30-minute one, which ends instead), and its asker becomes the asker of
-- record. A refresh (asked_by NULL) keeps both.
WITH merged AS (
  SELECT
    id,
    (
      coalesce(@data::jsonb, '{}'::jsonb)
      || CASE WHEN coalesce((data->>'suppressTelegram')::boolean, false)
           THEN jsonb_build_object('suppressTelegram', true)
           ELSE '{}'::jsonb END
      || CASE WHEN data ? 'notifyCycle' AND NOT (coalesce(@data::jsonb, '{}'::jsonb) ? 'notifyCycle')
           THEN jsonb_build_object('notifyCycle', data->'notifyCycle')
           ELSE '{}'::jsonb END
      || CASE WHEN data ? 'notifySeverity' AND NOT (coalesce(@data::jsonb, '{}'::jsonb) ? 'notifySeverity')
           THEN jsonb_build_object('notifySeverity', data->'notifySeverity')
           ELSE '{}'::jsonb END
      || CASE WHEN data ? 'notifyRiseSeq' AND NOT (coalesce(@data::jsonb, '{}'::jsonb) ? 'notifyRiseSeq')
           THEN jsonb_build_object('notifyRiseSeq', data->'notifyRiseSeq')
           ELSE '{}'::jsonb END
    ) AS next_data,
    holds_work OR (sqlc.narg(asked_by)::text IS NOT NULL
      AND question_holds_work_at_creation(kind::text, @data::jsonb, sqlc.narg(asked_by)::text)) AS next_holds_work
  FROM question
  WHERE id = @id::text AND state = 'open'
)
UPDATE question q SET
  text = @text::text,
  options = coalesce(q.options, sqlc.narg(options)::jsonb),
  data = m.next_data,
  asked_by = CASE WHEN m.next_holds_work AND NOT q.holds_work THEN sqlc.narg(asked_by)::text ELSE q.asked_by END,
  holds_work = m.next_holds_work
FROM merged m
WHERE q.id = m.id
  AND (
    q.text IS DISTINCT FROM @text::text
    OR (q.options IS NULL AND sqlc.narg(options)::jsonb IS NOT NULL)
    OR q.data IS DISTINCT FROM m.next_data
    OR q.holds_work IS DISTINCT FROM m.next_holds_work
  );

-- name: ProblemOpenQuestions :many
SELECT * FROM question
WHERE state = 'open' AND tombstoned_at IS NULL
  AND (data->>'problemId' = @problem_id::text OR id = sqlc.narg(question_id)::text)
ORDER BY asked_at ASC, seq ASC FOR UPDATE;

-- name: ProblemReassignOwner :exec
UPDATE problem SET owner_bot_id = @owner_bot_id::text, woken_at = NULL,
 data = jsonb_set(coalesce(data, '{}'::jsonb), '{readerMovedAt}', to_jsonb(now()), true),
 wake_reason = CASE WHEN phase <> 'snoozed' THEN coalesce(nullif(wake_reason, 'idle'), 'changed') ELSE wake_reason END
WHERE id = @id AND state = 'open';

-- name: QuestionReassignBot :exec
UPDATE question SET addressed_to = @holder::text,
 data = jsonb_set(coalesce(data, '{}'::jsonb), '{readerMovedAt}', to_jsonb(now()), true)
WHERE id = @id AND state = 'open' AND tombstoned_at IS NULL;

-- name: ProblemRecordRecoveryBlocked :exec
UPDATE problem SET note = @note::text,
 data = jsonb_set(coalesce(data, '{}'::jsonb), '{recoveryBlocked}', @recovery_blocked::jsonb, true)
WHERE id = @id AND state = 'open'
  AND (note IS DISTINCT FROM @note::text OR data->'recoveryBlocked' IS DISTINCT FROM @recovery_blocked::jsonb);

-- name: ProblemDutyHealth :many
-- Each duty bot's health for the watchdog (a paused one is never down): enabled triggers that wake on problems and failed their last pass, its
-- oldest new problem, and its last run.
SELECT b.id, coalesce(s.name, '')::text AS name, b.paused,
 (SELECT count(*) FROM trigger t WHERE t.bot_id = b.id AND t.enabled AND 'problem' = ANY(t.if_changed) AND coalesce(t.last_error, '') <> '')::int AS failing,
 (SELECT min(GREATEST(
     CASE WHEN p.source = 'stuck-cluster' AND p.reopened > 0 THEN p.phase_at ELSE p.opened_at END,
     coalesce((p.data->>'readerMovedAt')::timestamptz, p.opened_at)
   )) FROM problem p WHERE p.owner_bot_id = b.id AND p.state = 'open' AND p.misses < 2 AND p.phase = 'new' AND p.held_at IS NULL
   AND p.source NOT IN ('reader-watch', 'watchdog', 'breaker')
   -- A Problem waiting on a person's answer is not waiting on the bot.
   AND p.stall_stage IS DISTINCT FROM 'owner'
   AND NOT EXISTS (SELECT 1 FROM question hq WHERE hq.id = p.question_id AND hq.state = 'open')
   AND (p.data->>'affectedBotId') IS DISTINCT FROM b.id)::timestamptz AS oldest_new,
 (SELECT max(e.started_at) FROM execution e WHERE e.bot_id = b.id AND e.kind = 'agent_run')::timestamptz AS last_run,
 b.wakes_failing,
 CASE WHEN b.wakes_failing THEN (SELECT e.problem FROM execution e WHERE e.bot_id = b.id AND e.kind = 'agent_run' AND e.state = 'failed' ORDER BY e.ended_at DESC NULLS LAST LIMIT 1) ELSE '' END::text AS last_failure,
 (SELECT count(*) FROM problem p WHERE p.owner_bot_id = b.id AND p.state = 'open' AND p.misses < 2 AND p.held_at IS NULL
   AND p.source NOT IN ('reader-watch', 'watchdog', 'breaker')
   AND p.stall_stage IS DISTINCT FROM 'owner'
   AND NOT EXISTS (SELECT 1 FROM question hq WHERE hq.id = p.question_id AND hq.state = 'open')
   AND (p.data->>'affectedBotId') IS DISTINCT FROM b.id)::int AS waiting
FROM bot b JOIN bot_revision s ON s.bot_id = b.id AND s.revision = b.revision
WHERE b.tombstoned_at IS NULL AND (s.duty ? 'problems' OR b.wakes_failing
 OR EXISTS (SELECT 1 FROM problem d WHERE d.cause = 'duty:' || b.id || ':down' AND d.state = 'open')) ORDER BY b.id;

-- name: ProblemQuestionOpen :one
SELECT EXISTS(SELECT 1 FROM question WHERE id = $1 AND state = 'open');

-- name: ProblemQuestionBlocksRecovery :one
-- A question blocks task recovery while it is open, holds work and its task and problem are live (T-FLT-1221).
SELECT EXISTS(SELECT 1 FROM question WHERE id = $1 AND state = 'open' AND question_blocks_work(holds_work, id, task_id, data));

-- name: TaskRecoveryAuthorityDecision :one
-- The caller attests that this decision blocks retry. Verify its identity and its relationship to the current work.
-- Keep both rows stable through failure settlement. An in-flight answer or Problem update asks the caller to recheck.
SELECT coalesce(q.code, q.id)::text AS decision
FROM question q JOIN problem p ON p.id = q.data->>'problemId' AND p.question_id = q.id
WHERE q.id = sqlc.arg(question_id)::text
 AND q.state = 'open' AND q.kind = 'operator_decision' AND q.tombstoned_at IS NULL
 AND p.state = 'open' AND p.tombstoned_at IS NULL AND p.stall_stage IS NULL
 AND (p.project_id IS NULL OR p.project_id = sqlc.narg(project_id)::text)
 AND (q.project_id IS NULL OR q.project_id = sqlc.narg(project_id)::text)
 AND (q.task_id IS NULL OR q.task_id = sqlc.arg(task_id)::text)
 AND q.data->>'escalation' IN ('authority', 'only-you')
 AND (
  q.task_id = sqlc.arg(task_id)::text
  OR p.work IN (SELECT c.code FROM entity_code c WHERE c.type = 'T' AND c.entity_id = sqlc.arg(task_id)::text)
  OR EXISTS (
   SELECT 1 FROM execution e WHERE e.id = sqlc.arg(execution_id)::text AND e.task_id = sqlc.arg(task_id)::text
   AND e.data->'report'->>'summary' ~ ('\mP-' || p.seq || '\M')
  )
)
FOR SHARE OF p, q NOWAIT;

-- name: ProblemOwnerName :one
-- A problem owner's display name (problemOut): one light read, not the bot page's.
SELECT s.name FROM bot b JOIN bot_revision s ON s.bot_id = b.id AND s.revision = b.revision WHERE b.id = $1;

-- name: ProblemOwnerInfo :many
-- A problem owner's display name, availability (problemOut) and what the waiting list says of it (problemWaiting): one light read, not the bot page's.
SELECT b.id, s.name, (b.paused OR b.tombstoned_at IS NOT NULL)::boolean AS unavailable, b.paused, b.wakes_failing, b.director
FROM bot b JOIN bot_revision s ON s.bot_id = b.id AND s.revision = b.revision
WHERE b.id = ANY(@ids::text[]);

-- name: TaskRecoveryProblems :many
SELECT id,coalesce(data->>'executionId','')::text AS execution_id,cause,question_id,coalesce(data->>'stallKind','')::text AS stall_kind
FROM problem WHERE state='open' AND source='task-recovery' AND target_kind='task' AND target_id=sqlc.arg(task_id)::text;

-- name: ProblemSweepEnd :one
SELECT coalesce(max(seq),0)::bigint FROM problem;

-- name: OpenTaskWorkflowProblems :many
SELECT id FROM problem
WHERE state = 'open' AND target_kind = 'task' AND target_id = $1
 AND (lifecycle = 'workflow_blocker' OR source = 'task-recovery' AND EXISTS (
  SELECT 1 FROM task t WHERE t.id = problem.target_id AND t.state IN ('completed','cancelled')
 ))
ORDER BY id FOR UPDATE;

-- name: ResolvedWorkflowProblems :many
-- A generated duplicate with no open decision yields to the delivery blocker already carrying recovery.
SELECT p.id, p.seq, (t.state IN ('completed', 'failed', 'cancelled'))::bool AS terminal FROM problem p
JOIN task t ON t.id = p.target_id AND t.project_id IS NOT DISTINCT FROM p.project_id
WHERE p.state = 'open' AND p.target_kind = 'task'
 AND (
  (t.state IN ('completed', 'failed', 'cancelled')
   AND (p.lifecycle = 'workflow_blocker' OR p.source = 'task-recovery' AND t.state IN ('completed', 'cancelled')))
  OR (p.lifecycle = 'workflow_blocker' AND p.defect_class = 'delivery-verification' AND trim(p.work) = ''
   AND NOT EXISTS (SELECT 1 FROM question q WHERE q.id = p.question_id AND q.state = 'open')
   AND EXISTS (
    SELECT 1 FROM problem other
    WHERE other.state = 'open' AND other.lifecycle = 'workflow_blocker' AND other.target_kind = p.target_kind
     AND other.target_id = p.target_id AND other.defect_class = p.defect_class AND other.source = 'task-recovery'
     AND other.id <> p.id AND (
      p.source = 'delivery-verification-gap'
      OR ROW(EXISTS (SELECT 1 FROM question q WHERE q.id = other.question_id AND q.state = 'open'),
         other.stall_stage IS NOT NULL, -other.seq) > ROW(false, p.stall_stage IS NOT NULL, -p.seq)
     )
   ))
 )
 AND (sqlc.narg(problem_id)::text IS NULL OR p.id = sqlc.narg(problem_id)::text)
 AND p.seq > sqlc.arg(after_seq)::bigint
 AND (sqlc.narg(through_seq)::bigint IS NULL OR p.seq <= sqlc.narg(through_seq)::bigint)
ORDER BY p.seq
LIMIT sqlc.arg(lim)::int;

-- name: OpenDeliveryVerificationBlockers :many
SELECT * FROM problem
WHERE lifecycle = 'workflow_blocker' AND state = 'open' AND target_kind = 'task' AND target_id = $1
 AND defect_class = 'delivery-verification'
ORDER BY EXISTS (SELECT 1 FROM question q WHERE q.id = problem.question_id AND q.state = 'open') DESC,
 (stall_stage IS NOT NULL) DESC, (source = 'task-recovery') DESC, seq
FOR UPDATE;

-- name: LatestDeliveryVerificationGap :one
SELECT * FROM problem WHERE cause = $1
ORDER BY (state = 'open') DESC, seq DESC LIMIT 1 FOR UPDATE;

-- name: TaskStateShareNowait :one
SELECT state FROM task WHERE id = $1 FOR SHARE NOWAIT;

-- name: ProblemRefreshRecovery :exec
UPDATE problem SET text = @text,
 data = (
   CASE WHEN owner_bot_id IS DISTINCT FROM sqlc.narg(owner_bot_id)::text AND sqlc.narg(owner_bot_id)::text IS NOT NULL
     THEN jsonb_set(
       CASE WHEN data ? 'recoveryBlocked'
         THEN jsonb_set(@data::jsonb, '{recoveryBlocked}', data->'recoveryBlocked', true)
         ELSE @data::jsonb END,
       '{readerMovedAt}', to_jsonb(now()), true)
     WHEN data ? 'readerMovedAt'
     THEN jsonb_set(
       CASE WHEN data ? 'recoveryBlocked'
         THEN jsonb_set(@data::jsonb, '{recoveryBlocked}', data->'recoveryBlocked', true)
         ELSE @data::jsonb END,
       '{readerMovedAt}', data->'readerMovedAt', true)
     WHEN data ? 'recoveryBlocked'
       THEN jsonb_set(@data::jsonb, '{recoveryBlocked}', data->'recoveryBlocked', true)
     ELSE @data::jsonb END
 ),
 owner_bot_id = sqlc.narg(owner_bot_id)::text, seen_at = now(),
 wake_reason = CASE WHEN @wake::boolean AND phase <> 'snoozed' AND question_id IS NULL THEN coalesce(nullif(wake_reason,'idle'),'changed') ELSE wake_reason END,
 quiet_wakes = CASE WHEN @wake::boolean THEN 0 ELSE quiet_wakes END WHERE id = @id AND state='open';

-- name: ProblemsWakePending :one
SELECT EXISTS(SELECT 1 FROM problem WHERE state = 'open' AND phase <> 'snoozed' AND source <> 'reader-watch' AND owner_bot_id = @bot::text AND (held_at IS NULL OR wake_reason = 'untaken') AND wake_reason IS NOT NULL
 AND (severity = 'critical' OR wake_reason <> 'filter-wait' AND misses < 2) -- a clearing one waits (problemClearing)
 AND (wake_reason <> 'interrupted-wait' OR woken_at IS NULL OR woken_at + interval '30 minutes' <= @batch_at::timestamptz)
 AND (wake_reason <> 'changed' OR woken_at IS NULL OR woken_at + interval '30 seconds' <= @batch_at::timestamptz
      OR source = 'bot-failures' OR question_id IS NOT NULL
      OR (stall_stage IN ('manager', 'system') AND stall_pass_id IS NULL))
 AND (data->>'affectedBotId') IS DISTINCT FROM owner_bot_id
 -- Three failed wakes in a row: the coordinator has the bot's items until the Problem about the bot closes.
 AND NOT EXISTS (SELECT 1 FROM bot b WHERE b.id = @bot::text AND b.wakes_failing)
 -- The replan reducer works alone until it offers a restart or a branch to adopt: the owner bot is not woken for it.
 AND NOT (coalesce(stall_stage, '') = 'owner' AND EXISTS (SELECT 1 FROM question hq WHERE hq.id = problem.question_id AND hq.state = 'open'))
 AND NOT (source = 'bot-failures' AND EXISTS (
   SELECT 1 FROM problem gate WHERE gate.cause = 'problem:bot-launch:' || @bot::text AND gate.state = 'open'
 )));

-- name: ProblemsLockWakeBatch :many
-- Re-read at admission, including after a split trigger pass. Leave concurrent writers' rows for the next pass.
SELECT id, seq, phase, count, cause, text, coalesce(wake_reason, '')::text AS reason,
 (stall_stage IS NOT NULL OR severity = 'critical')::bool AS first, coalesce(woken_at, opened_at)::timestamptz AS waits_since FROM problem
WHERE state = 'open' AND phase <> 'snoozed' AND source <> 'reader-watch' AND owner_bot_id = @bot::text AND (held_at IS NULL OR wake_reason = 'untaken') AND wake_reason IS NOT NULL
 AND (severity = 'critical' OR wake_reason <> 'filter-wait' AND misses < 2) -- a clearing one waits (problemClearing)
 AND (wake_reason <> 'interrupted-wait' OR woken_at IS NULL OR woken_at + interval '30 minutes' <= @batch_at::timestamptz)
 AND (wake_reason <> 'changed' OR woken_at IS NULL OR woken_at + interval '30 seconds' <= @batch_at::timestamptz
      OR source = 'bot-failures' OR question_id IS NOT NULL
      OR (stall_stage IN ('manager', 'system') AND stall_pass_id IS NULL))
 AND (data->>'affectedBotId') IS DISTINCT FROM owner_bot_id
 -- Three failed wakes in a row: the coordinator has the bot's items until the Problem about the bot closes.
 AND NOT EXISTS (SELECT 1 FROM bot b WHERE b.id = @bot::text AND b.wakes_failing)
 -- The replan reducer works alone until it offers a restart or a branch to adopt: the owner bot is not woken for it.
 AND NOT (coalesce(stall_stage, '') = 'owner' AND EXISTS (SELECT 1 FROM question hq WHERE hq.id = problem.question_id AND hq.state = 'open'))
 AND NOT (source = 'bot-failures' AND EXISTS (
   SELECT 1 FROM problem gate WHERE gate.cause = 'problem:bot-launch:' || @bot::text AND gate.state = 'open'
 ))
-- The most serious first, because a batch takes what fits: a work stall has the shortest window.
ORDER BY stall_stage IS NULL, array_position(ARRAY['critical', 'normal', 'info'], severity), seq FOR UPDATE SKIP LOCKED;

-- name: ProblemQuestionIDs :many
-- Explicit human decisions linked to recovery retain their own authority.
SELECT q.id FROM problem p JOIN question q ON q.id=p.question_id
WHERE p.id=ANY(@ids::text[]) AND q.state='open'
 AND NOT (q.data ? 'taskFailureTriage' OR q.kind='acceptance')
 AND NOT (p.source IN ('task-recovery','work-stall')
   AND coalesce(q.data->>'escalation','') IN ('product','authority','only-you'));

-- name: ProblemsWoken :exec
-- A direct delivery escalation response leaves any unrelated pending batch work intact.
UPDATE problem SET woken_at = now() WHERE id = ANY(@ids::text[]);

-- name: BotRunRates :many
-- Each live bot's runs in the last window against its usual, for the run-rate breaker (problems.go botBreaker): the median
-- of its runs per hour over its last 168 hours with runs, however long ago a pause puts them. Without this window and the
-- windows that ended in an earlier trip, so a burst never becomes the usual rate. Read only when the window can trip.
-- data is read only for a run without its execution_created row (coalesce stops at the first value).
-- bursts: the burst pauses, read once. Under row security (fleet_app) the planner expects one run where there are
-- thousands, and read audit_log again for every run of the median.
WITH runs AS (
 SELECT e.bot_id, coalesce(c.created_at, to_timestamp((e.data->>'createdAt')::float8 / 1000), e.started_at, e.updated_at) AS at
 FROM bot JOIN execution e ON e.bot_id = bot.id LEFT JOIN execution_created c ON c.execution_id = e.id WHERE bot.tombstoned_at IS NULL AND e.kind = 'agent_run'
), rates AS MATERIALIZED (
 SELECT bot_id, count(*) AS recent FROM runs WHERE at > now() - make_interval(mins => @window_minutes::int) GROUP BY 1
), bursts AS MATERIALIZED (
 SELECT target, at FROM audit_log WHERE field = 'paused' AND payload->>'reason' = 'burst'
)
SELECT b.id, s.name, b.paused, coalesce(b.paused_by, '')::text AS paused_by, b.paused_at, coalesce(b.unpaused_at, now())::timestamptz AS unpaused_at, coalesce(r.recent, 0)::int AS recent,
 coalesce(CASE WHEN r.recent >= @floor::int THEN (SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY h.n) FROM (
  SELECT count(*) AS n FROM runs u WHERE u.bot_id = b.id AND u.at <= now() - make_interval(mins => @window_minutes::int)
   AND NOT EXISTS (SELECT 1 FROM bursts a WHERE a.target = 'bot:' || b.id
    AND a.at >= u.at AND a.at < u.at + make_interval(mins => @window_minutes::int))
  GROUP BY date_trunc('hour', u.at) ORDER BY date_trunc('hour', u.at) DESC LIMIT 168) h) END, 0)::float8 AS median
FROM bot b JOIN bot_revision s ON s.bot_id = b.id AND s.revision = b.revision LEFT JOIN rates r ON r.bot_id = b.id
WHERE b.tombstoned_at IS NULL ORDER BY b.id;

-- name: BotBreakerPause :exec
UPDATE bot SET paused = @paused, paused_at = CASE WHEN @paused THEN now() ELSE paused_at END,
 paused_by = CASE WHEN @paused THEN 'fleet:burst' ELSE paused_by END,
 unpaused_at = CASE WHEN NOT @paused AND paused THEN now() ELSE unpaused_at END WHERE id = @id;

-- name: BotFailedSessions :many
-- Open conversations of live bots whose latest run failed in the last day, by bot and stored cause.
-- Agent liveness replaces only failures covered by its open launch Problem and watchdog-initiated stops.
SELECT s.bot_id::text AS bot_id, bs.name, coalesce(nullif(e.problem, ''), 'unknown')::text AS cause,
 CASE WHEN gate.id IS NULL THEN '' WHEN e.observation = 'confirmed' AND NOT EXISTS (
   SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind = 'start' AND c.status = 'completed'
 ) AND NOT EXISTS (
   SELECT 1 FROM event ev WHERE ev.execution_id = e.id AND fleet_native_launch_work(ev.type, ev.payload)
 ) THEN coalesce(gate.data->>'normalizedProblem', '') ELSE '' END::text AS launch_problem,
 count(*)::int AS n
FROM session s
JOIN bot b ON b.id = s.bot_id AND b.tombstoned_at IS NULL
JOIN bot_revision bs ON bs.bot_id = b.id AND bs.revision = b.revision
LEFT JOIN problem gate ON gate.cause = 'problem:bot-launch:' || b.id AND gate.state = 'open'
JOIN LATERAL (
 SELECT x.id, x.state, x.observation, x.problem, x.ended_at, x.data->>'automaticStop' AS automatic_stop
 FROM execution x WHERE x.session_id = s.id AND x.kind = 'agent_run' AND x.tombstoned_at IS NULL
 ORDER BY x.seq DESC LIMIT 1
) e ON true
WHERE s.bot_id IS NOT NULL AND s.archived_at IS NULL AND s.tombstoned_at IS NULL AND e.state = 'failed' AND e.ended_at > now() - interval '1 day'
  AND e.automatic_stop IS DISTINCT FROM 'native_inactivity'
  -- A run without its Fleet operations is no Problem of the bot: three in a row go to the coordinator (problemsWatch).
  AND run_had_operations(e.id) IS NOT FALSE
GROUP BY 1, 2, 3, 4 ORDER BY 1, 3, 4;

-- name: BotRunsSince :one
SELECT count(*)::int FROM execution e LEFT JOIN execution_created c ON c.execution_id = e.id
 WHERE e.bot_id = @bot::text AND e.kind = 'agent_run'
 AND coalesce(c.created_at, to_timestamp((e.data->>'createdAt')::float8 / 1000), e.started_at, e.updated_at) > @since::timestamptz;

-- name: OpenDeliveryProblems :many
-- A provider observation only touches open CI/delivery problems for its bound repository.
SELECT * FROM problem WHERE source = 'publishing-blocker' AND state = 'open'
 AND (sqlc.narg(host)::text IS NULL OR data->'delivery'->>'host' = sqlc.narg(host)::text)
 AND (sqlc.narg(repo)::text IS NULL OR lower(data->'delivery'->>'repo') = lower(sqlc.narg(repo)::text))
 AND (sqlc.narg(project_id)::text IS NULL OR project_id = sqlc.narg(project_id)::text)
ORDER BY seq;

-- name: OpenDeliveryEscalations :many
SELECT p.* FROM problem p JOIN question q ON q.id = p.question_id
WHERE p.source = 'publishing-blocker' AND p.state = 'open' AND q.state = 'open'
ORDER BY p.seq;

-- name: ProblemLatestSeqForCause :one
SELECT seq FROM problem WHERE cause=$1 ORDER BY seq DESC LIMIT 1;

-- name: ProblemSiteAccessDecision :one
SELECT * FROM question
WHERE kind = 'operator_decision' AND tombstoned_at IS NULL AND data ? 'siteAccessKeys'
  AND (
    (cardinality(sqlc.arg(keys)::text[]) > 0
      AND data->'siteAccessKeys' ?| sqlc.arg(keys)::text[]
      AND (state = 'open' OR (state = 'answered' AND answer = sqlc.arg(approval)::text)))
    OR (cardinality(sqlc.arg(keys)::text[]) = 0 AND project_id = sqlc.arg(project_id)::text AND data->>'problemId' = sqlc.arg(problem_id)::text
      AND state = 'answered' AND answer = sqlc.arg(approval)::text)
  )
ORDER BY (state = 'open') DESC, (data->'siteAccessKeys' ?& sqlc.arg(keys)::text[]) DESC, asked_at DESC, id
LIMIT 1;

-- name: ProblemLinkedTask :one
-- Prefer explicit task links over the task inferred from an execution.
SELECT t.id, t.project_id
FROM problem p
JOIN task t ON t.id = coalesce(
 nullif(p.data->>'taskId', ''),
 (SELECT c.entity_id FROM entity_code c WHERE c.code = p.work AND c.type = 'T'),
 (SELECT e.task_id FROM execution e WHERE e.id = p.data->>'executionId' AND e.tombstoned_at IS NULL)
)
WHERE p.id = sqlc.arg(id)::text AND t.tombstoned_at IS NULL
 AND t.project_id = coalesce(p.project_id, (SELECT b.project_id FROM bot b WHERE b.id = p.owner_bot_id AND b.tombstoned_at IS NULL));

-- name: ProblemStuckClusters :many
WITH stuck AS (
 SELECT seq, coalesce(project_id, '')::text AS project, lower(btrim(source)) AS source,
   btrim(regexp_replace(
     regexp_replace(lower(coalesce(nullif(data->>'reason', ''), nullif(data->>'normalizedProblem', ''),
       nullif(rule, ''), text)),
       '[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}|\m(t-[a-z0-9]+-[0-9]+|p-[0-9]+)\M', '<ref>', 'g'),
     '[[:space:]]+', ' ', 'g'), ' .') AS reason, phase_at
 FROM problem
 WHERE state = 'open' AND closed_at IS NULL AND phase = 'stuck' AND source <> 'stuck-cluster'
   AND (sqlc.narg(project_id)::text IS NULL OR project_id = sqlc.narg(project_id)::text)
), sampled AS (
 SELECT *, row_number() OVER (PARTITION BY project, source, reason ORDER BY seq) AS sample
 FROM stuck
)
SELECT project::text, source::text, reason::text, count(*) AS victims,
       (min(phase_at) <= sqlc.arg(observed_at)::timestamptz - interval '4 hours')::bool AS due,
       array_agg(seq ORDER BY seq) FILTER (WHERE sample <= 3)::bigint[] AS examples
FROM sampled
GROUP BY project, source, reason
ORDER BY victims DESC, project COLLATE "C", source COLLATE "C", reason COLLATE "C";

-- name: ProblemNotifiedInCycle :one
-- True when this open/reopen cycle of the Problem already delivered (or had answered) a non-suppressed
-- notification at the current severity (or higher); a rise to critical is allowed one fresh notification
-- (even on a second rise after dropping back to normal), and an unsent/pending/failed card withdrawn
-- before Telegram delivery, at the coverage reset, by an external takeover or for an agent's or person's question does
-- not suppress its replacement.
-- Exact scoped questions are deduplicated at creation, independently of this generic alert.
SELECT EXISTS (
 SELECT 1 FROM question q
 WHERE q.data->>'problemId' = @problem_id::text
  AND NOT (q.data ? 'problemDecision')
  AND coalesce(q.data->>'suppressTelegram', 'false') <> 'true'
  AND coalesce(q.data #>> '{withdrawal,reason}', '') <> 'coverage-reset'
  AND coalesce(q.data #>> '{withdrawal,kind}', '') NOT IN ('takeover', 'replaced')
  AND coalesce(q.data->'stallActions'->>0, '') <> 'wait'
  AND (
   q.state = 'answered'
   OR EXISTS (
    SELECT 1 FROM telegram_outbox o
    WHERE o.id IN ('q:' || q.id, 'qp:' || q.id, 'qp:' || q.id || ':resend')
     AND o.state IN ('sent', 'unknown')
   )
  )
  AND coalesce((q.data->>'notifyCycle')::int, 0) = @reopened::int
  AND (
   @severity::text <> 'critical'
   OR (
    coalesce(q.data->>'notifySeverity', '') = 'critical'
    AND coalesce((q.data->>'notifyRiseSeq')::int, 0) >= @critical_rise_seq::int
   )
  )
);

-- name: ProblemConnectionReader :exec
UPDATE problem SET owner_bot_id = sqlc.narg(bot), woken_at = NULL,
 data = jsonb_set(data, '{reader}', to_jsonb(@reader::text), true),
 wake_reason = CASE WHEN phase <> 'snoozed' AND sqlc.narg(bot)::text IS NOT NULL THEN 'changed' ELSE NULL END
WHERE id = @id AND state = 'open' AND source = 'connection-health'
 AND (owner_bot_id IS DISTINCT FROM sqlc.narg(bot)::text OR data->>'reader' IS DISTINCT FROM @reader::text);

-- name: ProblemsOwnerDue :one
-- Open Problems that nobody can act on past their limit (state deadlines, S2): no owner bot (or, for a critical one, a
-- paused or deleted owner bot, or the coordinator as its holder), no open owner card, no stall ladder of their own and no live run named in their evidence.
-- Owner-only sources keep their own route.
-- Count again from the end of a linked question that held work, including after a hand-up into Working.
-- Keep the existing clock for escalated Problems with informational cards.
SELECT p.* FROM problem p LEFT JOIN question ended ON ended.id = p.question_id
  AND (p.phase = 'escalated' OR ended.holds_work)
  AND (ended.state <> 'open' OR ended.tombstoned_at IS NOT NULL)
WHERE p.state = 'open' AND p.misses < 2 AND (p.phase IN ('new', 'working', 'stuck') OR (p.phase = 'escalated' AND ended.id IS NOT NULL))
  AND (p.owner_bot_id IS NULL OR p.severity = 'critical' AND (p.held_at IS NOT NULL OR NOT EXISTS (
    SELECT 1 FROM bot b WHERE b.id = p.owner_bot_id AND NOT b.paused AND b.tombstoned_at IS NULL)))
  AND p.stall_stage IS NULL AND p.tombstoned_at IS NULL
  AND p.source NOT IN ('reader-watch', 'watchdog', 'breaker', 'connection-health', 'stuck-cluster', 'task-run-budget')
  -- The replan reducer owns this cause and publishes its own decision with recovery choices.
  -- The clock starts no earlier than this coordinator's start, so a deploy brings no burst.
  AND GREATEST(p.phase_at, (p.data->>'readerMovedAt')::timestamptz, coalesce(ended.answered_at, ended.updated_at), @started::timestamptz) <= @before::timestamptz
  -- One hand-off attempt per limit: a refused or skipped attempt waits one more limit.
  AND coalesce((p.data->>'ownerDeadlineAt')::timestamptz, '-infinity') <= @before::timestamptz
  -- Only an open question that holds work stops the ladder; an informational card (the 30-minute one) does not.
  AND NOT EXISTS (SELECT 1 FROM question q WHERE q.id = p.question_id AND q.state = 'open'
    AND question_blocks_work(q.holds_work, q.id, q.task_id, q.data))
  AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.id = p.data->>'executionId'
    AND e.state IN ('preparing', 'running', 'waiting'))
ORDER BY p.phase_at, p.seq
LIMIT 1 FOR NO KEY UPDATE OF p SKIP LOCKED;

-- name: ProblemHold :execrows
-- The coordinator holds the Problem from now on: its bot handed it up and said what is needed, or somebody took it from the
-- waiting list (no need; only a Problem that waits there). Taking one that was handed up names who took it and keeps the
-- time and the need. A later need replaces nothing: one holder at a time.
UPDATE problem SET held_by = @by::text, held_at = coalesce(held_at, now()), held_need = CASE WHEN held_at IS NULL THEN @need::text ELSE held_need END, wake_reason = NULL
WHERE id = @id AND state = 'open' AND CASE WHEN held_at IS NULL THEN @need::text <> '' OR problem_waiting_since(problem) IS NOT NULL
 ELSE @need::text = '' AND held_by <> @by::text AND (held_by = 'fleet' OR starts_with(held_by, 'bot:')) END;

-- name: ProblemHoldAct :one
-- The act by which the present holder got the Problem: its time, its actor and the person for whom an agent did it. A reopening
-- that puts the holder back records that in one transaction with the opening; it is not the holder's act.
SELECT a.at, a.actor, coalesce(a.on_behalf_of, '')::text AS person FROM audit_log a
WHERE a.target = @target::text AND a.field = 'holder' AND a.value = '"coordinator"'
  AND NOT EXISTS (SELECT 1 FROM audit_log o WHERE o.target = a.target AND o.field = 'open' AND o.at = a.at)
ORDER BY a.seq DESC LIMIT 1;

-- name: ProblemGiveBack :execrows
-- The bot gets a held Problem back and is woken for it; without a bot the 30-minute rule looks for one. A bot that goes on
-- with its own hand-up is not woken: it works on it now.
UPDATE problem SET held_by = NULL, held_at = NULL, held_need = NULL, wake_reason = CASE WHEN @wake::bool THEN 'changed' END, woken_at = NULL, empty_run_by = NULL
WHERE id = @id AND state = 'open' AND held_at IS NOT NULL;

-- name: QuestionsWaiting :many
-- The open questions of the coordinator's list (question_waiting_since).
SELECT q.id, q.code, q.project_id, q.text, w.since::timestamptz AS since,
 -- As exactQuestionEligibility: the task itself asks for a person's own login.
 (q.kind = 'acceptance' AND EXISTS (SELECT 1 FROM task t WHERE t.id = q.task_id AND t.completion_requirements->>'acceptance' = 'human'))::boolean AS person_accepts
FROM question q CROSS JOIN LATERAL (SELECT question_waiting_since(q) AS since) w
WHERE q.state = 'open' AND w.since IS NOT NULL
 AND question_wire_visible(q, @exclude_problem_decisions::boolean, sqlc.narg(outside_project)::text)
 AND (sqlc.narg(project_id)::text IS NULL OR q.project_id = sqlc.narg(project_id)::text)
ORDER BY q.seq;

-- name: ProblemMarkOwnerDeadline :exec
-- Records the hand-off attempt and its rung in the Problem's evidence.
UPDATE problem SET data = data || jsonb_build_object('ownerDeadlineAt', now(), 'ownerDeadlineRung', @rung::text)
WHERE id = @id;

-- name: ProblemAssignDueOwner :execrows
-- The deadline's next rung takes an unowned Problem and is woken for it.
UPDATE problem SET owner_bot_id = @bot::text, wake_reason = 'owner-deadline', woken_at = NULL
WHERE id = @id AND state = 'open' AND owner_bot_id IS NULL AND held_at IS NULL;

-- name: ProblemsOpenOfWork :many
-- The open problems linked to a task named by id or code (problem.work names either), oldest first: the brief, the
-- retirement check and the start fence of Fleet's own reader-watch tasks. The link predicate is the one ProblemTasksIdle uses.
SELECT p.id, p.seq, p.text, p.project_id FROM problem p
JOIN task t ON t.id = @work::text OR t.code = @work::text
WHERE p.state = 'open' AND p.work IN (t.id, coalesce(t.code, t.id)) ORDER BY p.seq;

-- name: TaskProblemBriefSet :one
-- Rewrites the brief of a task Fleet created for problems (created_by 'fleet', Reader watch), only while it is open.
UPDATE task SET expected_outcome = @outcome::text
WHERE (code = @code::text OR id = @code::text) AND created_by = 'fleet' AND tombstoned_at IS NULL
  AND title LIKE 'Reader watch:%'
  AND state NOT IN ('completed','cancelled','failed')
RETURNING id;

-- name: ProblemTasksIdle :many
-- Fleet's reader-watch tasks with no open Problem linked that retirement may cancel (the ProblemTaskRetirable
-- predicate): the sweep for tasks whose last close wake retired nothing. Tasks that were worked are left to their
-- lifecycle, so they never fill the cohort.
SELECT t.id FROM task t
WHERE t.created_by = 'fleet' AND t.tombstoned_at IS NULL AND t.title LIKE 'Reader watch:%'
  AND (t.state = 'queued' OR (t.state = 'paused' AND coalesce(t.state_before_pause, 'queued') IN ('queued','paused')))
  AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.task_id = t.id
    AND (e.started_at IS NOT NULL OR e.state IN ('running','waiting','succeeded')))
  AND NOT EXISTS (SELECT 1 FROM problem p WHERE p.state = 'open' AND p.work IN (t.id, coalesce(t.code, t.id)))
ORDER BY t.seq LIMIT @lim::int;

-- name: ProblemTaskRetirable :one
-- The task has not been worked: queued, or paused from queued, and no run of it ever started (none running, waiting
-- for CI or artifacts, or with a result). Only such a task is retired or refused a start when its problems close;
-- a worked task may hold a delivery or a result awaiting acceptance and settles through its normal lifecycle.
SELECT ((t.state = 'queued' OR (t.state = 'paused' AND coalesce(t.state_before_pause, 'queued') IN ('queued','paused')))
  AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.task_id = t.id
    AND (e.started_at IS NOT NULL OR e.state IN ('running','waiting','succeeded'))))::bool AS retirable
FROM task t WHERE t.id = @id::text;

-- name: TaskByRef :one
-- The task a problem's work names, by id or code, tombstoned included (the caller shows deleted rows): reader-watch
-- links a problem again only when its work names a tombstoned task or a closed reader-watch task.
SELECT id, state, coalesce(created_by, '')::text AS created_by, title, (tombstoned_at IS NOT NULL)::bool AS tombstoned
FROM task WHERE id = @ref::text OR code = @ref::text ORDER BY (id = @ref::text) DESC LIMIT 1;

-- name: ProblemAnsweredCardHolds :one
-- True while the Problem's linked owner card is answered and nothing happened after the answer (T-FLT-1222): the
-- phase and note did not change, and the live duty bot that the ladder would pick was
-- not unpaused (manual or breaker) or created after answered_at, and its Problems duty is the one at the answer. Another
-- save does not count; losing a bot never does. A question of an agent or a person
-- never holds.
SELECT (p.phase_at <= qu.answered_at AND coalesce(p.note_at, p.phase_at) <= qu.answered_at AND NOT EXISTS (
  SELECT 1 FROM bot b
  JOIN bot_revision cur ON cur.bot_id = b.id AND cur.revision = b.revision
  LEFT JOIN LATERAL (SELECT r.duty FROM bot_revision r WHERE r.bot_id = b.id AND r.created_at <= qu.answered_at
    ORDER BY r.revision DESC LIMIT 1) was ON true
  WHERE b.id = @duty::text AND b.tombstoned_at IS NULL AND NOT b.paused
   AND (b.unpaused_at > qu.answered_at OR (cur.duty -> 'problems') IS DISTINCT FROM (was.duty -> 'problems'))
))::bool
FROM problem p JOIN question qu ON qu.id = p.question_id AND qu.state = 'answered' AND qu.answered_at IS NOT NULL
  AND qu.asked_by = 'fleet'
WHERE p.id = @id;

-- name: DispRunCodes :many
-- The codes that name a run: its conversation and its task.
SELECT x.id, coalesce(x.project_id, '')::text AS project_id,
 coalesce((SELECT c.code FROM entity_code c WHERE c.entity_id = x.session_id AND c.superseded_by IS NULL ORDER BY c.issued_at DESC LIMIT 1), '')::text AS conversation,
 coalesce((SELECT c.code FROM entity_code c WHERE c.entity_id = x.task_id AND c.superseded_by IS NULL ORDER BY c.issued_at DESC LIMIT 1), '')::text AS task
FROM execution x WHERE x.id = ANY(@ids::text[]);

-- name: ProblemsBatchRows :many
SELECT * FROM problem WHERE id = ANY(sqlc.arg(ids)::text[]) ORDER BY id FOR UPDATE;

-- name: DispatchRouteRecovered :one
SELECT EXISTS (
 SELECT 1 FROM route_health AS r WHERE r.host_id = sqlc.arg(route_host)::text AND r.state = 'healthy'
  AND greatest(last_success_at, passed_at) > @seen_at::timestamptz
) AND NOT EXISTS (
 SELECT 1 FROM route_health AS r WHERE r.host_id = sqlc.arg(route_host)::text AND r.state <> 'healthy'
) AS recovered;

-- name: ProblemDecisionQuestions :many
-- A scoped card, including a withdrawal, supersedes older cards. Legacy answers are
-- evidence only. Question visibility is still applied by RLS.
SELECT q.* FROM problem p
CROSS JOIN LATERAL (
 SELECT qu.* FROM question qu
 WHERE qu.data->>'problemId' = p.id AND qu.project_id IS NOT DISTINCT FROM p.project_id
  AND qu.tombstoned_at IS NULL
  AND (qu.data ? 'problemDecision' OR (qu.state = 'answered' AND NOT (qu.data ? 'ownerDeadline')))
 ORDER BY (qu.data ? 'problemDecision') DESC, qu.seq DESC LIMIT 1
) q
WHERE p.id = ANY(@ids::text[]);

-- name: ProblemDecisionSettle :exec
UPDATE question SET data = jsonb_set(data, '{problemDecisionStatus}', to_jsonb(@status::text))
WHERE id = @id AND state = 'answered' AND data ? 'problemDecision';

-- name: ProblemResponsibilityRows :many
-- Batch over the page already selected by the normal Problem read. Only the holder decision
-- can see beyond the caller's scope. Run IDs, wait subjects and names use the caller's policies.
-- Normalize each work reference before the RLS-protected lookups. Keep those lookups
-- correlated so PostgreSQL uses index keys without hashing visible execution history.
SELECT p.id, coalesce(problem_holder(p), '')::text AS holder,
 coalesce(a.activity, CASE WHEN p.given_to IS NOT NULL THEN 'unknown' ELSE '' END)::text AS activity,
 coalesce(a.id, '')::text AS run_id,
 coalesce(w.labels, '')::text AS visible_waits,
 coalesce(w.subjects, '[]'::jsonb)::jsonb AS subjects,
 coalesce(w.unconfirmed, false)::boolean AS unconfirmed,
 EXISTS (SELECT 1 FROM question q WHERE q.id = p.question_id
   AND question_wire_visible(q, @exclude_problem_decisions::boolean, sqlc.narg(outside_project)::text))::boolean AS visible_question,
 CASE WHEN @scope_work::boolean THEN NOT EXISTS (
  SELECT 1 FROM (
   SELECT upper(m[1]) AS code FROM regexp_matches(p.work, '\m[TQ]-[A-Z0-9]+-[0-9]+\M', 'gi') m OFFSET 0
  ) ref
  WHERE NOT (
   EXISTS (SELECT 1 FROM task t WHERE t.id = (
     SELECT c.entity_id FROM entity_code c WHERE c.type = 'T' AND c.code = ref.code
   ) OFFSET 0)
   OR EXISTS (SELECT 1 FROM question q WHERE q.code = ref.code
     AND question_wire_visible(q, @exclude_problem_decisions::boolean, sqlc.narg(outside_project)::text) OFFSET 0)
  )
 ) AND NOT EXISTS (
  SELECT 1 FROM (
   SELECT lower(m[1]) AS id FROM regexp_matches(p.work, '\m[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\M', 'gi') m OFFSET 0
  ) ref
  WHERE NOT (
   EXISTS (SELECT 1 FROM task t WHERE t.id = ref.id OFFSET 0)
   OR EXISTS (SELECT 1 FROM execution e WHERE e.id = ref.id OFFSET 0)
   OR EXISTS (SELECT 1 FROM question q WHERE q.id = ref.id
     AND question_wire_visible(q, @exclude_problem_decisions::boolean, sqlc.narg(outside_project)::text) OFFSET 0)
  )
 ) ELSE true END::boolean AS visible_work
FROM problem p
LEFT JOIN LATERAL (
 SELECT r.id, CASE
   WHEN r.observation IS DISTINCT FROM 'confirmed' THEN 'unknown'
   WHEN run_alive(r) THEN r.state::text
   WHEN r.state = 'preparing' THEN 'waiting_to_start'
   ELSE 'idle' END AS activity
 FROM problem_assigned_runs(p) r
 ORDER BY CASE WHEN run_alive(r) AND r.state = 'running' THEN 0 WHEN run_alive(r) THEN 1
   WHEN r.id = p.given_to THEN 2 ELSE 3 END, r.updated_at DESC, r.id
 LIMIT 1
) a ON p.state = 'open'
LEFT JOIN LATERAL (
 SELECT string_agg(DISTINCT w.label, ', ' ORDER BY w.label) AS labels,
  jsonb_agg(DISTINCT subject.value ORDER BY subject.value) AS subjects,
  bool_or(w.unconfirmed) AS unconfirmed
 FROM problem_wait_subjects(p) w
 LEFT JOIN question q ON q.id = w.question_id
  AND question_wire_visible(q, @exclude_problem_decisions::boolean, sqlc.narg(outside_project)::text)
 LEFT JOIN bot b ON starts_with(w.recipient, 'bot:') AND b.id = substr(w.recipient, 5)
 LEFT JOIN bot_revision v ON v.bot_id = b.id AND v.revision = b.revision
 CROSS JOIN LATERAL (
  SELECT jsonb_strip_nulls(jsonb_build_object('kind', w.kind, 'ref', w.ref, 'actorName', v.name)) AS value
 ) subject
 WHERE (p.work <> '' OR p.question_id IS NOT NULL OR p.source = 'task-recovery')
  AND w.kind <> 'notice' AND (w.question_id IS NULL OR q.id IS NOT NULL)
) w ON p.state = 'open'
WHERE p.id = ANY(@ids::text[]);
