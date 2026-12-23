-- The latest checkout and readiness jobs of a project per host (ProjectHostPreparationLatest), read for every project by
-- projects_view: without it each project scanned the whole command_execution index.
CREATE INDEX command_preparation ON command (project_id, host_id, kind, seq DESC) WHERE kind IN ('prepare-checkout', 'readiness');
