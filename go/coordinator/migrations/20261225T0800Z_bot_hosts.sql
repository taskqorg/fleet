-- A bot's home and spare host (FLT-119 item 6). Every bot that exists keeps windows, where it can work today, as its spare.
ALTER TABLE bot_revision ADD COLUMN IF NOT EXISTS home_host text NOT NULL DEFAULT '',
 ADD COLUMN IF NOT EXISTS spare_host text NOT NULL DEFAULT '';
SELECT migration_save_changes('bot_revision');
UPDATE bot_revision SET spare_host = 'windows' WHERE spare_host = '';
UPDATE bot_revision r SET home_host = 'pds18-native' FROM bot b
 WHERE b.id = r.bot_id AND b.project_id = 'fleet' AND r.name = 'HAL0';
