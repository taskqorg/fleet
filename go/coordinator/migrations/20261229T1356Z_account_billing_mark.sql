-- How each subscription and API key is paid is stored on its record (plan 29 December 2026, ACCOUNT-MARK), with the time
-- it was first said. All four accounts sign in to a subscription. An API connection is paid per use: each call at its
-- price, a free service's call at none. Tavily gives its credits in a plan, and nobody has said which plan these keys have.
SELECT migration_save_changes('managed_account');
SELECT migration_save_changes('api_connection');
UPDATE managed_account SET payload = payload || jsonb_build_object('billing', 'subscription', 'billingSince', floor(extract(epoch FROM now()) * 1000))
WHERE payload->>'billing' IS NULL;
UPDATE api_connection SET payload = payload || jsonb_build_object('billing', CASE WHEN provider = 'tavily' THEN 'unknown' ELSE 'per_use' END,
  'billingSince', floor(extract(epoch FROM now()) * 1000))
WHERE payload->>'billing' IS NULL;
-- fleet_billing_basis (schema/functions.sql) takes the place of this lookup.
DROP FUNCTION IF EXISTS fleet_exec_conn_meta(text, text);
