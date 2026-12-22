-- The publishing commands of a project, for a repeated request (PublishingRequestResult, T-FLT-1248).
CREATE INDEX command_publishing ON command (project_id, seq) WHERE kind = 'publishing';
