-- A bot's home and spare host, the line that says why it is not at home, and the subscription bindings that serve bots
-- only (FLT-119 item 6, docs/designs/fleet-lab.md R3.8).
ALTER TABLE bot_revision ADD COLUMN IF NOT EXISTS home_host text NOT NULL DEFAULT '',
 ADD COLUMN IF NOT EXISTS spare_host text NOT NULL DEFAULT '',
 ADD COLUMN IF NOT EXISTS spare_after_minutes integer NOT NULL DEFAULT 0;
ALTER TABLE bot ADD COLUMN IF NOT EXISTS host_line text NOT NULL DEFAULT '',
 ADD COLUMN IF NOT EXISTS host_blocked boolean NOT NULL DEFAULT false;

-- Every revision of the settings, since a queued turn reads the one it is pinned to. Every bot that exists keeps the host it can work on today as its spare: without one a bot whose home, the Fleet
-- server, has no login for its agent would stop. HAL0's home is named; it then never runs on another host than these two.
SELECT migration_save_changes('bot_revision');
UPDATE bot_revision SET spare_host = 'windows' WHERE spare_host = '';
UPDATE bot_revision r SET home_host = 'pds18-native' FROM bot b
 WHERE b.id = r.bot_id AND b.project_id = 'fleet' AND r.name = 'HAL0';

-- The owner's Claude login on the Fleet server is for bots only, before it exists.
SELECT migration_save_changes('managed_account');
UPDATE managed_account SET payload = jsonb_set(payload, '{botsOnlyHosts}', '["pds18-native"]'), updated_at = now()
 WHERE name = 'claude-owner' AND harness = 'claude' AND tombstoned_at IS NULL;
