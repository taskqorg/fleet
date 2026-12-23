-- The stored block counts of events (thread_block_indexes.go), read by ThreadTotal (threads.sql). Built outside the
-- migrations: a plain build over every event outlasts the migration statement timeout and blocks event writes.

-- name: ThreadBlockIndexLock :one
SELECT pg_try_advisory_lock(hashtext('fleet.thread_block_indexes'))::boolean AS locked;

-- name: ThreadBlockIndexValid :one
-- Whether the index is built; an interrupted concurrent build leaves it present and not valid.
SELECT coalesce((SELECT i.indisvalid FROM pg_catalog.pg_index i WHERE i.indexrelid = pg_catalog.to_regclass(@name::text)), false)::boolean AS valid;

-- name: ThreadBlockIndexTimeouts :exec
SELECT set_config('statement_timeout', '0', false), set_config('lock_timeout', '0', false);
