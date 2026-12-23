-- The few events with more than one block, read for their number (event_blocks_one.sql).
DROP INDEX CONCURRENTLY IF EXISTS event_blocks_many;
CREATE INDEX CONCURRENTLY event_blocks_many ON event(execution_id)
 WHERE NOT delta AND type IS DISTINCT FROM 'execution.ended' AND jsonb_array_length(coalesce(payload->'data'->'fleetNormalized'->'blocks','[]'::jsonb)) > 1;
