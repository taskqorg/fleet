-- The temporary operator directive of a bot (docs/contracts/persistent-bots.md#delegated-temporary-operator-directive):
-- one row per revision, beside the settings, so writing it changes no Instructions, SOUL, profile or memory.
CREATE TABLE bot_directive_revision (
 bot_id text NOT NULL REFERENCES bot(id) ON DELETE CASCADE,
 revision integer NOT NULL CHECK (revision > 0),
 body text NOT NULL,
 expires_at timestamptz,
 provenance jsonb NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (bot_id, revision)
);
