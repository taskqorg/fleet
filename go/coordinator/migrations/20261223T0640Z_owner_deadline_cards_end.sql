-- Owner decision 2026-12-23: the 30-minute rule asks the owner nothing any more. Its open cards end here, and a Problem that
-- is still open returns to phase working, so it stays on the coordinator's list (problems_list waiting) with its age.
-- A card about a critical Problem stays when ownerAlert (problem_deadlines.go) still sends one: disk, backup, telemetry
-- database, a placement defect that only a person fixes. The second text is what a refresh made of a critical card; such a
-- card has no ownerDeadline mark. Kind "replaced" takes the notification back, so a later question about the same Problem
-- is announced.
SELECT migration_save_changes('question');
SELECT migration_save_changes('problem');
UPDATE question q SET state = 'withdrawn', data = q.data || jsonb_build_object('withdrawal', jsonb_build_object('kind', 'replaced',
  'reason', 'The 30-minute owner card is retired; the Problem waits on the coordinator''s list', 'actor', 'fleet', 'automatic', true))
WHERE q.state = 'open' AND (q.data->>'ownerDeadline' = 'true' OR q.kind = 'operator_decision' AND q.asked_by = 'fleet' AND NOT q.holds_work
    AND q.data->>'escalation' = 'only-you' AND q.text ~ '^Critical problem P-[0-9]+ needs your attention')
  AND NOT EXISTS (
    SELECT 1 FROM problem p WHERE p.id = q.data->>'problemId' AND p.state = 'open' AND p.severity = 'critical'
      AND (p.rule IN ('disk-capacity', 'placement-defect') OR p.cause IN ('problem:backup:missing', 'problem:telemetry:clickhouse')
        OR starts_with(p.cause, 'problem:backup-run:')));
UPDATE problem p SET phase = CASE WHEN p.phase = 'escalated' THEN 'working' ELSE p.phase END, question_id = NULL
WHERE p.state = 'open' AND EXISTS (SELECT 1 FROM question q WHERE q.id = p.question_id AND q.state = 'withdrawn'
  AND starts_with(q.data #>> '{withdrawal,reason}', 'The 30-minute owner card is retired'));
