ALTER TABLE trigger ADD COLUMN IF NOT EXISTS scheduled_fires timestamptz[] NOT NULL DEFAULT '{}';
