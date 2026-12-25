-- fleet: full-copy execution_totals is too large to save row by row within the startup statement timeout.
-- Nothing reads or writes these since 1.261225.75, so a rollback to it serves without them. Their index goes with them.
ALTER TABLE execution_totals
  DROP COLUMN memory_near_peak_ms,
  DROP COLUMN memory_sample_at;
