-- The stored block counts of events (thread_block_indexes.go), read by ThreadTotal (queries/threads.sql), which writes
-- the count expression the same way: the planner matches the index by it. It holds the row-security columns too, so a
-- count of one-block events reads the index alone. An interrupted concurrent build leaves an invalid index: drop it.
-- execution.ended holds no blocks and is left out, so these indexes evaluate the count only on rows that
-- event_thread_rows already does: they refuse no write that was accepted before.
DROP INDEX CONCURRENTLY IF EXISTS event_blocks_one;
CREATE INDEX CONCURRENTLY event_blocks_one ON event(execution_id) INCLUDE (project_id, session_id, tombstoned_at)
 WHERE NOT delta AND type IS DISTINCT FROM 'execution.ended' AND jsonb_array_length(coalesce(payload->'data'->'fleetNormalized'->'blocks','[]'::jsonb)) = 1;
