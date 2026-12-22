-- T-FLT-1222: the answered owner-deadline card holds until a duty or PM bot is unpaused after the answer. The breaker
-- resumes a bot without resumed_at (that column also fences queued rule sends on a manual resume), so every real
-- unpause records its own time. Existing unpaused bots start from their last manual resume.
ALTER TABLE bot ADD COLUMN unpaused_at timestamptz;
UPDATE bot SET unpaused_at = resumed_at WHERE NOT paused AND resumed_at IS NOT NULL;
