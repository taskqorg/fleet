-- The executor journal (SQLite). Each "-- version N" section runs once, in order, and sets PRAGMA user_version to N.
-- Add a change as a new section at the end; never edit an applied one. Sections run inside one transaction, so
-- statements SQLite refuses there (VACUUM, PRAGMA journal_mode) do not belong here.

-- version 1
CREATE TABLE IF NOT EXISTS commands(id TEXT PRIMARY KEY,body TEXT NOT NULL,terminal INTEGER DEFAULT 0);
CREATE TABLE IF NOT EXISTS sessions(id TEXT PRIMARY KEY,native TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS delegation_requests(id TEXT PRIMARY KEY,body TEXT NOT NULL,response TEXT);
CREATE TABLE IF NOT EXISTS outbox(route TEXT NOT NULL,body TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS outbox_failed(route TEXT NOT NULL,body TEXT NOT NULL,status INTEGER NOT NULL,reason TEXT NOT NULL,failed_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS transfers(id TEXT PRIMARY KEY,kind TEXT NOT NULL,body TEXT NOT NULL,state TEXT NOT NULL DEFAULT 'queued',response TEXT,attempts INTEGER NOT NULL DEFAULT 0,next_at INTEGER NOT NULL DEFAULT 0,created_at INTEGER NOT NULL);

-- version 2
-- Process ownership survives an executor crash: a launch row is written before spawn, owned rows (pid with its start-time
-- identity) as processes are observed; both go when the run is reaped. A restart kills what survives before polling.
CREATE TABLE launches(execution TEXT PRIMARY KEY,command TEXT NOT NULL,session TEXT NOT NULL,grp INTEGER NOT NULL DEFAULT 0);
CREATE TABLE owned(execution TEXT NOT NULL,pid INTEGER NOT NULL,identity TEXT NOT NULL,PRIMARY KEY(execution,pid));

-- version 3
-- Additional local MCP guardians are execution-owned incarnation identities, not bare reusable PGIDs.
ALTER TABLE launches ADD COLUMN mcp_fenced INTEGER NOT NULL DEFAULT 0;
ALTER TABLE launches ADD COLUMN mcp_dir TEXT;
CREATE TABLE mcp_groups(execution TEXT NOT NULL,pid INTEGER NOT NULL,identity TEXT NOT NULL,PRIMARY KEY(execution,pid));

-- version 4
-- Detached run workers stream progress via events.jsonl; worker_seq commits the last applied worker event monotonically.
ALTER TABLE launches ADD COLUMN worker_seq INTEGER NOT NULL DEFAULT 0;

-- version 5
-- Tool delivery timing. NULL means the row predates observation or is not a tool request.
ALTER TABLE outbox ADD COLUMN tool_queued_at INTEGER;
ALTER TABLE outbox ADD COLUMN tool_queued_behind INTEGER;

-- version 6
-- Keep the queued output names and collection outcome across a restart between staging removal and the terminal receipt.
ALTER TABLE launches ADD COLUMN script_outputs TEXT;
-- The sweep must keep personal staging whose outputs were not fully queued or whose exit is unconfirmed.
ALTER TABLE commands ADD COLUMN script_staging_held INTEGER NOT NULL DEFAULT 0;

-- version 7
-- Keep frequent transfer and heartbeat reads off the retained terminal rows.
CREATE INDEX transfers_open_by_created ON transfers(created_at) WHERE state IN ('queued','running');
CREATE INDEX commands_open ON commands(terminal) WHERE terminal=0;

-- version 8
-- Rows from an earlier release have only a lower bound on their age, measured since migration.
ALTER TABLE outbox ADD COLUMN enqueued_at INTEGER;
ALTER TABLE outbox ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE outbox ADD COLUMN last_error TEXT;
UPDATE outbox SET enqueued_at=CAST(unixepoch('subsec')*1000 AS INTEGER);
CREATE TRIGGER outbox_enqueued AFTER INSERT ON outbox WHEN new.enqueued_at IS NULL BEGIN
  UPDATE outbox SET enqueued_at=CAST(unixepoch('subsec')*1000 AS INTEGER) WHERE rowid=new.rowid;
END;

-- version 9
-- Persist quota stops with worker checkpoints. A restarted executor must
-- defer quota-spending sandbox prompts through the recorded reset.
CREATE TABLE antigravity_quota(binding TEXT PRIMARY KEY, resets_at INTEGER NOT NULL);

-- version 10
-- Older journals know only the latest failure, so carry forward that one timeout.
ALTER TABLE outbox ADD COLUMN timeout_streak INTEGER NOT NULL DEFAULT 0;
ALTER TABLE outbox ADD COLUMN last_individual_retry TEXT NOT NULL DEFAULT '';
UPDATE outbox SET timeout_streak=1 WHERE last_error='delivery timed out';

-- version 11
-- Exact project readiness waits survive executor replacement without a new host wire field.
ALTER TABLE commands ADD COLUMN readiness_deadline_ms INTEGER;
CREATE INDEX commands_readiness_pending ON commands(readiness_deadline_ms) WHERE readiness_deadline_ms IS NOT NULL;

-- version 12
-- An outbox row ID is never used again: a late answer to a removed row can never touch a newer one. Queued rows keep
-- their IDs, so their delivery order stays.
CREATE TABLE outbox_ids(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  route TEXT NOT NULL,
  body TEXT NOT NULL,
  tool_queued_at INTEGER,
  tool_queued_behind INTEGER,
  enqueued_at INTEGER,
  attempts INTEGER NOT NULL DEFAULT 0,
  last_error TEXT,
  timeout_streak INTEGER NOT NULL DEFAULT 0,
  last_individual_retry TEXT NOT NULL DEFAULT ''
);
INSERT INTO outbox_ids(id,route,body,tool_queued_at,tool_queued_behind,enqueued_at,attempts,last_error,timeout_streak,last_individual_retry)
  SELECT rowid,route,body,tool_queued_at,tool_queued_behind,enqueued_at,attempts,last_error,timeout_streak,last_individual_retry FROM outbox;
DROP TABLE outbox;
ALTER TABLE outbox_ids RENAME TO outbox;
CREATE TRIGGER outbox_enqueued AFTER INSERT ON outbox WHEN new.enqueued_at IS NULL BEGIN
  UPDATE outbox SET enqueued_at=CAST(unixepoch('subsec')*1000 AS INTEGER) WHERE rowid=new.rowid;
END;

-- version 13
-- finish_clean: the run of this launching command ended with nothing unconfirmed, so a later stop of it is stopped.
-- stop_delivered: the worker got this stop, so its exit settles it and a restarted executor does not send it again.
-- Earlier rows read 0: not confirmed, not delivered.
ALTER TABLE commands ADD COLUMN finish_clean INTEGER NOT NULL DEFAULT 0;
ALTER TABLE commands ADD COLUMN stop_delivered INTEGER NOT NULL DEFAULT 0;

-- version 14
-- Host diagnosis reads recent failures in creation order, including on journals with many successful transfers.
CREATE INDEX transfers_failed_by_created ON transfers(created_at DESC) WHERE state='failed';

-- version 15
-- The sweep needs both the complete session history and the much smaller set of commands that can hold a directory.
CREATE INDEX commands_by_session ON commands(coalesce(nullif(json_extract(body,'$.sessionId'),''),json_extract(body,'$.executionId')));
CREATE INDEX commands_cleanup_hold ON commands(coalesce(nullif(json_extract(body,'$.sessionId'),''),json_extract(body,'$.executionId')))
  WHERE terminal=0 OR script_staging_held=1;
CREATE INDEX launches_by_session ON launches(session);
CREATE INDEX uploads_by_execution ON transfers(json_extract(body,'$.executionId')) WHERE kind='upload';

-- version 16
-- The original command-owned repository and exact ref tip outlive a resumed worktree.
CREATE TABLE dehydrated_workspaces (
  session TEXT NOT NULL,
  workspace TEXT NOT NULL,
  repo TEXT NOT NULL,
  snapshot TEXT NOT NULL,
  PRIMARY KEY(session, workspace)
);

-- version 17
-- This file must be shared by the trusted admission executors of one physical
-- host. Keep released and refused tickets as fences against delayed prepares.
CREATE TABLE heavy_command_reservation (
  request_id TEXT NOT NULL,
  generation INTEGER NOT NULL,
  round INTEGER NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('prepared','start-intent','released','refused')),
  scope TEXT,
  start_intent_at INTEGER,
  pid INTEGER,
  process_identity TEXT,
  demand TEXT,
  answer TEXT,
  changed_at INTEGER NOT NULL,
  PRIMARY KEY (request_id, generation, round)
);
CREATE INDEX heavy_command_live ON heavy_command_reservation(state)
  WHERE state IN ('prepared', 'start-intent');

-- version 18
ALTER TABLE heavy_command_reservation ADD COLUMN closing_at INTEGER;
