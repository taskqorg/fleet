ALTER TABLE bot_revision ADD COLUMN provenance jsonb;
ALTER TABLE bot_memory_revision ADD COLUMN provenance jsonb;

CREATE TABLE trigger_revision (
 trigger_id text NOT NULL REFERENCES trigger(id) ON DELETE CASCADE,
 revision integer NOT NULL CHECK (revision > 0),
 settings jsonb NOT NULL,
 provenance jsonb,
 PRIMARY KEY (trigger_id, revision)
);
