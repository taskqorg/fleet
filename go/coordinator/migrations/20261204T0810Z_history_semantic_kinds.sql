ALTER TABLE activity DROP CONSTRAINT activity_kind_check,
 ADD CONSTRAINT activity_kind_check CHECK (kind IN ('run', 'task', 'question', 'lab', 'settings', 'access', 'delivery', 'release'));

DELETE FROM activity WHERE kind = 'run' AND verb = 'started';

-- Apply the semantic allowlist at the time of this migration to the old audit projection.
-- Audit rows remain available in audit_log.
WITH audit_entries AS (
 SELECT seq, subject AS target, split_part(subject, ':', 1) AS namespace, detail->>'field' AS field
 FROM activity WHERE kind IN ('settings', 'access')
), classified AS (
 SELECT seq, target, CASE
   WHEN target LIKE 'publishing:%' AND field IN ('publish_draft', 'mark_ready', 'record_code_review', 'request_merge', 'cancel_merge_request') THEN 'delivery'
   WHEN target LIKE 'host:%' AND field = 'release' THEN 'release'
   WHEN target = 'people' OR namespace IN ('person', 'access-grant', 'access-server', 'service-grant', 'telegram-person', 'connection-key')
     OR (namespace = 'project-app' AND field IN ('state', 'key')) OR (namespace = 'account' AND field = 'holder') THEN 'access'
   WHEN namespace IN ('definition', 'project', 'trigger', 'connection', 'budget', 'deleted-account', 'deleted-connection', 'apps-edge')
     OR (namespace = 'project-app' AND field = 'settings')
     OR (namespace = 'host' AND field IN ('intake', 'paused', 'autoUpdate', 'harnesses', 'maxConcurrent', 'state'))
     OR (namespace = 'bot' AND field IN ('settingsRevision', 'paused', 'identity', 'avatar'))
     OR (namespace = 'account' AND field IN ('intake', 'plan', 'comment', 'switchPct', 'planWeight', 'lowPct', 'take', 'preference'))
     OR (namespace = 'telegram-room' AND field = 'projectHint') THEN 'settings'
  END AS kind FROM audit_entries
), reclassified AS (
 UPDATE activity a SET kind = c.kind,
  host_id = CASE WHEN c.kind = 'release' THEN substr(c.target, length('host:') + 1) ELSE a.host_id END
 FROM classified c WHERE a.seq = c.seq AND a.kind <> c.kind
)
DELETE FROM activity a USING classified c WHERE a.seq = c.seq AND c.kind IS NULL;

-- The original feed backfill copied the execution's task without checking its session.
UPDATE activity a SET task_id = t.id, group_key = 'task:' || t.id,
 title = left(coalesce(t.code || ' ', '') || t.title, 300)
FROM execution e
LEFT JOIN session s ON s.id = e.session_id AND s.project_id IS NOT DISTINCT FROM e.project_id
JOIN task t ON t.id = coalesce(e.task_id, s.task_id) AND t.project_id IS NOT DISTINCT FROM e.project_id
WHERE a.kind = 'run' AND a.task_id IS NULL AND e.id = substr(a.subject, length('execution:') + 1)
  AND a.project_id IS NOT DISTINCT FROM e.project_id;
