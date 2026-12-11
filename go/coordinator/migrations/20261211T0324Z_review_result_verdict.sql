ALTER TABLE review_result_work
    ADD COLUMN IF NOT EXISTS review_head text,
    ADD COLUMN IF NOT EXISTS verdict text CHECK (verdict IS NULL OR verdict IN ('pass', 'fail')),
    ADD COLUMN IF NOT EXISTS verdict_summary text;

ALTER TABLE forge_retirement
    ADD COLUMN IF NOT EXISTS keep_branch boolean NOT NULL DEFAULT false;
