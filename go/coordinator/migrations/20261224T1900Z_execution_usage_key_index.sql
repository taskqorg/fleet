-- A job's calls are found by its key at every read of the job, and the unread jobs hourly (queries/connections.sql ConnJobCall,
-- ConnJobsUnread): without an index each lookup reads every tool call.
CREATE INDEX execution_usage_key ON execution ((data->>'usageKey')) WHERE kind = 'tool_run' AND data ? 'usageKey';
