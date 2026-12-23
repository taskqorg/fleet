-- Owner decision 2026-12-23: every open question that holds work has one addressee: the owner when it names what only he can
-- give, else a running bot that is not a PM bot, else the coordinator (class coordinator, schema/functions.sql
-- classify_question). New questions follow the functions; this moves the open ones. A review question that asks the owner
-- to drop a part of the expected outcome names the need and stays his. The old trigger demands a bot for a technical
-- question, so it is off for these statements (a new database gets it later, from schema/triggers.sql).
SELECT migration_save_changes('question');
ALTER TABLE question DROP CONSTRAINT question_class_check, ADD CONSTRAINT question_class_check
 CHECK (class IN ('owner_action', 'owner_decision', 'coordinator', 'information'));
DO $$ BEGIN IF EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = 'question'::regclass AND tgname = 'assign_question_class') THEN
 ALTER TABLE question DISABLE TRIGGER assign_question_class; END IF; END $$;
UPDATE question SET class = 'owner_action', data = data || '{"need":"lost_result"}'::jsonb
WHERE state = 'open' AND data ? 'reviewConvergence' AND strpos(text, 'Decision for the owner: ') > 0;
UPDATE question SET class = 'owner_action' WHERE state = 'open' AND class = 'information' AND data ? 'budget';
UPDATE question SET class = 'coordinator'
WHERE state = 'open' AND holds_work AND kind IN ('operator_decision', 'agent_question') AND NOT data ? 'need'
 AND (data ? 'reviewConvergence' OR data->>'blocker' IN ('technical', 'product') OR class = 'information'
  AND NOT data ?| ARRAY['taskRecovery', 'notice', 'rule', 'cause', 'stallEscalation', 'closedChange', 'taskFailureTriage']
  AND NOT data @> '{"idle":true}'::jsonb);
UPDATE question q SET addressed_to = NULL
WHERE q.state = 'open' AND q.holds_work AND q.class IN ('coordinator', 'information') AND q.addressed_to IS NOT NULL
 AND NOT EXISTS (SELECT 1 FROM bot b JOIN bot_revision r ON r.bot_id = b.id AND r.revision = b.revision
  WHERE q.addressed_to = 'bot:' || b.id AND NOT b.paused AND b.tombstoned_at IS NULL AND (r.profile_id <> 'pm' OR r.duty ? 'problems'));
DO $$ BEGIN IF EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = 'question'::regclass AND tgname = 'assign_question_class') THEN
 ALTER TABLE question ENABLE TRIGGER assign_question_class; END IF; END $$;
