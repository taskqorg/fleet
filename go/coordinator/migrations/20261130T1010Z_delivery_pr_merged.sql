-- The agent work report (work_report.go) reads the pull requests merged in its window. merged_at is the record's merge
-- time as a column: a timestamp comparison serves an index under row-level security, the payload's text does not.
ALTER TABLE delivery_pr ADD COLUMN IF NOT EXISTS merged_at timestamptz NULL;
UPDATE delivery_pr SET merged_at = (payload->>'merged')::timestamptz
WHERE merged_at IS NULL AND payload->>'merged' ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$';
CREATE INDEX IF NOT EXISTS delivery_pr_merged ON delivery_pr(merged_at);
