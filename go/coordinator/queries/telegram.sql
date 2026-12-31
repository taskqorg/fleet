-- The Telegram channel (telegram.go; migration 107; docs/designs/fleet-telegram.md).

-- name: TelegramUpdateNext :one
-- The offset of the next getUpdates: one past the highest update the journal holds (0: none yet).
SELECT coalesce(max(update_id) + 1, 0)::bigint FROM telegram_update;

-- name: TelegramUpdateAdd :execrows
INSERT INTO telegram_update(id, update_id, payload, chat_id, message_id, from_id, menu_bot_id, menu_evidence_before)
VALUES (@id, @update_id, @payload, sqlc.narg(chat_id), sqlc.narg(message_id), sqlc.narg(from_id),
        sqlc.narg(menu_bot_id), sqlc.narg(menu_evidence_before))
ON CONFLICT DO NOTHING;

-- name: TelegramUpdateDue :many
SELECT id, attempts FROM telegram_update WHERE outcome = '' AND (album_leader IS NULL OR album_leader = id) AND next_attempt_at <= sqlc.arg(now)::pg_catalog.timestamptz
ORDER BY update_id LIMIT sqlc.arg(lim);

-- name: TelegramUpdateGet :one
SELECT * FROM telegram_update WHERE id = $1;

-- name: TelegramUpdateDone :exec
WITH leader AS (
  UPDATE telegram_update AS source SET outcome = @outcome, work_id = sqlc.narg(work_id)
  WHERE source.id = @id AND source.outcome IN ('', 'asked')
  RETURNING source.id, source.outcome, source.work_id
)
UPDATE telegram_update AS member
SET outcome = CASE WHEN leader.outcome = 'delivered' THEN 'album-member' ELSE leader.outcome END,
    work_id = leader.work_id
FROM leader
WHERE member.album_leader = leader.id AND member.id <> leader.id AND member.outcome = '' AND leader.outcome <> 'asked';

-- name: TelegramAlbumWaiting :one
SELECT EXISTS (
  SELECT 1 FROM telegram_update
  WHERE album_leader IS NULL AND outcome = '' AND payload->'message' ? 'media_group_id'
);

-- name: TelegramAlbumPending :many
SELECT * FROM telegram_update
WHERE chat_id = @chat_id AND from_id = @from_id
  AND (outcome = '' OR (outcome = 'asked' AND album_leader = id))
  AND (album_leader IS NULL OR album_leader = id OR album_leader = @leader::text)
  AND payload->'message' ? 'media_group_id'
  AND payload->'message'->>'media_group_id' = @media_group::text
  AND CASE WHEN payload->'message'->>'is_topic_message' = 'true'
           THEN coalesce(payload->'message'->>'message_thread_id', '0') ELSE '0' END = @topic::text
ORDER BY update_id;

-- name: TelegramAlbumFreeze :exec
UPDATE telegram_update SET album_leader = @leader WHERE id = ANY(@members::text[]) AND album_leader IS NULL;

-- name: TelegramMediaRoute :exec
UPDATE telegram_update SET media_route = @route WHERE id = @id AND media_route IS NULL;

-- name: TelegramMediaUpload :exec
UPDATE telegram_update SET media_upload = @upload WHERE id = @id;

-- name: TelegramVoiceClaim :execrows
UPDATE telegram_update SET voice_transcript = '' WHERE id = @id AND voice_transcript IS NULL;

-- name: TelegramVoiceRecord :exec
UPDATE telegram_update SET voice_transcript = @transcript WHERE id = @id AND voice_transcript = '';

-- name: TelegramUpdateByMessage :one
-- The routed human message a Telegram reply points at.
SELECT * FROM telegram_update WHERE chat_id = @chat_id AND message_id = @message_id AND work_id IS NOT NULL
ORDER BY update_id DESC LIMIT 1;

-- name: TelegramUpdatePending :one
SELECT count(*) FROM telegram_update WHERE outcome = '';

-- name: TelegramUnknownSenders :many
-- Telegram users who wrote to the bot without a linked person, newest first (telegram_people).
SELECT from_id::bigint AS telegram_user_id,
       (array_agg(coalesce(payload->'message'->'from'->>'username', '') ORDER BY update_id DESC))[1]::text AS username,
       (array_agg(coalesce(payload->'message'->'from'->>'first_name', '') ORDER BY update_id DESC))[1]::text AS name,
       max(received_at)::timestamptz AS last_at, count(*)::bigint AS messages
FROM telegram_update WHERE outcome = 'unknown-sender' AND from_id IS NOT NULL
  AND from_id NOT IN (SELECT telegram_user_id FROM telegram_person)
GROUP BY from_id ORDER BY max(received_at) DESC LIMIT 50;

-- name: TelegramPersonByUser :one
SELECT * FROM telegram_person WHERE telegram_user_id = $1;

-- name: TelegramPersonGet :one
SELECT * FROM telegram_person WHERE email = $1;

-- name: TelegramPersonList :many
SELECT * FROM telegram_person ORDER BY email;

-- name: TelegramPersonUnlinkUser :exec
-- A Telegram user belongs to one person: linking it to another person unlinks it here first.
DELETE FROM telegram_person WHERE telegram_user_id = @telegram_user_id AND email <> @email;

-- name: TelegramPersonLink :exec
INSERT INTO telegram_person(email, telegram_user_id, username, language)
VALUES (@email, @telegram_user_id, @username, @language)
ON CONFLICT (email) DO UPDATE SET telegram_user_id = EXCLUDED.telegram_user_id, username = EXCLUDED.username,
  language = CASE WHEN EXCLUDED.language <> '' THEN EXCLUDED.language ELSE telegram_person.language END,
  linked_at = CASE WHEN telegram_person.telegram_user_id = EXCLUDED.telegram_user_id THEN telegram_person.linked_at ELSE clock_timestamp() END;

-- name: TelegramPersonSetLanguage :execrows
UPDATE telegram_person SET language = @language WHERE email = @email;

-- name: TelegramPersonDelete :execrows
DELETE FROM telegram_person WHERE email = $1;

-- name: TelegramLinkAdd :exec
INSERT INTO telegram_link(code, email) VALUES (@code, @email);

-- name: TelegramLinkTake :one
-- A /start code links once, within a day of its making.
UPDATE telegram_link SET used_at = clock_timestamp()
WHERE code = $1 AND used_at IS NULL AND created_at > clock_timestamp() - interval '1 day'
RETURNING email;

-- name: TelegramRoomUpsert :one
INSERT INTO telegram_room(id, chat_id, thread_id, kind, title, chat_title)
VALUES (@id, @chat_id, @thread_id, @kind, @title, @chat_title)
ON CONFLICT (chat_id, thread_id) DO UPDATE SET seen_at = clock_timestamp(), kind = EXCLUDED.kind,
  title = CASE WHEN EXCLUDED.title <> '' THEN EXCLUDED.title ELSE telegram_room.title END,
  chat_title = CASE WHEN EXCLUDED.chat_title <> '' THEN EXCLUDED.chat_title ELSE telegram_room.chat_title END
RETURNING *;

-- name: TelegramRoomGet :one
SELECT * FROM telegram_room WHERE id = $1;

-- name: TelegramRoomList :many
SELECT * FROM telegram_room ORDER BY seen_at DESC;

-- name: TelegramRoomSetHint :execrows
UPDATE telegram_room SET project_hint = @project_hint WHERE id = @id;

-- name: TelegramWorkAdd :exec
INSERT INTO telegram_work(id, room_id, session_id, title, created_by) VALUES (@id, @room_id, @session_id, @title, @created_by)
ON CONFLICT DO NOTHING;

-- name: TelegramWorkGet :one
SELECT * FROM telegram_work WHERE id = $1;

-- name: TelegramWorkBySession :one
SELECT * FROM telegram_work WHERE room_id = @room_id AND session_id = @session_id ORDER BY created_at DESC LIMIT 1;

-- name: TelegramWorkOpen :many
-- A room's open work items, most recent first: what the conductor chooses among.
SELECT * FROM telegram_work WHERE room_id = $1 AND closed_at IS NULL ORDER BY last_at DESC LIMIT 8;

-- name: TelegramRoomCurrent :one
-- A room's current conversation: its most recent open work item. In a private chat it is the person's ongoing chat
-- (conversation model step 5); /new closes it.
SELECT * FROM telegram_work WHERE room_id = $1 AND closed_at IS NULL ORDER BY last_at DESC LIMIT 1;

-- name: TelegramRoomCloseWork :exec
UPDATE telegram_work SET closed_at = clock_timestamp() WHERE room_id = $1 AND closed_at IS NULL;

-- name: TelegramWorkList :many
SELECT * FROM telegram_work WHERE closed_at IS NULL ORDER BY last_at DESC LIMIT 500;

-- name: TelegramWorkTouch :exec
UPDATE telegram_work SET last_at = clock_timestamp() WHERE id = $1;

-- name: TelegramWorkClose :execrows
UPDATE telegram_work SET closed_at = clock_timestamp() WHERE id = $1 AND closed_at IS NULL;

-- name: TelegramTurnAdd :exec
INSERT INTO telegram_turn(id, session_id, request_id, work_id, chat_id, thread_id, message_id, email)
VALUES (@id, @session_id, @request_id, sqlc.narg(work_id), @chat_id, @thread_id, @message_id, @email)
ON CONFLICT DO NOTHING;

-- name: TelegramTurnDue :many
SELECT id, attempts FROM telegram_turn WHERE next_attempt_at <= sqlc.arg(now)::pg_catalog.timestamptz
ORDER BY next_attempt_at, id LIMIT sqlc.arg(lim);

-- name: TelegramTurnGet :one
SELECT * FROM telegram_turn WHERE id = $1;

-- name: TelegramTurnTyped :exec
UPDATE telegram_turn SET typing_at = clock_timestamp() WHERE id = $1;

-- name: TelegramTurnsInRoom :many
-- Messages of one chat (and topic) still waiting for their reply: /stop asks their runs to stop.
SELECT * FROM telegram_turn WHERE chat_id = @chat_id AND thread_id = @thread_id ORDER BY id LIMIT 50;

-- name: TelegramTurnDelete :exec
DELETE FROM telegram_turn WHERE id = $1;

-- name: TelegramTurnPending :one
SELECT count(*) FROM telegram_turn;

-- name: TelegramOutboxAdd :exec
INSERT INTO telegram_outbox(id, chat_id, thread_id, kind, reply_to, edit_message_id, text, payload, work_id, session_id)
VALUES (@id, @chat_id, @thread_id, @kind, sqlc.narg(reply_to), sqlc.narg(edit_message_id), @text, sqlc.narg(payload),
        sqlc.narg(work_id), sqlc.narg(session_id))
ON CONFLICT DO NOTHING;

-- name: TelegramOutboxDue :many
-- The oldest pending item of each chat when it is due: one chat's messages leave one at a time, in order.
-- Legacy photos and albums may predate their card. Process them after the pending text.
-- Quiet-hours deferred daily summaries (next_attempt_at > now) stay pending without head-of-line blocking other messages.
SELECT o.id, o.attempts FROM (
  SELECT DISTINCT ON (chat_id) id, attempts, next_attempt_at FROM telegram_outbox
  WHERE state = 'pending'
    AND NOT (starts_with(id, 'daily-summary:') AND next_attempt_at > sqlc.arg(now)::pg_catalog.timestamptz)
  ORDER BY chat_id, (kind = 'photo' AND NOT starts_with(id, 'qp:') AND (NOT starts_with(id, 'qalbum:') OR payload->>'cardId' IS NULL)), created_at, (kind = 'photo'), id
) o WHERE o.next_attempt_at <= sqlc.arg(now)::pg_catalog.timestamptz ORDER BY o.next_attempt_at LIMIT sqlc.arg(lim);

-- name: TelegramOutboxGet :one
SELECT * FROM telegram_outbox WHERE id = $1;

-- name: TelegramDecisionPhotoDeliveries :many
SELECT state, telegram_message_id, text, payload
FROM telegram_outbox
WHERE starts_with(id, 'qphoto:' || sqlc.arg(question_id)::text || ':')
  AND kind='photo' AND chat_id=sqlc.arg(chat_id) AND reply_to=sqlc.arg(reply_to);

-- name: TelegramPhotoRecordCaption :exec
UPDATE telegram_outbox SET payload = jsonb_build_object('artifactId', payload #>> '{}', 'caption', @caption::text)
WHERE id = @id AND state='pending' AND jsonb_typeof(payload)='string';

-- name: TelegramDecisionMediaPrepare :exec
UPDATE telegram_outbox SET text = @text, payload = @payload WHERE id = @id AND state='pending';

-- name: TelegramPhotoCardFallback :exec
UPDATE telegram_outbox SET kind = 'text', payload = @payload, error = NULL
WHERE id = @id AND state = 'pending' AND kind = 'photo';

-- name: TelegramOutboxSettle :exec
UPDATE telegram_outbox SET state = @state, telegram_message_id = sqlc.narg(telegram_message_id), sent_at = clock_timestamp(),
  error = sqlc.narg(error),
  payload = CASE WHEN sqlc.narg(provider_edit_at)::bigint IS NOT NULL AND payload ? 'questionVersion'
    THEN payload || jsonb_build_object('providerEditAt', sqlc.narg(provider_edit_at)::bigint) ELSE payload END
WHERE id = @id AND state = 'pending';

-- name: TelegramOutboxFence :execrows
-- Fence a non-idempotent provider call before leaving the transaction.
UPDATE telegram_outbox SET error = 'send-in-flight:' || coalesce(error, '')
WHERE id = $1 AND state = 'pending' AND NOT starts_with(coalesce(error, ''), 'send-in-flight:');

-- name: TelegramOutboxRestoreFormat :exec
UPDATE telegram_outbox SET error = sqlc.narg(format_error)
WHERE id = @id AND state = 'pending';

-- name: TelegramPrivateMediaPairDrop :exec
DELETE FROM telegram_outbox
WHERE chat_id = @chat_id AND state = 'pending'
  AND id IN ('qalbum:' || @question_id::text, 'qp:' || @question_id::text, 'qp:' || @question_id::text || ':resend')
  AND NOT starts_with(coalesce(error, ''), 'send-in-flight:');

-- name: TelegramMediaAccepted :exec
UPDATE telegram_outbox SET state = 'sent', telegram_message_id = @message_id, reply_to = sqlc.narg(reply_to),
  payload = payload || jsonb_build_object('accepted', @accepted::jsonb),
  sent_at = clock_timestamp(), error = NULL
WHERE id = @id AND state = 'pending';

-- name: TelegramOutboxBySent :one
-- The Fleet message a Telegram reply points at.
SELECT * FROM telegram_outbox WHERE chat_id = @chat_id AND telegram_message_id = @telegram_message_id LIMIT 1;

-- name: TelegramOutboxPending :one
SELECT count(*) FROM telegram_outbox WHERE state = 'pending';

-- name: TelegramOutboxMarkRichRefused :exec
-- Telegram refused the item as a rich message: its next send is HTML, with text its first HTML part.
UPDATE telegram_outbox SET error = 'rich-refused', text = @text, payload = sqlc.narg(payload) WHERE id = @id AND state = 'pending';

-- name: TelegramOutboxAddPart :exec
-- A further HTML part of a refused rich message: it follows the item in the chat's order (created_at, id).
INSERT INTO telegram_outbox(id, chat_id, thread_id, kind, text, payload, work_id, session_id, created_at, error)
SELECT @part_id::text, o.chat_id, o.thread_id, o.kind, @text::text, sqlc.narg(payload)::jsonb, o.work_id, o.session_id, o.created_at, 'rich-refused'
FROM telegram_outbox o WHERE o.id = @id
ON CONFLICT DO NOTHING;

-- name: TelegramOutboxMarkPlain :exec
-- Telegram refused the item's formatting: its next send goes as plain text.
UPDATE telegram_outbox SET error = 'html-refused' WHERE id = $1 AND state = 'pending';

-- name: TelegramWorkStatusMessage :one
-- A work item's status message: the "New: <title>" notice that opened it, edited in place afterwards.
SELECT * FROM telegram_outbox WHERE work_id = $1 AND id LIKE 'notice:newwork:%' ORDER BY created_at LIMIT 1;

-- name: TelegramTurnOthers :one
-- Messages of a work item still waiting for their reply, besides this one: its status stays "working" until the last.
SELECT count(*) FROM telegram_turn WHERE work_id = @work_id AND id <> @id;

-- name: TelegramWorkLock :exec
-- Serialises the reply steps of one work item, so the last one to end sees the others gone and writes the status.
SELECT id FROM telegram_work WHERE id = $1 FOR UPDATE;

-- name: TelegramSessionRun :one
-- Where a work item's conversation stands: its newest run, its open questions and its recent runs (for delivery).
SELECT coalesce((SELECT e.state::text FROM execution e WHERE e.session_id = @session_id ORDER BY e.seq DESC LIMIT 1), '')::text AS run_state,
  (SELECT coalesce(e.ended_at, e.started_at, e.updated_at) FROM execution e WHERE e.session_id = @session_id ORDER BY e.seq DESC LIMIT 1)::timestamptz AS run_at,
  (SELECT count(*) FROM question q WHERE q.session_id = @session_id AND q.state = 'open' AND question_subject_live(q.id, q.task_id, q.data))::bigint AS open_questions,
  coalesce((SELECT array_agg(r.id ORDER BY r.seq DESC) FROM (SELECT e.id, e.seq FROM execution e WHERE e.session_id = @session_id ORDER BY e.seq DESC LIMIT 20) r), '{}')::text[] AS execution_ids;

-- name: TelegramWorkActive :many
-- Open work items with activity in the last week: the milestone pass looks at their state.
SELECT * FROM telegram_work WHERE closed_at IS NULL AND last_at > clock_timestamp() - interval '7 days' ORDER BY last_at DESC LIMIT 200;

-- name: TelegramSiblingAlertState :one
-- Reports whether a same-cycle sibling Problem question already settled as sent/unknown ('settled')
-- or is currently fenced send-in-flight ('in_flight'), else ''. An expired coverage offer and a card
-- that an external takeover withdrew are distinct.
SELECT coalesce((
  SELECT CASE WHEN o.state IN ('sent', 'unknown') THEN 'settled' ELSE 'in_flight' END
  FROM question q
  JOIN question prev ON prev.id <> q.id
    AND prev.data->>'problemId' = q.data->>'problemId'
    AND NOT (prev.data ? 'problemDecision') AND NOT (q.data ? 'problemDecision')
    AND coalesce(prev.data #>> '{withdrawal,reason}', '') <> 'coverage-reset'
    AND coalesce(prev.data #>> '{withdrawal,kind}', '') NOT IN ('takeover', 'replaced')
    AND coalesce(prev.data->'stallActions'->>0, '') <> 'wait'
    AND coalesce((prev.data->>'notifyCycle')::int, 0) = coalesce((q.data->>'notifyCycle')::int, 0)
    AND (
      coalesce(q.data->>'notifySeverity', '') <> 'critical'
      OR (
        coalesce(prev.data->>'notifySeverity', '') = 'critical'
        AND coalesce((prev.data->>'notifyRiseSeq')::int, 0) >= coalesce((q.data->>'notifyRiseSeq')::int, 0)
      )
    )
  JOIN telegram_outbox o ON o.id IN ('q:' || prev.id, 'qp:' || prev.id, 'qp:' || prev.id || ':resend')
  WHERE q.id = @question_id::text
    AND q.data ? 'problemId'
    AND (
      o.state IN ('sent', 'unknown')
      OR (o.state = 'pending' AND coalesce(o.error, '') LIKE 'send-in-flight:%')
    )
  ORDER BY (o.state IN ('sent', 'unknown')) DESC
  LIMIT 1
), '')::text;

-- name: TelegramQuestionsToPush :many
-- Open questions of a work item's conversation (a private chat's current one included) not yet sent to Telegram, with
-- where they go. The caller limits the batch after checking delivery preferences.
-- alerted: problem questions already sent, read from the outbox side. A card id computed from question.id cannot use the
-- outbox key under RLS (|| is not leakproof): every question was compared with every outbox row, for each open question.
WITH alert_card AS MATERIALIZED (
  SELECT CASE WHEN o.id LIKE 'qp:%:resend' THEN substr(o.id, 4, length(o.id) - 10)
    WHEN starts_with(o.id, 'qp:') THEN substr(o.id, 4) ELSE substr(o.id, 3) END AS question_id
  FROM telegram_outbox o
  WHERE (starts_with(o.id, 'q:') OR starts_with(o.id, 'qp:'))
    AND (o.state IN ('sent', 'unknown') OR (o.state = 'pending' AND coalesce(o.error, '') LIKE 'send-in-flight:%'))
), alerted AS MATERIALIZED (
  SELECT prev.id, prev.data->>'problemId' AS problem_id, prev.data->>'notifyCycle' AS cycle,
    coalesce(prev.data->>'notifySeverity', '') AS severity, prev.data->>'notifyRiseSeq' AS rise_seq
  FROM alert_card c
  JOIN question prev ON prev.id = c.question_id
  WHERE prev.data ? 'problemId' AND NOT (prev.data ? 'problemDecision')
    AND coalesce(prev.data #>> '{withdrawal,reason}', '') <> 'coverage-reset'
    AND coalesce(prev.data #>> '{withdrawal,kind}', '') NOT IN ('takeover', 'replaced')
    AND coalesce(prev.data->'stallActions'->>0, '') <> 'wait'
)
SELECT q.id, q.kind::text AS kind, q.text, q.options, w.session_id::text AS session_id, w.id AS work_id, r.chat_id, r.thread_id
FROM question q
JOIN telegram_work w ON w.session_id = coalesce(q.session_id, q.data #>> '{taskFailureTriage,roomSessionId}') AND w.closed_at IS NULL
JOIN telegram_room r ON r.id = w.room_id
WHERE q.state = 'open' AND question_subject_live(q.id, q.task_id, q.data) AND (q.asked_at > clock_timestamp() - interval '2 days' OR q.data ? 'taskFailureTriage')
  AND q.class IN ('owner_action', 'owner_decision')
  AND NOT (q.data ?| ARRAY['deliveryAuthority','stallEscalation'])
  AND coalesce((q.data->>'suppressTelegram')::boolean, false) = false
  AND coalesce(q.addressed_to, '') NOT LIKE 'bot:%'
  AND (q.task_id IS NULL OR task_recovery_question_cause(q.kind::text, q.asked_by, q.data) IS NULL)
  AND NOT EXISTS (SELECT 1 FROM telegram_outbox o WHERE o.id IN ('q:' || q.id, 'qp:' || q.id, 'qp:' || q.id || ':resend'))
  AND NOT EXISTS (
    SELECT 1 FROM alerted prev
    WHERE q.data ? 'problemId' AND NOT (q.data ? 'problemDecision')
      AND prev.id <> q.id
      AND prev.problem_id = q.data->>'problemId'
      AND coalesce(prev.cycle::int, 0) = coalesce((q.data->>'notifyCycle')::int, 0)
      AND (coalesce(q.data->>'notifySeverity', '') <> 'critical'
        OR prev.severity = 'critical' AND coalesce(prev.rise_seq::int, 0) >= coalesce((q.data->>'notifyRiseSeq')::int, 0))
  )
ORDER BY q.seq;

-- name: TelegramPrivateDecisions :many
-- Delivery candidates and existing cards. humanOnly contributes to delivery routing.
SELECT q.id, q.code, q.kind::text AS kind, q.text, q.options, q.data, q.task_id, q.session_id, q.updated_at, t.code AS task_code,
  coalesce(t.title, '')::text AS task_title, coalesce(t.expected_outcome, '')::text AS task_outcome,
  coalesce(q.project_id, t.project_id, s.project_id, '')::text AS project,
  (q.project_id IS NULL)::boolean AS outside_project, q.addressed_to,
  EXISTS (SELECT 1 FROM telegram_work w WHERE w.session_id=coalesce(q.session_id, q.data #>> '{taskFailureTriage,roomSessionId}')
    AND w.closed_at IS NULL) AS room_bound,
  coalesce(t.directed_by, '')::text AS task_director, coalesce(s.directed_by, '')::text AS session_director,
  coalesce(CASE WHEN q.data ? 'deliveryAuthority' THEN '' ELSE coalesce(
    nullif(q.addressed_to, ''), nullif(t.directed_by, ''), nullif(s.directed_by, ''), '') END, '')::text AS holder,
  coalesce(push.state, '')::text AS pushed, coalesce(push.id, '')::text AS card_id, push.sent_at,
  coalesce(q.asked_at < sqlc.arg(check_before)::timestamptz, false)::boolean AS delivery_overdue,
  CASE WHEN sqlc.arg(delivery_check)::boolean THEN EXISTS (
    SELECT 1 FROM problem p WHERE p.cause='telegram-card:' || q.code
  ) ELSE false END::boolean AS delivery_reported,
  EXISTS (SELECT 1 FROM telegram_outbox o WHERE o.id='qp:' || q.id || ':resend') AS resend_queued,
  (coalesce(q.updated_at <= push.created_at, false) OR EXISTS (
    SELECT 1 FROM telegram_outbox o WHERE o.id='qcopy:' || q.id || CASE WHEN q.data ? 'inboxPresentation' THEN ':ru' ELSE '' END
  ))::boolean AS copy_queued,
  upgrade.action_context_due::boolean AS action_context_due,
  EXISTS (SELECT 1 FROM telegram_outbox o WHERE o.id='qrem:' || q.id) AS reminder_edit,
  EXISTS (SELECT 1 FROM telegram_outbox o WHERE o.id='qr:' || q.id) AS legacy_reminder,
  coalesce((
    SELECT jsonb_agg(jsonb_build_object('code', wait.code, 'project', wait.project) ORDER BY wait.seq)
    FROM (
      SELECT coalesce(t.code, t.id) AS code, coalesce(t.project_id, '') AS project, t.seq
      WHERE t.state='waiting' AND (t.wait_reason IN ('question', 'awaiting result') OR q.kind='acceptance')
      UNION ALL
      SELECT coalesce(dependent.code, dependent.id), coalesce(dependent.project_id, ''), dependent.seq
      FROM task_dependency d JOIN task dependent ON dependent.id=d.task_id
      WHERE d.depends_on_task_id=t.id AND d.kind='blocks' AND t.state='waiting'
        AND dependent.state IN ('queued','waiting') AND dependent.tombstoned_at IS NULL
    ) wait
  ), '[]'::jsonb)::jsonb AS waiting
FROM question q
LEFT JOIN task t ON t.id=q.task_id AND t.tombstoned_at IS NULL
LEFT JOIN session s ON s.id=q.session_id AND s.tombstoned_at IS NULL
LEFT JOIN LATERAL (
  SELECT o.id, o.state, o.created_at, o.sent_at, o.telegram_message_id, o.text FROM telegram_outbox o
  WHERE o.id IN ('qp:' || q.id, 'qp:' || q.id || ':resend')
  ORDER BY (o.state='sent') DESC, (o.id='qp:' || q.id || ':resend') DESC LIMIT 1
) push ON true
CROSS JOIN LATERAL (VALUES (coalesce(
  push.text ~ '(^|\n)(Can you complete the requested action in Fleet[?]|Можете выполнить запрошенное действие в Fleet[?])(\n|$)', false)
  AND NOT EXISTS (SELECT 1 FROM telegram_outbox o WHERE o.id='qcopy:' || q.id || ':action-context'))) upgrade(action_context_due)
WHERE (q.state='open' OR @include_closed::boolean AND sqlc.narg(question_id)::text IS NOT NULL)
  AND q.tombstoned_at IS NULL
  AND (q.state<>'open' OR (question_subject_live(q.id, q.task_id, q.data) AND q.class IN ('owner_action', 'owner_decision') AND NOT task_recovery_offer_retired(q.id)))
  AND (NOT sqlc.arg(stalls_only)::boolean OR q.data ? 'stallEscalation')
  AND (q.task_id IS NULL OR t.id IS NOT NULL)
  AND (
    sqlc.narg(question_id)::text IS NOT NULL
    OR push.id IS NOT NULL
    OR NOT EXISTS (
      SELECT 1 FROM question prev
      JOIN telegram_outbox o ON o.id IN ('q:' || prev.id, 'qp:' || prev.id, 'qp:' || prev.id || ':resend')
      WHERE q.data ? 'problemId'
        AND prev.id <> q.id
        AND prev.data->>'problemId' = q.data->>'problemId'
        AND NOT (prev.data ? 'problemDecision') AND NOT (q.data ? 'problemDecision')
        AND coalesce(prev.data #>> '{withdrawal,reason}', '') <> 'coverage-reset'
        AND coalesce(prev.data #>> '{withdrawal,kind}', '') NOT IN ('takeover', 'replaced')
        AND coalesce(prev.data->'stallActions'->>0, '') <> 'wait'
        AND coalesce((prev.data->>'notifyCycle')::int, 0) = coalesce((q.data->>'notifyCycle')::int, 0)
        AND (
          coalesce(q.data->>'notifySeverity', '') <> 'critical'
          OR (
            coalesce(prev.data->>'notifySeverity', '') = 'critical'
            AND coalesce((prev.data->>'notifyRiseSeq')::int, 0) >= coalesce((q.data->>'notifyRiseSeq')::int, 0)
          )
        )
        AND (
          o.state IN ('sent', 'unknown')
          OR (o.state = 'pending' AND coalesce(o.error, '') LIKE 'send-in-flight:%')
        )
    )
  )
  AND (
    sqlc.narg(question_id)::text IS NOT NULL AND push.state='sent'
    OR (
      q.class IN ('owner_action', 'owner_decision')
      AND coalesce(q.addressed_to, '') NOT LIKE 'bot:%'
      AND task_recovery_question_cause(q.kind::text, q.asked_by, q.data) IS NULL
      AND (q.kind IN ('acceptance','secret')
        OR q.data @> '{"humanOnly":true}'::jsonb
        OR q.data ?| ARRAY['designOffer','productChoice','access','budgetAsk','approval','deliveryAuthority','taskFailureTriage','stallEscalation','siteAccessKeys']
        OR q.data->>'escalation' IN ('only-you','product','authority')
        OR (q.kind IN ('agent_question','operator_decision') AND nullif(q.addressed_to, '') IS NOT NULL)
        OR (q.kind='operator_decision' AND (q.project_id IS NULL OR q.task_id IS NULL) AND (t.id IS NOT NULL OR s.id IS NOT NULL))
        OR (q.kind='agent_question' AND q.request_id IS NOT NULL AND (t.id IS NOT NULL OR s.id IS NOT NULL))
        OR (sqlc.narg(question_id)::text IS NOT NULL AND push.state='sent' AND push.telegram_message_id IS NOT NULL
            AND q.kind IN ('agent_question','operator_decision')))
    )
  )
  AND (sqlc.narg(question_id)::text IS NOT NULL AND q.id=sqlc.narg(question_id)
       OR sqlc.narg(question_id)::text IS NULL
       AND (
       sqlc.arg(delivery_check)::boolean AND q.code IS NOT NULL
       OR NOT sqlc.arg(delivery_check)::boolean
       AND NOT EXISTS (SELECT 1 FROM telegram_outbox o WHERE o.id='q:' || q.id)
       AND (NOT EXISTS (SELECT 1 FROM telegram_outbox o WHERE o.id IN ('qr:' || q.id, 'qrem:' || q.id))
            OR upgrade.action_context_due
            OR q.data ?| ARRAY['inboxPresentation','inboxRecommendation'] AND q.updated_at > push.created_at AND NOT EXISTS (SELECT 1 FROM telegram_outbox o WHERE o.id='qcopy:' || q.id || CASE WHEN q.data ? 'inboxPresentation' THEN ':ru' ELSE '' END))
       AND (q.data ?| ARRAY['deliveryAuthority','stallEscalation'] OR NOT EXISTS (
          SELECT 1 FROM telegram_work w WHERE w.session_id=coalesce(q.session_id, q.data #>> '{taskFailureTriage,roomSessionId}')
            AND w.closed_at IS NULL))))
ORDER BY q.seq;

-- name: TelegramCardProblemsEnded :many
-- Causes of open card delivery problems whose question is no longer open.
WITH reported AS MATERIALIZED (
  SELECT p.cause, substr(p.cause, length('telegram-card:') + 1) AS code FROM problem p
  WHERE p.state='open' AND p.source='telegram-delivery' AND starts_with(p.cause, 'telegram-card:')
)
SELECT r.cause FROM reported r JOIN question q ON q.code=r.code WHERE q.state <> 'open';

-- name: TelegramCardDeliveries :many
-- Latest accepted version of each original in the intended chat. Non-accepted edits never change what the person sees.
SELECT o.id, o.state, o.telegram_message_id, coalesce(e.id, o.id)::text AS visible_id,
  coalesce(e.text, o.text)::text AS text, CASE WHEN e.id IS NULL THEN o.payload ELSE e.payload END::jsonb AS payload
FROM telegram_outbox o
LEFT JOIN LATERAL (
  SELECT edit.id, edit.text, edit.payload FROM telegram_outbox edit
  WHERE edit.chat_id=o.chat_id AND edit.kind='edit' AND edit.edit_message_id=o.telegram_message_id
    AND edit.state='sent' AND edit.telegram_message_id=o.telegram_message_id
    AND (NOT starts_with(edit.id, 'qframe:') OR jsonb_typeof(edit.payload)='object')
  ORDER BY edit.sent_at DESC NULLS LAST, edit.created_at DESC, edit.id DESC LIMIT 1
) e ON true
WHERE o.chat_id=sqlc.arg(chat_id)::bigint AND o.thread_id=0 AND (o.kind='text' OR o.kind='photo' AND starts_with(o.id, 'qp:'))
  AND (o.id IN ('q:' || @question_id::text, 'qp:' || @question_id::text)
       OR starts_with(o.id, 'q:' || @question_id::text || ':')
       OR starts_with(o.id, 'qp:' || @question_id::text || ':')
       OR starts_with(o.id, 'qn:' || @question_id::text || ':'));

-- name: TelegramPrivateCardDrop :exec
DELETE FROM telegram_outbox WHERE id=$1 AND state='pending';

-- name: TelegramAnsweredPrivateCardsToLocalize :many
-- A Russian history edit reuses a card that was actually sent.
WITH ru_cards AS MATERIALIZED (
  SELECT o.id, o.chat_id,
    substr(o.id, 4) AS full_id,
    CASE WHEN o.id LIKE 'qp:%:resend' THEN substr(o.id, 4, length(o.id) - 10) END AS base_id
  FROM telegram_outbox o
  JOIN telegram_person tp ON tp.telegram_user_id = o.chat_id AND tp.language = 'ru'
  WHERE o.state = 'sent' AND o.telegram_message_id IS NOT NULL AND starts_with(o.id, 'qp:')
),
ru_candidates AS (
  SELECT id, chat_id, full_id AS question_id FROM ru_cards
  UNION ALL
  SELECT id, chat_id, base_id AS question_id FROM ru_cards WHERE base_id IS NOT NULL
)
SELECT DISTINCT q.id, c.chat_id
FROM ru_candidates c
JOIN question q ON q.id = c.question_id
WHERE q.state = 'answered' AND q.tombstoned_at IS NULL
  AND (q.kind = 'acceptance' OR q.data ?| ARRAY['designOffer','productChoice'])
  AND NOT (q.data ?| ARRAY['inboxPresentation','inboxRussianRequested'])
  AND c.id IN ('qp:' || q.id, 'qp:' || q.id || ':resend')
ORDER BY q.id;

-- name: TelegramDecisionAskRecommendation :execrows
UPDATE question SET data=data || jsonb_build_object('recommendationBot', @bot_id::text)
       || CASE WHEN @russian::boolean THEN '{"inboxRussianRequested":true}'::jsonb ELSE '{}'::jsonb END
WHERE question.id = @id
  AND (state='open' OR @russian::boolean AND state='answered' AND EXISTS (
      SELECT 1 FROM telegram_outbox o WHERE o.id IN ('qp:' || question.id, 'qp:' || question.id || ':resend') AND o.state='sent' AND o.telegram_message_id IS NOT NULL))
  AND CASE WHEN @russian::boolean THEN NOT (data ?| ARRAY['inboxPresentation','inboxRussianRequested'])
           ELSE NOT (data ? 'recommendationBot') END;

-- name: TelegramDecisionSaveRecommendation :execrows
UPDATE question SET data=data || @copy::jsonb
WHERE question.id = @id AND (question.state='open' OR @localize_answered::boolean AND question.state='answered');

-- name: TelegramQuestionsEnded :many
-- Questions sent to Telegram that were answered or withdrawn since, whose message does not say so yet.
-- edit(id) stays inline: worked out in a materialized step, the planner (row security makes it expect a handful of
-- histories) compared every card with every history, 3.4 s in production (2026-12-25).
WITH history_outbox AS MATERIALIZED (
  SELECT id, state, telegram_message_id, text, chat_id
  FROM telegram_outbox
  WHERE starts_with(id, 'qend:') OR starts_with(id, 'qlog:')
),
-- A card whose ':delivered' history exists is finished: without this its reply was looked up again in every pass.
sent_cards AS MATERIALIZED (
  SELECT o.id, o.chat_id, o.telegram_message_id, split_part(o.id, ':', 2) AS question_id
  FROM telegram_outbox o
  WHERE o.state = 'sent' AND o.telegram_message_id IS NOT NULL
    AND (starts_with(o.id, 'q:') OR starts_with(o.id, 'qp:') OR starts_with(o.id, 'qn:'))
    AND NOT ((CASE WHEN starts_with(o.id, 'q:') THEN 'qend:' || substr(o.id, 3)
      WHEN starts_with(o.id, 'qp:') THEN 'qlog:' || substr(o.id, 4)
      ELSE 'qend:' || o.id END || ':delivered') = ANY (SELECT id FROM history_outbox))
),
-- Histories that still say the answer waits, under the id without its variant suffix: one equality to hash,
-- where an IN over the five ids compared every card with every history.
waiting_history AS MATERIALIZED (
  SELECT left(h.id, length(h.id) - length(v.suffix)) AS base_id, h.chat_id, h.telegram_message_id
  FROM history_outbox h
  JOIN (VALUES (''), (':ru'), (':context'), (':context:ru'), (':recommendation:ru')) v(suffix)
    ON right(h.id, length(v.suffix)) = v.suffix
  WHERE h.state = 'sent' AND (position(' · waiting: ' in h.text) > 0
    OR position(' · Awaiting delivery' in h.text) > 0 OR position(' · Ожидает доставки' in h.text) > 0)
)
SELECT q.id, q.kind::text AS kind, q.state::text AS state, coalesce(q.answer, '')::text AS answer, coalesce(q.answered_by, '')::text AS answered_by, q.text, q.options, q.answered_at,
  o.id AS card_id, o.chat_id, o.telegram_message_id,
  edit.id::text AS edit_id
FROM sent_cards o
JOIN question q ON q.id = o.question_id AND q.state <> 'open'
  AND (o.id = 'q:' || q.id OR starts_with(o.id, 'qp:') OR starts_with(o.id, 'qn:'))
LEFT JOIN telegram_person tp ON tp.telegram_user_id = o.chat_id AND starts_with(o.id, 'qp:')
CROSS JOIN LATERAL (VALUES (CASE
  WHEN starts_with(o.id, 'q:') THEN 'qend:' || q.id
  WHEN starts_with(o.id, 'qp:') THEN 'qlog:' || substr(o.id, 4)
  ELSE 'qend:' || o.id END)) base_history(id)
CROSS JOIN LATERAL (VALUES (base_history.id ||
  CASE WHEN tp.language='ru' AND q.data ? 'inboxPresentation' THEN ':ru' ELSE '' END)) history(id)
LEFT JOIN history_outbox prior_history ON prior_history.id = history.id
-- Keep the original message ID when repairing acknowledged private history.
CROSS JOIN LATERAL (VALUES (CASE
  -- Seven days bound the reply lookup: the latest reply so far began 7 hours after its answer.
  WHEN q.state='answered' AND q.answered_at >= now() - interval '7 days'
    AND EXISTS (SELECT 1 FROM waiting_history w
      WHERE w.base_id=base_history.id AND w.chat_id=o.chat_id AND w.telegram_message_id=o.telegram_message_id)
    -- OFFSET 0 keeps the message lookup first, by its sessions: joined freely, every run was read per answered card.
    -- The request id comes from an array: under row security '||' in the condition keeps message_request from serving it,
    -- and every message of the session was read for each waiting card.
    -- Worked out in its own lateral step with OFFSET 0, the statement took 4.9 s a call in production, not 0.3 s (2026-12-29).
    AND (EXISTS (SELECT 1 FROM task_wake w WHERE w.id=ANY(ARRAY(SELECT 'reply:'||q.id))
           AND w.disposition NOT IN ('ordinary message admitted','ordinary message recorded'))
      OR EXISTS (SELECT 1 FROM (
        SELECT m.execution_id FROM message m
        WHERE m.session_id=ANY(ARRAY(SELECT q.session_id WHERE q.session_id IS NOT NULL
            UNION ALL SELECT s.id FROM session s WHERE q.session_id IS NULL AND s.task_id=q.task_id))
          AND m.request_id=ANY(ARRAY(SELECT 'reply:'||q.id)) AND m.source='wake' AND m.tombstoned_at IS NULL OFFSET 0
      ) reply JOIN execution x ON x.id=reply.execution_id
      WHERE x.started_at IS NOT NULL AND x.tombstoned_at IS NULL))
  THEN base_history.id || ':delivered'
  WHEN starts_with(o.id, 'qp:') AND prior_history.state='sent'
    AND prior_history.telegram_message_id=o.telegram_message_id AND (
      (q.kind='secret' OR q.data ?| ARRAY['access','budgetAsk'] OR q.data->>'escalation'='only-you')
        AND (position('Can you complete the requested action in Fleet?' in prior_history.text)>0
          OR position('Можете выполнить запрошенное действие в Fleet?' in prior_history.text)>0)
      OR q.answered_by='fleet:delivery' AND (position('Author unavailable' in prior_history.text)>0
          OR position('Автор неизвестен' in prior_history.text)>0)
      OR prior_history.text ~ '✓ (Answered|Ответ|Selected|Выбрано): [[:space:]]*(\{|\[)'
    )
  THEN 'qlog:' || substr(o.id, 4) || ':context' ||
    CASE WHEN tp.language='ru' AND q.data ? 'inboxPresentation' THEN ':ru' ELSE '' END
  WHEN q.kind='acceptance' AND q.state='answered' AND starts_with(o.id, 'qp:')
    AND tp.language='ru' AND q.data ?& ARRAY['inboxPresentation','inboxRecommendation']
    AND q.data->'inboxRecommendation'->>'option' IN ('accepted','rejected')
    AND prior_history.state='sent' AND prior_history.telegram_message_id=o.telegram_message_id
    AND position('**Рекомендация:' in prior_history.text)=0 AND position('★' in prior_history.text)=0
  THEN 'qlog:' || substr(o.id, 4) || ':recommendation:ru'
  ELSE history.id END)) edit(id)
LEFT JOIN history_outbox e ON e.id = edit.id
WHERE e.id IS NULL
  AND (NOT starts_with(o.id, 'qp:') OR edit.id LIKE '%:ru' OR edit.id LIKE '%:context' OR edit.id LIKE '%:delivered'
    OR (NOT (('qlog:' || substr(o.id, 4)) = ANY (SELECT id FROM history_outbox))
        AND NOT (('qlog:' || substr(o.id, 4) || ':ru') = ANY (SELECT id FROM history_outbox))))
LIMIT 50;

-- name: TelegramLegacyDecisionNotices :many
-- Clear old live counters and standalone reminders after their decision closes.
SELECT o.id, o.chat_id, o.telegram_message_id
FROM telegram_outbox o
WHERE o.state='sent' AND o.telegram_message_id IS NOT NULL
  AND ((o.id LIKE 'qb:%' AND o.payload IS NULL)
    OR (o.id LIKE 'qr:%' AND EXISTS (
      SELECT 1 FROM question q WHERE q.id=split_part(o.id, ':', 2) AND q.state <> 'open')))
  AND NOT EXISTS (SELECT 1 FROM telegram_outbox edit WHERE edit.id='qclear:' || o.id)
ORDER BY o.created_at
LIMIT 50;

-- name: TelegramCollapsedOpenCards :many
-- Recover acknowledged legacy cleanup on original private cards that still need an answer.
SELECT q.id, o.chat_id, o.telegram_message_id
FROM telegram_outbox o JOIN question q ON o.id='qp:' || q.id
JOIN telegram_outbox hide ON hide.id='qclear:' || o.id AND hide.state='sent'
WHERE q.state='open' AND q.class IN ('owner_action', 'owner_decision') AND q.tombstoned_at IS NULL AND o.state='sent' AND o.telegram_message_id IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM telegram_outbox repair WHERE repair.id='qrepair:' || q.id)
ORDER BY q.seq;

-- name: TelegramQuestionMessage :one
-- The question a Fleet message in a chat asks (a Telegram reply to it answers the question).
-- The IDs distinguish room cards, /needs replies, private cards and reminders.
SELECT split_part(card.id, ':', 2)::text AS question_id, card.id,
  coalesce(edit.version, card.payload->>'questionVersion', '')::text AS question_version,
  card.created_at,
  (sqlc.arg(quoted_edit_at)::bigint > 0 AND edit.version IS NULL
    AND (coalesce(card.payload ? 'questionVersion', false) OR edit.matched))::boolean AS edit_unverified
FROM telegram_outbox card
CROSS JOIN LATERAL (
  SELECT CASE WHEN min(revision) = max(revision) THEN nullif(min(revision), '') END AS version,
    count(*) > 0 AS matched
  FROM (
    SELECT coalesce(e.payload->>'questionVersion', '') AS revision
    FROM telegram_outbox e
    WHERE sqlc.arg(quoted_edit_at)::bigint > 0
      AND e.chat_id=card.chat_id AND e.telegram_message_id=card.telegram_message_id AND e.edit_message_id=card.telegram_message_id
      AND e.state='sent' AND e.kind='edit' AND e.id ~ '^(qcopy|qrem|qrepair|qmedia|qframe|qlog|qend):'
      AND CASE WHEN starts_with(e.id, 'qend:qn:') THEN split_part(e.id, ':', 3) ELSE split_part(e.id, ':', 2) END=split_part(card.id, ':', 2)
      AND e.payload->>'providerEditAt'=sqlc.arg(quoted_edit_at)::bigint::text
  ) versions
) edit
WHERE card.chat_id=sqlc.arg(chat_id)::bigint AND card.telegram_message_id=sqlc.narg(telegram_message_id)::bigint AND card.state='sent'
  AND card.id ~ '^(q|qn|qp|qr):' LIMIT 1;

-- name: TelegramQuestionGet :one
SELECT q.id, q.kind::text AS kind, q.state::text AS state, q.class, q.text, q.options, q.data, q.session_id, q.project_id, q.updated_at,
  q.code, q.task_id, t.code AS task_code, coalesce(t.expected_outcome, '')::text AS task_outcome,
  coalesce(q.project_id, t.project_id, s.project_id, '')::text AS project_context
FROM question q
LEFT JOIN task t ON t.id=q.task_id AND t.tombstoned_at IS NULL
LEFT JOIN session s ON s.id=q.session_id AND s.tombstoned_at IS NULL
WHERE q.id = $1;

-- name: TelegramTaskByRef :one
-- A task by its code (FLT-12) or id, for /status and the milestone pass.
SELECT id, code, title, state::text AS state, wait_reason, project_id FROM task WHERE id = $1 OR code = upper($1) LIMIT 1;

-- name: TelegramOpenQuestions :many
-- Open questions of a group room's work items, or (private) of the work items the person opened (their private
-- chat's current conversation included), oldest first (/needs).
SELECT q.id, q.kind::text AS kind, q.text, q.session_id FROM question q
WHERE q.state = 'open' AND question_subject_live(q.id, q.task_id, q.data) AND q.class IN ('owner_action', 'owner_decision') AND NOT (q.data ?| ARRAY['deliveryAuthority','taskFailureTriage'])
  AND coalesce(q.addressed_to, '') NOT LIKE 'bot:%'
  AND task_recovery_question_cause(q.kind::text, q.asked_by, q.data) IS NULL
  AND q.session_id IN (
  SELECT w.session_id FROM telegram_work w WHERE w.closed_at IS NULL
    AND ((NOT @private::boolean AND w.room_id = @room_id) OR (@private::boolean AND w.created_by = @email)))
ORDER BY q.asked_at LIMIT 10;

-- name: TelegramOverlaps :many
-- Other conversations running on one of these tasks now: a work item's room hears of them once (FLT-36).
SELECT DISTINCT ON (e.session_id) e.session_id::text AS session_id, coalesce(s.title, '')::text AS title, coalesce(e.host_id, '')::text AS host_id,
  e.task_id::text AS task_id
FROM execution e JOIN session s ON s.id = e.session_id
WHERE e.task_id = ANY(@task_ids::text[]) AND e.session_id <> @session_id AND e.state IN ('preparing', 'running', 'waiting')
  AND s.archived_at IS NULL
  -- The work item's own workers are no overlap: sessions it started, directly or one level down.
  AND coalesce(s.created_by_session_id, '') <> @session_id::text
  AND coalesce(s.created_by_session_id, '') NOT IN (SELECT c.id FROM session c WHERE c.created_by_session_id = @session_id::text)
  AND NOT EXISTS (SELECT 1 FROM session w WHERE w.id = @session_id::text AND w.created_by_session_id = e.session_id)
ORDER BY e.session_id, e.seq DESC LIMIT 5;

-- name: TelegramWorkJoin :execrows
-- A work item moves to another conversation (join): later messages go there.
UPDATE telegram_work SET session_id = @session_id, last_at = clock_timestamp() WHERE id = @id AND closed_at IS NULL;

-- name: TelegramDeliveryHealth :one
-- The outbox in the last day: sends refused or of unknown outcome, and the newest refusal (telegram_status.delivery).
SELECT count(*) FILTER (WHERE state = 'sent')::bigint AS sent, count(*) FILTER (WHERE state = 'failed')::bigint AS failed,
  count(*) FILTER (WHERE state = 'unknown')::bigint AS unknown,
  coalesce((SELECT o.error FROM telegram_outbox o WHERE o.state = 'failed' AND o.error <> 'no status message' ORDER BY o.sent_at DESC LIMIT 1), '')::text AS last_error,
  (SELECT max(o.sent_at) FROM telegram_outbox o WHERE o.state = 'sent')::timestamptz AS last_sent_at
FROM telegram_outbox WHERE created_at > clock_timestamp() - interval '1 day';

-- name: TelegramIntakeHealth :one
-- The intake in the last day: updates routed, from unknown senders, and failed deliveries.
SELECT count(*)::bigint AS updates, count(*) FILTER (WHERE outcome = 'unknown-sender')::bigint AS strangers,
  count(*) FILTER (WHERE outcome = 'failed')::bigint AS failed, max(received_at)::timestamptz AS last_at
FROM telegram_update WHERE received_at > clock_timestamp() - interval '1 day';

-- name: TelegramSessionTitle :one
-- A conversation's own short title (set as it works); a work item shows it once there is one.
SELECT coalesce(title, '')::text FROM session WHERE id = $1;

-- name: TelegramNeedsAll :many
-- Every open question, newest first, for a person's /needs in a private chat (filtered by their projects in Go).
SELECT id, kind::text AS kind, text, session_id, addressed_to, coalesce(project_id, '')::text AS project_id FROM question
WHERE state = 'open' AND question_subject_live(id, task_id, data) AND class IN ('owner_action', 'owner_decision') AND NOT (data ? 'taskFailureTriage') AND (@include_delivery_authority::boolean OR NOT (data ? 'deliveryAuthority'))
  AND coalesce(addressed_to, '') NOT LIKE 'bot:%'
  AND task_recovery_question_cause(kind::text, asked_by, data) IS NULL
  AND NOT EXISTS (SELECT 1 FROM telegram_outbox o WHERE o.id='qp:' || question.id)
ORDER BY asked_at DESC LIMIT 100;

-- name: TelegramAuthorRecentWork :one
-- The work item the author's last routed message in this room went to, within the window: a follow-up of theirs
-- goes there without a model (owner-tester F19). Per author, so two people's threads never mix (pilotq L14).
SELECT u.work_id::text AS work_id, u.received_at FROM telegram_update u JOIN telegram_work w ON w.id = u.work_id
WHERE u.chat_id = @chat_id AND u.from_id = @from_id AND u.outcome IN ('delivered', 'status') AND w.room_id = @room_id
  AND w.closed_at IS NULL AND u.received_at > @since::timestamptz AND u.id <> @id
ORDER BY u.update_id DESC LIMIT 1;

-- name: TelegramWorkLastReply :one
-- The newest answer Fleet sent for a work item, for the conductor's context.
SELECT text, created_at FROM telegram_outbox WHERE work_id = $1 AND id LIKE 'reply:%' ORDER BY created_at DESC LIMIT 1;

-- name: TelegramHistoryPut :exec
-- One imported message of a room (telegram_history_import); a repeat of the same message replaces it.
INSERT INTO telegram_history (id, room_id, message_id, at, author, text) VALUES (@id, @room_id, @message_id, @at, @author, @text)
ON CONFLICT (id) DO UPDATE SET at = EXCLUDED.at, author = EXCLUDED.author, text = EXCLUDED.text;

-- name: TelegramRoomHistory :many
-- A room's newest messages, newest first: imported history, people's delivered messages (the journal, except the one
-- being routed) and Fleet's sent replies. The context a new work item of a group room starts with (telegram_history).
SELECT h.at AS at, h.author AS author, h.text AS text, 'import'::text AS source FROM telegram_history h WHERE h.room_id = @room_id
  -- An export may also hold messages Fleet saw live: those come from the journal and the outbox, once.
  AND NOT EXISTS (SELECT 1 FROM telegram_update u2 WHERE u2.chat_id = @chat_id AND u2.message_id = h.message_id)
  AND NOT EXISTS (SELECT 1 FROM telegram_outbox o2 WHERE o2.chat_id = @chat_id AND o2.telegram_message_id = h.message_id)
UNION ALL
SELECT u.received_at, coalesce(nullif(trim(coalesce(u.payload->'message'->'from'->>'first_name', '') || ' ' ||
    coalesce(u.payload->'message'->'from'->>'last_name', '')), ''), 'someone'),
  coalesce(album.text, nullif(u.payload->'message'->>'text', ''), u.payload->'message'->>'caption', ''), 'person'
FROM telegram_update u
LEFT JOIN LATERAL (
  SELECT string_agg(nullif(coalesce(nullif(m.payload->'message'->>'text', ''), m.payload->'message'->>'caption'), ''),
                    E'\n\n' ORDER BY m.update_id) AS text
  FROM telegram_update m
  WHERE m.album_leader = u.album_leader AND u.album_leader = u.id
    AND m.outcome IN ('delivered', 'album-member')
) album ON true
WHERE u.chat_id = @chat_id AND u.outcome = 'delivered' AND u.id <> @except_id
  AND (CASE WHEN (u.payload->'message'->>'is_topic_message')::boolean THEN (u.payload->'message'->>'message_thread_id')::bigint ELSE 0 END) = @thread_id::bigint
UNION ALL
SELECT o.sent_at, 'Fleet', o.text, 'fleet' FROM telegram_outbox o
WHERE o.chat_id = @chat_id AND o.thread_id = @thread_id::bigint AND o.state = 'sent' AND o.kind = 'text' AND o.id LIKE 'reply:%' AND o.sent_at IS NOT NULL
ORDER BY 1 DESC LIMIT @lim;

-- name: TelegramRetryStallCard :one
-- Only a confirmed failure can be sent again. A possible delivery stays unknown.
UPDATE telegram_outbox SET state = 'pending'
WHERE id = @id AND state = 'failed' AND chat_id = @chat_id AND telegram_message_id IS NULL
 AND sent_at < clock_timestamp() - interval '5 minutes'
RETURNING id;

-- name: TelegramPollBinding :one
-- Only a sole active key can prove which bot will receive the next menu call.
SELECT count(*) > 0 AS ready,
       coalesce(string_agg(k.id, ',' ORDER BY k.id), '')::text AS key_set,
       CASE WHEN count(*) = 1 THEN coalesce(min(k.fingerprint), '') ELSE '' END::text AS fingerprint
FROM connection_key k JOIN api_connection c ON c.id = 'connection:' || k.connection_id
WHERE k.connection_id = 'telegram' AND k.state = 'active' AND c.payload->>'intake' = 'all';

-- name: TelegramMenuGroupKnown :one
SELECT EXISTS (SELECT 1 FROM telegram_room WHERE chat_id = $1 AND kind IN ('group', 'supergroup'));

-- name: TelegramMenuMissingList :many
SELECT * FROM telegram_menu_missing WHERE bot_id = $1;

-- name: TelegramMenuMissingRecord :exec
INSERT INTO telegram_menu_missing(bot_id, chat_id, linked_at, rejected_at)
VALUES (@bot_id, @chat_id, sqlc.narg(linked_at), @rejected_at)
ON CONFLICT (bot_id, chat_id) DO UPDATE SET
  confirmed = telegram_menu_missing.linked_at IS NOT DISTINCT FROM EXCLUDED.linked_at,
  linked_at = EXCLUDED.linked_at,
  rejected_at = EXCLUDED.rejected_at
WHERE telegram_menu_missing.rejected_at < EXCLUDED.rejected_at;

-- name: TelegramMenuMissingClear :execrows
DELETE FROM telegram_menu_missing WHERE bot_id = @bot_id AND chat_id = @chat_id
  AND rejected_at < @before_at;

-- name: TelegramMenuMissingRecover :execrows
DELETE FROM telegram_menu_missing m WHERE m.bot_id = $1 AND EXISTS (
  SELECT 1 FROM telegram_update u
  WHERE u.menu_bot_id = m.bot_id AND u.chat_id = m.chat_id
    AND u.menu_evidence_before > m.rejected_at AND u.received_at > m.rejected_at
);

-- name: TelegramQuestionSubjectLive :one
-- Whether a queued question card's task and problem are still live (question_subject_live, the Questions list predicate).
SELECT coalesce((SELECT question_subject_live(q.id, q.task_id, q.data) FROM question q WHERE q.id = $1), true)::boolean AS live;
