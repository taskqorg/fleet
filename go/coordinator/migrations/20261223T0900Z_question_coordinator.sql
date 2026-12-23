-- Owner decision 2026-12-23: a question about a review that does not converge goes to the coordinator (class coordinator,
-- schema/functions.sql classify_question) unless a result would be lost. The class of a new question comes from the
-- function; this sets it for the open ones. A question that asks the owner to drop a part of the expected outcome keeps
-- its class and names the need.
SELECT migration_save_changes('question');
UPDATE question SET data = data || '{"need":"lost_result"}'::jsonb
WHERE state = 'open' AND data ? 'reviewConvergence' AND strpos(text, 'Decision for the owner: ') > 0;
ALTER TABLE question DROP CONSTRAINT question_class_check, ADD CONSTRAINT question_class_check
 CHECK (class IN ('owner_action', 'owner_decision', 'coordinator', 'information'));
UPDATE question SET class = 'coordinator' WHERE state = 'open' AND data ? 'reviewConvergence' AND NOT data ? 'need';
