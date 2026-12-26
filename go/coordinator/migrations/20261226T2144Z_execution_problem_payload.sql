CREATE TABLE execution_problem_payload (
 execution_id text PRIMARY KEY REFERENCES execution(id) ON DELETE CASCADE,
 report jsonb,
 run_work jsonb
);
REVOKE INSERT, UPDATE, DELETE, TRUNCATE ON execution_problem_payload FROM fleet_app;

-- Install the writer and populate older executions together. Current definitions live in schema/.
CREATE OR REPLACE FUNCTION public.execution_problem_payload_write()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'pg_catalog', 'public'
AS $function$
BEGIN
 IF NEW.problem IS NOT NULL AND NEW.kind <> 'tool_run' THEN
  INSERT INTO public.execution_problem_payload AS p (execution_id, report, run_work)
  VALUES (NEW.id, NEW.data->'report', NEW.data#>'{runHealth,work}')
  ON CONFLICT (execution_id) DO UPDATE SET report = excluded.report, run_work = excluded.run_work
  WHERE (p.report, p.run_work) IS DISTINCT FROM (excluded.report, excluded.run_work);
 ELSIF TG_OP = 'UPDATE' AND OLD.problem IS NOT NULL AND OLD.kind <> 'tool_run' THEN
  DELETE FROM public.execution_problem_payload WHERE execution_id = NEW.id;
 END IF;
 RETURN NULL;
END
$function$;
REVOKE ALL ON FUNCTION execution_problem_payload_write() FROM PUBLIC;

CREATE OR REPLACE TRIGGER execution_problem_payload_write AFTER INSERT OR UPDATE OF data, problem, kind ON execution FOR EACH ROW EXECUTE FUNCTION execution_problem_payload_write();

ALTER TABLE execution_problem_payload ENABLE ROW LEVEL SECURITY;
CREATE POLICY execution_scope ON execution_problem_payload FOR SELECT TO public USING ((EXISTS ( SELECT 1
   FROM execution
  WHERE (execution.id = execution_problem_payload.execution_id))));

INSERT INTO execution_problem_payload (execution_id, report, run_work)
SELECT id, data->'report', data#>'{runHealth,work}' FROM execution
WHERE problem IS NOT NULL AND kind <> 'tool_run';
