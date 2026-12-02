ALTER TABLE connection_key
 DROP CONSTRAINT connection_key_state_check,
 ADD CONSTRAINT connection_key_state_check CHECK (state IN ('active', 'draining', 'disabled', 'retired'));
