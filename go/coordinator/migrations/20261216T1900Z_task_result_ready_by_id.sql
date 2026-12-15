-- The readiness rule reads the task row now (schema/functions.sql task_result_ready(task_id)); drop the old state-based function.
DROP FUNCTION IF EXISTS public.task_result_ready(task_state, text);
