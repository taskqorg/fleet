-- Cover paged ArtList filters (role, media_type, state, tombstoned_at) and row identity so
-- PostgreSQL can serve project-scoped pages by backward index-only scan under RLS.
DROP INDEX IF EXISTS artifact_results_project_seq;
CREATE INDEX artifact_results_project_seq ON artifact (project_id, seq) INCLUDE (id, state, tombstoned_at, role, media_type)
WHERE tombstoned_at IS NULL AND role <> 'diagnostic' AND name !~ '(^|/)mcp-lifecycle-';
