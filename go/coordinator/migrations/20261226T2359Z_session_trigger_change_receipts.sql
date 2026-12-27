CREATE TABLE session_trigger_change_receipt (
 session_id text NOT NULL REFERENCES session(id) ON DELETE CASCADE,
 change_seq bigint NOT NULL REFERENCES change(seq) ON DELETE CASCADE,
 request_id text NOT NULL,
 PRIMARY KEY (change_seq, session_id)
);
CREATE INDEX session_trigger_change_receipt_session ON session_trigger_change_receipt(session_id);
