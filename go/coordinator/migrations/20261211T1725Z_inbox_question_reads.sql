-- Open cards and counters start at the open slice. Use a partial index so
-- the enum comparison can remain a filter under row security.
CREATE INDEX question_open_seq ON question (seq) WHERE state = 'open';
CREATE INDEX question_information_asked_at ON question (asked_at) WHERE class = 'information' AND tombstoned_at IS NULL;
