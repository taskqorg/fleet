-- System settings (T-FLT-1125): Fleet-wide values a project inherits. 'default_roles' maps a role to the profile that plays
-- it in every project that does not set the role itself; a project's own roles override per role and inherit the rest.
CREATE TABLE system_setting (
    key text PRIMARY KEY,
    value jsonb NOT NULL,
    updated_by text NOT NULL DEFAULT 'fleet',
    updated_at timestamptz NOT NULL DEFAULT now()
);

INSERT INTO system_setting(key, value)
VALUES ('default_roles', '{"pm":"pm","worker":"coding-worker","reviewer":"codex-reviewer","designer":"codex-designer"}'::jsonb)
ON CONFLICT (key) DO NOTHING;
