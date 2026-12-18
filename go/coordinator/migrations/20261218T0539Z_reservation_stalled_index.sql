CREATE INDEX required_reservation_stalled_idx ON required_reservation_intent ((coalesce(initiation_started_at,created_at)), artifact_id) WHERE state='pending' AND initiating;
