-- Preserve the broad invalidation for retained and synthetic changes without impact metadata.
ALTER TABLE change ADD COLUMN spend_impact text;
