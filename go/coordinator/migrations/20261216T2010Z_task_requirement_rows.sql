-- Requirement rows (T-FLT-985): one row per original owner requirement of the task, with its source decision,
-- disposition (satisfied, open, transferred, waived), matching evidence and open assignee/readback. Kept next to
-- acceptance_evidence; acceptance, complete_with_gap, review replan and replacement all write it through
-- reconcileTaskRequirements. NULL: never reconciled.
ALTER TABLE task ADD COLUMN IF NOT EXISTS requirement_rows jsonb NULL;
