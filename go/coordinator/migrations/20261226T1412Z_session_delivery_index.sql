-- A scalar key lets design autostart find a session by delivery task under row-level security.
ALTER TABLE session ADD COLUMN delivery_id text GENERATED ALWAYS AS (payload->>'deliveryId') STORED;
CREATE INDEX session_delivery_id ON session (delivery_id) WHERE delivery_id IS NOT NULL;
