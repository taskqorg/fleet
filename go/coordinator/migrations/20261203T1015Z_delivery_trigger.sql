ALTER TABLE change ADD COLUMN delivery_watch_stage text;
ALTER TABLE trigger ADD COLUMN delivery_watch jsonb NOT NULL DEFAULT 'null';
ALTER TABLE trigger ADD COLUMN shadow boolean NOT NULL DEFAULT false;
