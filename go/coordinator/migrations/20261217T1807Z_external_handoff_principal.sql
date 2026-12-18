-- Retain the authenticated person without replacing the execution actor.
ALTER TABLE external_handoff_request ADD COLUMN principal text;
