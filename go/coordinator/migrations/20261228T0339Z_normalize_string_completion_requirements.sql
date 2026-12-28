-- Normalize stored completion_requirements that were saved as a JSON string encoding a valid JSON object.
-- Non-object strings, arrays, primitives and malformed JSON stay unchanged so invalid policies still wait for correction.
SELECT migration_save_changes('task');
UPDATE task
SET completion_requirements = btrim(completion_requirements #>> '{}')::jsonb
WHERE jsonb_typeof(completion_requirements) = 'string'
  AND left(btrim(completion_requirements #>> '{}'), 1) = '{'
  AND pg_input_is_valid(btrim(completion_requirements #>> '{}'), 'jsonb');
