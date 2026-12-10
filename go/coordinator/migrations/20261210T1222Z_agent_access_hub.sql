-- Agent access hub (slice 1): OAuth 2.1 clients, authorization codes, opaque tokens and per-person agent connections.
-- Each agent_connection owns one personal run_token (directed_by = person_email) and computes allowed projects at call time.

CREATE TABLE oauth_client (
  client_id text PRIMARY KEY,
  client_name text NOT NULL,
  redirect_uris text[] NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE agent_connection (
  id text PRIMARY KEY,
  person_email text NOT NULL,
  label text NOT NULL,
  client_id text NOT NULL REFERENCES oauth_client(client_id) ON DELETE RESTRICT,
  client_claim text NOT NULL,
  run_token_id text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  last_used_at timestamptz,
  revoked_at timestamptz
);

CREATE INDEX agent_connection_person_idx ON agent_connection (person_email, created_at DESC);
CREATE INDEX agent_connection_run_token_idx ON agent_connection (run_token_id);

CREATE TABLE oauth_auth_code (
  code_sha256 text PRIMARY KEY,
  client_id text NOT NULL REFERENCES oauth_client(client_id) ON DELETE CASCADE,
  person_email text NOT NULL,
  redirect_uri text NOT NULL,
  code_challenge text NOT NULL,
  label text NOT NULL,
  resource text NOT NULL DEFAULT '',
  expires_at timestamptz NOT NULL,
  used_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX oauth_auth_code_expires_idx ON oauth_auth_code (expires_at);

CREATE TABLE oauth_token (
  id text PRIMARY KEY,
  sha256 text NOT NULL UNIQUE,
  kind text NOT NULL CHECK (kind IN ('access', 'refresh')),
  agent_connection_id text NOT NULL REFERENCES agent_connection(id) ON DELETE CASCADE,
  client_id text NOT NULL REFERENCES oauth_client(client_id) ON DELETE CASCADE,
  person_email text NOT NULL,
  expires_at timestamptz NOT NULL,
  revoked_at timestamptz,
  replaced_by text,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX oauth_token_conn_idx ON oauth_token (agent_connection_id);
CREATE INDEX oauth_token_person_idx ON oauth_token (person_email) WHERE revoked_at IS NULL;
