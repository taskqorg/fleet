-- Promote the owner's 2026-12-09 Antigravity preference. Move its journal
-- target for the current setting so its receipt still supports expiry and undo.
-- The preference was restored with the same end time later on 2026-12-09.
WITH moved AS (
    UPDATE audit_log a
    SET target = 'installation:balance', holder = NULL
    FROM person_setting s, audit_log original
    WHERE original.id = 'dacb080f-cb93-4c9b-91dd-d939ef2ee97e'
      AND a.target = original.target AND a.field = original.field
      AND a.target = 'person:site-agents'
      AND a.field = 'harnessPreferences.antigravity'
      AND a.value->'value' = original.value->'value'
      AND a.value->'until' = original.value->'until'
      AND s.id = 'person-setting:site-agents'
      AND s.tombstoned_at IS NULL
      AND s.payload #> '{harnessPreferences,antigravity}' = a.value
      AND NOT EXISTS (
          SELECT 1 FROM audit_log newer
          WHERE newer.target = a.target AND newer.field = a.field AND newer.seq > a.seq
      )
    RETURNING a.value
), installed AS (
    INSERT INTO person_setting (id, payload)
    SELECT 'person-setting:__installation__',
        jsonb_build_object('harnessPreferences', jsonb_build_object('antigravity', value))
    FROM moved
    RETURNING id
)
UPDATE person_setting
SET payload = payload #- '{harnessPreferences,antigravity}', updated_at = now()
WHERE id = 'person-setting:site-agents' AND EXISTS (SELECT 1 FROM installed);
