-- Watches that exist at install start the 7-day term now: none closes as quiet-watch on the first pass.
UPDATE problem SET phase_at = now() WHERE state = 'open' AND phase = 'watching' AND phase_at < now() - interval '7 days';
