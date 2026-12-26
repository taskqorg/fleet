-- ArtList and ArtStateCounts share these fixed result filters.
CREATE INDEX artifact_results_project_seq ON artifact (project_id, seq) INCLUDE (state, tombstoned_at)
WHERE tombstoned_at IS NULL AND role <> 'diagnostic' AND name !~ '(^|/)mcp-lifecycle-';
