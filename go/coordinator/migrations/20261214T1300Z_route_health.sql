-- Route health (docs/designs/fleet-route-health.md): one derived row per route (host, agent kind, account, project).
-- Rewritten by routeObserve; the run outcomes stay the truth. A route with no row is healthy.
CREATE TABLE route_health(
 host_id text NOT NULL,
 agent_kind text NOT NULL,
 account_id text NOT NULL,
 project_id text NOT NULL,
 state text NOT NULL CHECK (state IN ('healthy', 'suspect', 'down', 'recovering')),
 step integer NOT NULL DEFAULT 0,
 last_cause text NOT NULL DEFAULT '',
 failures integer NOT NULL DEFAULT 0,
 last_success_at timestamptz NULL,
 since timestamptz NOT NULL DEFAULT now(),
 next_check_at timestamptz NULL,
 diagnosis text NULL,
 last_execution_id text NOT NULL DEFAULT '',
 PRIMARY KEY (host_id, agent_kind, account_id, project_id)
);
ALTER TABLE route_health ENABLE ROW LEVEL SECURITY;
ALTER TABLE route_health FORCE ROW LEVEL SECURITY;
CREATE POLICY project_scope ON route_health USING (fleet_visible(project_id));
-- One row per execution already folded into a route: a replayed receipt or event batch changes nothing.
CREATE TABLE route_health_seen(
 execution_id text PRIMARY KEY,
 project_id text NOT NULL,
 seen_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE route_health_seen ENABLE ROW LEVEL SECURITY;
ALTER TABLE route_health_seen FORCE ROW LEVEL SECURITY;
CREATE POLICY project_scope ON route_health_seen USING (fleet_visible(project_id));
