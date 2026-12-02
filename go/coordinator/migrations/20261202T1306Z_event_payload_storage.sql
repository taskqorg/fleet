-- Additive metadata; the coordinator compacts existing rows outside the migration transaction.
ALTER TABLE event ADD COLUMN payload_refs jsonb,
 ADD COLUMN archive_store text, ADD COLUMN archive_sha256 text,
 ADD COLUMN frame_digest text;
ALTER TABLE command ADD COLUMN payload_refs jsonb;

CREATE TABLE payload_content (
 scope text NOT NULL,
 skill_id text NOT NULL,
 content_sha256 text NOT NULL,
 content jsonb NOT NULL,
 PRIMARY KEY (scope, skill_id, content_sha256)
);

-- Keep the unprocessed queue ordered by the existing row cursor.
CREATE INDEX event_payload_pending ON event((type IN ('thread.started', 'preparation')), seq)
 WHERE NOT delta AND frame_digest IS NULL
 AND type IN ('item.completed', 'limit_reading', 'usage.observation', 'thread.started', 'preparation');
CREATE INDEX command_payload_pending ON command(seq)
 WHERE kind IN ('start', 'resume', 'steer') AND status IN ('completed', 'failed', 'stopped') AND payload_refs IS NULL;
CREATE INDEX event_payload_archive_used ON event(archive_store, archive_sha256) WHERE archive_sha256 IS NOT NULL;

ALTER TABLE payload_content ENABLE ROW LEVEL SECURITY;
ALTER TABLE payload_content FORCE ROW LEVEL SECURITY;

CREATE TABLE usage_observation_hour (
 execution_id text NOT NULL REFERENCES execution(id) ON DELETE CASCADE,
 hour timestamptz NOT NULL,
 input_tokens bigint,
 output_tokens bigint,
 cache_read_tokens bigint,
 cache_write_tokens bigint,
 reasoning_tokens bigint,
 PRIMARY KEY (execution_id, hour)
);

CREATE TABLE limit_reading_hour (
 execution_id text NOT NULL REFERENCES execution(id) ON DELETE CASCADE,
 hour timestamptz NOT NULL,
 period text NOT NULL,
 event_id text NOT NULL REFERENCES event(id) ON DELETE CASCADE,
 event_seq bigint NOT NULL,
 updated_at timestamptz NOT NULL,
 reading jsonb NOT NULL,
 PRIMARY KEY (execution_id, hour, period)
);
CREATE INDEX limit_reading_hour_at ON limit_reading_hour(updated_at);
