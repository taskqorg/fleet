-- Install the lookup and its write-through triggers in the same migration.
LOCK TABLE session, execution IN SHARE ROW EXCLUSIVE MODE;

CREATE TABLE inventory_transcript_ref (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  native_id text NOT NULL,
  session_id text REFERENCES session(id) ON UPDATE CASCADE ON DELETE CASCADE,
  execution_id text REFERENCES execution(id) ON UPDATE CASCADE ON DELETE CASCADE,
  CHECK ((session_id IS NULL) <> (execution_id IS NULL))
);
REVOKE INSERT, UPDATE, DELETE ON inventory_transcript_ref FROM fleet_app;

INSERT INTO inventory_transcript_ref (session_id, native_id)
SELECT s.id, v.native_id
FROM session s
CROSS JOIN LATERAL (
  SELECT s.payload->>'nativeSessionId' AS native_id
  UNION SELECT s.payload->>'forkNativeSessionId'
  UNION SELECT n.value->>'nativeSessionId'
    FROM jsonb_each(CASE WHEN jsonb_typeof(s.payload->'nativeSessions') = 'object'
                         THEN s.payload->'nativeSessions' ELSE '{}'::jsonb END) n
) v
WHERE v.native_id IS NOT NULL;

-- Extract once, including for matching runs whose data may be TOASTed.
WITH captured AS MATERIALIZED (
  SELECT e.id, e.data->>'nativeSessionId' AS native_id FROM execution e
)
INSERT INTO inventory_transcript_ref (execution_id, native_id)
SELECT id, native_id FROM captured WHERE native_id IS NOT NULL;

-- The hash index supports exact equality even on long legacy IDs. The
-- partial indexes serve refreshes and foreign-key cascades.
CREATE INDEX inventory_transcript_native ON inventory_transcript_ref USING hash (native_id);
CREATE INDEX inventory_transcript_session ON inventory_transcript_ref (session_id) WHERE session_id IS NOT NULL;
CREATE INDEX inventory_transcript_execution ON inventory_transcript_ref (execution_id) WHERE execution_id IS NOT NULL;
