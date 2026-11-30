-- A binding may also accept an assignment to the connection identity made by that identity itself: the owner's agents
-- act in YouTrack as it. On for existing bindings too, because agents hold the owner's rights during development.
ALTER TABLE youtrack_binding ADD COLUMN IF NOT EXISTS agent_handoff boolean NOT NULL DEFAULT true;
