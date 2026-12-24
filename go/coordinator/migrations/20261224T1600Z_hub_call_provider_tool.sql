-- A connection_call of an outside agent is recorded under the provider's own tool, which prices and per-tool figures read
-- (docs/designs/fleet-project-access.md, Outside-agent connections). The calls recorded before that hold connection_call as
-- their tool and name the provider's in their detail. The execution's triggers revalue its spend.
SELECT migration_save_changes('execution');
UPDATE execution SET data = data || jsonb_build_object('hubTool', 'connection_call', 'tool', substring(data->>'detail' FROM '^tool: ([^;]+)'))
WHERE kind = 'tool_run' AND started_at >= '2026-12-24' AND data->>'tool' = 'connection_call' AND data->>'detail' LIKE 'tool: %';
