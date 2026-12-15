-- Named hold gate (docs/designs/fleet-pm-agent.md §4): hold_reason 'fplan' marks a Held task that waits for the owner's
-- agreement round; only the owner releases it. Set with pause_reason 'held', cleared with it. NULL is an ordinary hold.
ALTER TABLE task ADD COLUMN IF NOT EXISTS hold_reason text NULL;
