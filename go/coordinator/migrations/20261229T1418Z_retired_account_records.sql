-- Three account ids carry runs but have no record any more (plan 29 December 2026, ACCOUNT-MARK): they were joined into the
-- accounts named here. Each gets its record back as a deleted one: row security hides it from every ordinary read, so nothing
-- lists it, signs it in or gives it work; the month of the account it was joined into counts its runs. Without that account
-- nothing is inserted. fleet-codex-windows was signed in to fleet-secondary until 3 December 2026 06:43 UTC (its recorded
-- identity changed then), so fleet-primary's December also counts 1 to 3 December of that record.
INSERT INTO managed_account(id, name, holder, intake, harness, payload, quota_account_id, tombstoned_at)
SELECT r.id, r.name, k.holder, 'paused', k.harness, jsonb_build_object('billing', 'subscription', 'bindings', '[]'::jsonb, 'take', '{"projects":[]}'::jsonb,
  'comment', 'Joined into ' || k.name), k.id, now()
FROM (VALUES
  ('336bc0b8-e757-4775-b94f-336cd62463f2', 'fleet-codex-windows', '4b144fe2-154e-4753-a6e3-f1a9c6993d0a'),
  ('5c3767cc-4f32-498c-80f3-2cc15381d96f', 'fleet-codex-pds', '4b144fe2-154e-4753-a6e3-f1a9c6993d0a'),
  ('c934ce58-79e1-48f2-acbc-75757133a6e4', 'fleet-antigravity-pds', '1e6aa2e7-d0b5-42d5-8dd2-73e12172a0ab')) r(id, name, kept)
JOIN managed_account k ON k.id = r.kept
ON CONFLICT DO NOTHING;
