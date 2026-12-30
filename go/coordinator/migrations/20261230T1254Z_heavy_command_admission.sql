CREATE TABLE heavy_command_group (
    id text PRIMARY KEY,
    state jsonb NOT NULL DEFAULT '{}'::jsonb
);

CREATE TABLE heavy_command_member (
    host_id text PRIMARY KEY,
    group_id text NOT NULL REFERENCES heavy_command_group(id)
);

CREATE TABLE heavy_command_group_event (
    seq bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    group_id text NOT NULL REFERENCES heavy_command_group(id),
    at timestamptz NOT NULL DEFAULT now(),
    entry jsonb NOT NULL
);
CREATE INDEX heavy_command_group_event_order ON heavy_command_group_event(group_id, seq);

CREATE TABLE heavy_command_wait (
    group_id text NOT NULL REFERENCES heavy_command_group(id),
    request_id text NOT NULL,
    generation bigint NOT NULL,
    execution_id text NOT NULL REFERENCES execution(id) ON DELETE CASCADE,
    host_id text NOT NULL,
    project_id text,
    resumed_at timestamptz,
    PRIMARY KEY (group_id, request_id, generation)
);
CREATE INDEX heavy_command_wait_execution ON heavy_command_wait(execution_id, host_id);
