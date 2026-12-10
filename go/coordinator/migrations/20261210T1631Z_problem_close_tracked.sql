-- Allow close_reason = 'tracked' on problem when work is linked (D3, T-FLT-818).
ALTER TABLE problem DROP CONSTRAINT IF EXISTS problem_close_reason_check;
ALTER TABLE problem ADD CONSTRAINT problem_close_reason_check
  CHECK (close_reason IN ('cleared', 'fixed', 'duplicate', 'tracked'));
