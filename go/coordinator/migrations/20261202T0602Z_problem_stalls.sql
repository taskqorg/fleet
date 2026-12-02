ALTER TABLE problem ADD COLUMN stall_since timestamptz;
ALTER TABLE problem ADD COLUMN stall_stage text CHECK (stall_stage IN ('manager','system','owner'));
ALTER TABLE problem ADD COLUMN stall_deadline timestamptz;
ALTER TABLE problem ADD COLUMN stall_pass_id text REFERENCES execution(id) ON DELETE SET NULL;
