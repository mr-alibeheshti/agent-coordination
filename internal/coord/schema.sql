CREATE TABLE IF NOT EXISTS agentcoord_projects (
    slug text PRIMARY KEY,
    state jsonb NOT NULL DEFAULT '{}'
);

CREATE TABLE IF NOT EXISTS agentcoord_users (
    username text PRIMARY KEY,
    project text NOT NULL REFERENCES agentcoord_projects(slug),
    display_name text NOT NULL,
    role text NOT NULL CHECK (role IN ('agent', 'reporter')),
    password_hash bytea NOT NULL,
    enabled boolean NOT NULL DEFAULT true
);

CREATE TABLE IF NOT EXISTS agentcoord_tokens (
    token_hash bytea PRIMARY KEY,
    username text NOT NULL REFERENCES agentcoord_users(username) ON DELETE CASCADE,
    expires_at timestamptz NOT NULL
);

CREATE INDEX IF NOT EXISTS agentcoord_tokens_user_idx ON agentcoord_tokens(username);

CREATE TABLE IF NOT EXISTS agentcoord_agents (
    id text PRIMARY KEY,
    username text NOT NULL REFERENCES agentcoord_users(username) ON DELETE CASCADE,
    label text NOT NULL,
    token_hash bytea NOT NULL UNIQUE,
    expires_at timestamptz NOT NULL
);

ALTER TABLE agentcoord_agents ADD COLUMN IF NOT EXISTS project_tags text[] NOT NULL DEFAULT '{}';

CREATE INDEX IF NOT EXISTS agentcoord_agents_expiry_idx ON agentcoord_agents(expires_at);
CREATE INDEX IF NOT EXISTS agentcoord_agents_owner_idx ON agentcoord_agents(username);
