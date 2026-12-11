-- Move only the Antigravity preference named in the 2026-12-09 owner decision.
-- The same preference was reapplied after the named change. Move the current
-- matching value, preserving its expiry, fallback and setter.
WITH source AS (
 SELECT p.id, a.value, a.actor, a.on_behalf_of, a.holder, a.id AS change_id
 FROM person_setting p
 JOIN audit_log named ON named.id = 'dacb080f-cb93-4c9b-91dd-d939ef2ee97e'
 JOIN LATERAL (
  SELECT id, value, actor, on_behalf_of, holder
  FROM audit_log
  WHERE target = named.target AND field = named.field AND seq >= named.seq
  ORDER BY seq DESC LIMIT 1
 ) a ON true
 WHERE p.id = 'person-setting:site-agents' AND p.tombstoned_at IS NULL
   AND named.target = 'person:site-agents' AND named.field = 'harnessPreferences.antigravity'
   AND p.payload #> '{harnessPreferences,antigravity}' = a.value
   AND a.value->>'value' = named.value->>'value' AND a.value->>'until' = named.value->>'until'
), installed AS (
 INSERT INTO person_setting(id, email, payload)
 SELECT 'person-setting:__installation__', NULL,
        jsonb_build_object('harnessPreferences', jsonb_build_object('antigravity', value))
 FROM source
 ON CONFLICT (id) DO NOTHING
 RETURNING id
), moved AS (
 UPDATE person_setting p
 SET payload = p.payload #- '{harnessPreferences,antigravity}', updated_at = now()
 FROM source s CROSS JOIN installed
 WHERE p.id = s.id
 RETURNING s.value, s.actor, s.on_behalf_of, s.holder, s.change_id
)
INSERT INTO audit_log (id, target, field, previous, value, actor, on_behalf_of, holder, payload)
SELECT gen_random_uuid()::text, 'installation:balancing', 'harnessPreferences.antigravity',
       NULL, value, actor, on_behalf_of, NULL,
       jsonb_build_object('reason', 'Moved to installation preferences', 'sourceChange', change_id)
FROM moved
UNION ALL
SELECT gen_random_uuid()::text, 'person:site-agents', 'harnessPreferences.antigravity',
       value, NULL, 'fleet', NULL, holder,
       jsonb_build_object('reason', 'Moved to installation preferences', 'sourceChange', change_id)
FROM moved;

-- Scoped Balancing views need the installation event to refresh. The journal
-- and other projects' or people's events keep their existing visibility.
DROP POLICY IF EXISTS installation_balance_change ON change;
CREATE POLICY installation_balance_change ON change FOR SELECT
 USING (kind = 'setting-change' AND setting_target = 'installation:balancing');
