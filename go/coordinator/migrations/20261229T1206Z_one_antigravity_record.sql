-- One Antigravity subscription had two records (FLT-134 CLEAN, plan T-FLT-1685). The sign-in on pds18 stays as it is: the
-- host finds it by the name of its login entry, and only this table says which record the entry belongs to. The entry moves
-- to antigravity-current, conversations pinned to the old record follow, and only then the old record goes, with its
-- sign-in checks, inspections and last readings. Its runs keep their own account id and name. When a record, the entry or
-- the holder is not as expected, or a run or command of the old record is open, the first UPDATE matches nothing and the
-- later statements, which look for the moved entry, match nothing either.
SELECT migration_save_changes('managed_account');
SELECT migration_save_changes('session');
SELECT migration_save_changes('limit_reading_latest');
UPDATE managed_account k SET updated_at = now(),
  payload = jsonb_set(k.payload, '{bindings}', (k.payload->'bindings') || (old.payload->'bindings'))
FROM managed_account old
WHERE k.id = '1e6aa2e7-d0b5-42d5-8dd2-73e12172a0ab' AND k.name = 'antigravity-current'
  AND old.id = 'c934ce58-79e1-48f2-acbc-75757133a6e4' AND old.name = 'fleet-antigravity-pds'
  AND k.harness = 'antigravity' AND old.harness = 'antigravity' AND k.holder = old.holder
  AND k.tombstoned_at IS NULL AND old.tombstoned_at IS NULL
  AND jsonb_typeof(k.payload->'bindings') = 'array' AND NOT k.payload->'bindings' @> '[{"hostId": "pds18-native"}]'
  AND jsonb_array_length(old.payload->'bindings') = 1
  AND old.payload->'bindings' @> '[{"hostId": "pds18-native", "binding": "fleet-antigravity-pds", "readiness": "ready"}]'
  AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.state IN ('preparing', 'waiting', 'running')
    AND old.id IN (e.account_id, e.data #>> '{dispatch,account}', e.data #>> '{dispatch,lastAccount}'))
  AND NOT EXISTS (SELECT 1 FROM command c JOIN execution e ON e.id = c.execution_id
    WHERE c.status IN ('pending', 'accepted', 'started') AND old.id = e.account_id);
UPDATE session SET payload = jsonb_set(payload, '{account}', '"1e6aa2e7-d0b5-42d5-8dd2-73e12172a0ab"')
WHERE payload->>'account' IN ('c934ce58-79e1-48f2-acbc-75757133a6e4', 'fleet-antigravity-pds')
  AND EXISTS (SELECT 1 FROM managed_account k WHERE k.id = '1e6aa2e7-d0b5-42d5-8dd2-73e12172a0ab'
    AND k.payload->'bindings' @> '[{"hostId": "pds18-native", "binding": "fleet-antigravity-pds"}]');
DELETE FROM managed_account old USING managed_account k
WHERE old.id = 'c934ce58-79e1-48f2-acbc-75757133a6e4' AND k.id = '1e6aa2e7-d0b5-42d5-8dd2-73e12172a0ab'
  AND k.payload->'bindings' @> '[{"hostId": "pds18-native", "binding": "fleet-antigravity-pds"}]';
DELETE FROM limit_reading_latest WHERE account_id = 'c934ce58-79e1-48f2-acbc-75757133a6e4'
  AND NOT EXISTS (SELECT 1 FROM managed_account WHERE id = 'c934ce58-79e1-48f2-acbc-75757133a6e4');
