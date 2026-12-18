-- Prototype: one durable immutable record per required artifact reservation.
CREATE TABLE required_reservation_intent (
    artifact_id text PRIMARY KEY,
    execution_id text NOT NULL REFERENCES execution(id),
    project_id text NOT NULL,
    identity jsonb NOT NULL,
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'confirmed')),
    initiating boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE required_reservation_intent ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
CREATE POLICY project_scope ON required_reservation_intent FOR ALL TO public
    USING (fleet_visible(project_id)) WITH CHECK (fleet_visible(project_id));
