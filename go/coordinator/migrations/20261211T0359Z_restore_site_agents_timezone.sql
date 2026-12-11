-- T-FLT-845. Restore the shared site-agents identity's timezone to its pre-auto-save
-- value (unset / empty, as shown by audit_log prior to 2026-11-25T14:10:07Z) when it
-- holds one of the browser-auto-saved values ('Asia/Bangkok' or 'UTC').
WITH prev AS (
  SELECT id, payload->>'timezone' AS prev_tz
  FROM person_setting
  WHERE id = 'person-setting:site-agents'
    AND tombstoned_at IS NULL
    AND payload->>'timezone' IN ('Asia/Bangkok', 'UTC')
), restored AS (
  UPDATE person_setting ps
  SET payload = ps.payload - 'timezone',
      updated_at = now()
  FROM prev
  WHERE ps.id = prev.id
  RETURNING prev.prev_tz
)
INSERT INTO audit_log (id, target, field, previous, value, actor, holder, payload)
SELECT 'T-FLT-845:site-agents:timezone', 'person:site-agents', 'timezone',
       to_jsonb(prev_tz), '""'::jsonb, 'migration', 'site-agents', '{}'::jsonb
FROM restored
ON CONFLICT (id) DO NOTHING;
