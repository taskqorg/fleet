-- Cover paged ArtList project-key selection (id, state, tombstoned_at, role) so
-- PostgreSQL can stream project-scoped pages by backward index-only scan under RLS
-- without indexing unbounded media_type values.
DROP INDEX IF EXISTS artifact_results_project_seq;
CREATE INDEX artifact_results_project_seq ON artifact (project_id, seq) INCLUDE (id, state, tombstoned_at, role)
WHERE tombstoned_at IS NULL AND role <> 'diagnostic' AND name !~ '(^|/)mcp-lifecycle-';
