-- Emptied on 2026-12-08. The backfill that stood here (one UPDATE over every closed task joined with session and
-- execution) exceeded the migration runner's 20-second statement limit on production, failed three rollouts and was
-- never recorded as applied anywhere outside fresh test databases. The id stays so those databases and production
-- agree. The bounded backfill of existing settled conversations is T-FLT-680's follow-up, not a start-time statement.
SELECT 1;
