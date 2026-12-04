ALTER TABLE problem DROP CONSTRAINT problem_stall_stage_check;
ALTER TABLE problem ADD CHECK (stall_stage IN ('manager','system','diagnosis','owner'));
