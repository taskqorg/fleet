-- T-FLT-682. The retained agent tool receipts identify these choices. Fence each
-- change on the reviewed row, and leave newly active work for operator follow-up.
WITH reviewed(code, account, updated_at) AS (
  VALUES
    ('C-FLT-1445', 'fleet-secondary', '2026-11-30T15:38:26.013502Z'::timestamptz),
    ('C-FLT-1460', 'fleet-codex-pds', '2026-11-30T09:21:25.474554Z'::timestamptz),
    ('C-FLT-1462', 'fleet-codex-pds', '2026-12-01T11:56:05.346957Z'::timestamptz),
    ('C-FLT-2041', '5c3767cc-4f32-498c-80f3-2cc15381d96f', '2026-12-03T11:37:44.193177Z'::timestamptz),
    ('C-FLT-2408', '5c3767cc-4f32-498c-80f3-2cc15381d96f', '2026-12-07T08:55:23.532979Z'::timestamptz)
), cleared AS (
  UPDATE session s SET payload = s.payload - 'account', updated_at = now()
  FROM reviewed r
  WHERE s.code = r.code AND s.project_id = 'fleet' AND s.task_id IS NOT NULL
    AND s.archived_at IS NULL AND s.tombstoned_at IS NULL
    AND s.updated_at = r.updated_at AND s.payload->>'account' = r.account
    AND NOT EXISTS (
      SELECT 1 FROM execution e
      WHERE e.session_id = s.id AND e.state IN ('preparing', 'running', 'waiting')
    )
  RETURNING s.id, s.code, s.project_id, r.account
)
INSERT INTO audit_log (id, target, field, previous, value, actor, project_id, payload)
SELECT 'T-FLT-682:' || code, 'session:' || id, 'account', to_jsonb(account), 'null'::jsonb,
       'migration', project_id, jsonb_build_object('sessionCode', code)
FROM cleared;
