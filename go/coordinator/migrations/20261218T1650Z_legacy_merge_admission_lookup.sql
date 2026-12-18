-- Bound the index entry even for historical merge request IDs of arbitrary length.
CREATE INDEX command_publishing_merge_request ON command (project_id, md5(payload->'payload'->>'requestId'))
WHERE kind = 'publishing' AND payload->'payload'->>'action' = 'request_merge';
