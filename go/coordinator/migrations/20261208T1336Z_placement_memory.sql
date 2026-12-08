ALTER TABLE execution_totals
  ADD COLUMN memory_near_peak_ms bigint,
  ADD COLUMN memory_sample_at timestamptz;

CREATE INDEX execution_totals_memory_sample ON execution_totals (memory_sample_at)
  WHERE memory_sample_at IS NOT NULL;
