ALTER TABLE problem
 ADD COLUMN severity text NOT NULL DEFAULT 'normal' CHECK (severity IN ('info', 'normal', 'critical')),
 ADD COLUMN snoozed_until timestamptz;
ALTER TABLE problem DROP CONSTRAINT problem_phase_check,
 ADD CONSTRAINT problem_phase_check CHECK (phase IN ('new', 'working', 'review', 'watching', 'stuck', 'escalated', 'snoozed'));
