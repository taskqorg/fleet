-- The machine fleet-design-verifier has no program any more. Without its row Fleet stops checking and renewing its
-- Cloudflare service token; the operator deletes the token itself.
SELECT migration_save_changes('service_grant_renewal');
SELECT migration_save_changes('service_grant');
DELETE FROM service_grant_renewal WHERE grant_name = 'fleet-design-verifier';
DELETE FROM service_grant WHERE name = 'fleet-design-verifier';
