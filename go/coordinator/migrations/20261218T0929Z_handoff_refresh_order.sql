ALTER TABLE external_handoff ADD COLUMN refresh_attempt bigint NOT NULL DEFAULT 0;
ALTER TABLE external_handoff ADD COLUMN refresh_invalid boolean NOT NULL DEFAULT false;
