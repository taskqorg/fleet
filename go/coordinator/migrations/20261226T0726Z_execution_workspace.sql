-- The run's workspace key is maintained transactionally with its execution.
CREATE TABLE execution_workspace (
 execution_id text PRIMARY KEY REFERENCES execution(id) ON DELETE CASCADE,
 workspace_key text NOT NULL
);
REVOKE INSERT, UPDATE, DELETE ON execution_workspace FROM fleet_app;

-- Install the writer in the same transaction as the backfill. Its current definition lives in schema/.
CREATE OR REPLACE FUNCTION public.execution_dispatch_workspace_key(payload jsonb)
 RETURNS text
 LANGUAGE sql
 IMMUTABLE PARALLEL SAFE STRICT
AS $function$
 SELECT jsonb_path_query_first(payload, 'strict $.dispatch.workspaceKey ? (@.type() == "string")', '{}'::jsonb, true) #>> '{}'
$function$;

CREATE OR REPLACE FUNCTION public.execution_workspace_write()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
 workspace text;
BEGIN
 IF NEW.kind IN ('agent_run', 'host_job') THEN
  workspace := public.execution_dispatch_workspace_key(NEW.data);
 END IF;
 IF workspace IS NULL OR workspace = '' THEN
  IF TG_OP = 'UPDATE' THEN
   DELETE FROM public.execution_workspace WHERE execution_id = NEW.id;
  END IF;
 ELSE
  INSERT INTO public.execution_workspace AS w (execution_id, workspace_key) VALUES (NEW.id, workspace)
  ON CONFLICT (execution_id) DO UPDATE SET workspace_key = excluded.workspace_key
  WHERE w.workspace_key IS DISTINCT FROM excluded.workspace_key;
 END IF;
 RETURN NULL;
END
$function$;
REVOKE ALL ON FUNCTION execution_workspace_write() FROM PUBLIC;

CREATE OR REPLACE TRIGGER execution_workspace_write AFTER INSERT OR UPDATE OF data, kind ON execution FOR EACH ROW EXECUTE FUNCTION execution_workspace_write();

ALTER TABLE execution_workspace ENABLE ROW LEVEL SECURITY;
CREATE POLICY execution_scope ON execution_workspace FOR SELECT TO public USING ((EXISTS ( SELECT 1
   FROM execution
  WHERE (execution.id = execution_workspace.execution_id))));

-- Backfill in disjoint batches so each statement fits the startup migration budget.
CREATE VIEW execution_workspace_backfill AS
SELECT id AS execution_id, execution_dispatch_workspace_key(data) AS workspace_key, hashtext(id) & 7 AS shard
FROM execution WHERE kind IN ('agent_run', 'host_job');

WITH batch AS MATERIALIZED (SELECT execution_id, workspace_key FROM execution_workspace_backfill WHERE shard = 0)
INSERT INTO execution_workspace (execution_id, workspace_key) SELECT execution_id, workspace_key FROM batch WHERE workspace_key <> '';
WITH batch AS MATERIALIZED (SELECT execution_id, workspace_key FROM execution_workspace_backfill WHERE shard = 1)
INSERT INTO execution_workspace (execution_id, workspace_key) SELECT execution_id, workspace_key FROM batch WHERE workspace_key <> '';
WITH batch AS MATERIALIZED (SELECT execution_id, workspace_key FROM execution_workspace_backfill WHERE shard = 2)
INSERT INTO execution_workspace (execution_id, workspace_key) SELECT execution_id, workspace_key FROM batch WHERE workspace_key <> '';
WITH batch AS MATERIALIZED (SELECT execution_id, workspace_key FROM execution_workspace_backfill WHERE shard = 3)
INSERT INTO execution_workspace (execution_id, workspace_key) SELECT execution_id, workspace_key FROM batch WHERE workspace_key <> '';
WITH batch AS MATERIALIZED (SELECT execution_id, workspace_key FROM execution_workspace_backfill WHERE shard = 4)
INSERT INTO execution_workspace (execution_id, workspace_key) SELECT execution_id, workspace_key FROM batch WHERE workspace_key <> '';
WITH batch AS MATERIALIZED (SELECT execution_id, workspace_key FROM execution_workspace_backfill WHERE shard = 5)
INSERT INTO execution_workspace (execution_id, workspace_key) SELECT execution_id, workspace_key FROM batch WHERE workspace_key <> '';
WITH batch AS MATERIALIZED (SELECT execution_id, workspace_key FROM execution_workspace_backfill WHERE shard = 6)
INSERT INTO execution_workspace (execution_id, workspace_key) SELECT execution_id, workspace_key FROM batch WHERE workspace_key <> '';
WITH batch AS MATERIALIZED (SELECT execution_id, workspace_key FROM execution_workspace_backfill WHERE shard = 7)
INSERT INTO execution_workspace (execution_id, workspace_key) SELECT execution_id, workspace_key FROM batch WHERE workspace_key <> '';

DROP VIEW execution_workspace_backfill;
