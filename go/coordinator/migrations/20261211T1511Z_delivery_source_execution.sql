CREATE INDEX audit_log_delivery_source_execution
ON audit_log ((value->>'sourceExecutionId'), target, project_id)
WHERE field IN ('publish_draft', 'republish_draft', 'status', 'mark_ready', 'request_merge', 'record_code_review')
  AND coalesce(value->>'state', '') <> ''
  AND coalesce(value->>'error', '') = ''
  AND (value->>'number') ~ '^[0-9]+$';
