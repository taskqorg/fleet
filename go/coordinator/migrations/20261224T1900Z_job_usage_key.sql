-- A job's calls are found by its key at every read of the job, and the unread jobs hourly (queries/connections.sql ConnJobCall,
-- ConnJobsUnread): without an index each lookup reads every tool call.
CREATE INDEX execution_usage_key ON execution ((data->>'usageKey')) WHERE kind = 'tool_run' AND data ? 'usageKey';
-- The charge of a job that an earlier pipeline read is on its own row, "<step>:job:0", which had no key: with it, a later read
-- of that job finds the charge and does not count it again.
SELECT migration_save_changes('execution');
UPDATE execution SET data = data || jsonb_build_object('usageKey', (data->>'connection') || ':' || (data->>'requestId'))
WHERE kind = 'tool_run' AND id LIKE '%:job:0' AND NOT data ? 'usageKey' AND data->>'connection' <> '' AND data->>'requestId' <> '';
