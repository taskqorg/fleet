-- The older coordinator still reads and writes project_recommendation.
CREATE TABLE project_recommendation_by_capability (
 id text NOT NULL,
 project_id text NOT NULL,
 capability text NOT NULL,
 method_id text NOT NULL,
 selected_at timestamptz NOT NULL DEFAULT now(),
 actor text NOT NULL,
 updated_at timestamptz NOT NULL DEFAULT now(),
 tombstoned_at timestamptz,
 PRIMARY KEY (project_id, capability)
);
ALTER TABLE project_recommendation_by_capability ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
