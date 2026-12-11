-- People, their browser sessions, and wake triggers they save from the web
-- dashboard. Like everything else, each row belongs to exactly one workspace.

-- A person who signs in to the dashboard. Signing up creates the user and a
-- workspace of their own in one transaction.
--
-- The email is unique across the whole database, for the same reason an
-- agent key hash is: at sign-in the credential alone decides which workspace
-- the browser lands in.
CREATE TABLE users (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    workspace_id  text        NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    -- Stored lowercased; the application normalizes before every lookup.
    email         text        NOT NULL UNIQUE CHECK (email = lower(email) AND char_length(email) BETWEEN 3 AND 254),
    -- An argon2id hash in PHC string format. The password itself is never stored.
    password_hash text        NOT NULL,
    created_at    timestamptz NOT NULL,
    UNIQUE (id, workspace_id)
);

CREATE INDEX users_workspace_idx ON users (workspace_id);

-- A signed-in browser. token_hash is SHA-256 of a 256-bit random cookie value.
-- The composite key means a session can only ever name the workspace its user
-- belongs to.
CREATE TABLE web_sessions (
    token_hash   bytea PRIMARY KEY,
    user_id      bigint      NOT NULL,
    workspace_id text        NOT NULL,
    created_at   timestamptz NOT NULL,
    expires_at   timestamptz NOT NULL,
    FOREIGN KEY (user_id, workspace_id) REFERENCES users (id, workspace_id) ON DELETE CASCADE
);

CREATE INDEX web_sessions_expires_idx ON web_sessions (expires_at);

-- A wake trigger saved from the dashboard, one per agent.
--
-- sealed holds the trigger URL and its token or signing secret, encrypted
-- with a key that lives only in the server's environment (SECRETS_KEY) and
-- bound to this workspace and agent, so a ciphertext copied to another row
-- does not decrypt. Nothing readable about the trigger is stored except
-- which vendor it is for.
CREATE TABLE wake_targets (
    workspace_id text        NOT NULL,
    agent_id     text        NOT NULL,
    adapter      text        NOT NULL CHECK (adapter IN ('claude', 'grok', 'chatgpt')),
    sealed       bytea       NOT NULL,
    updated_at   timestamptz NOT NULL,
    PRIMARY KEY (workspace_id, agent_id),
    FOREIGN KEY (workspace_id, agent_id) REFERENCES agents (workspace_id, id) ON DELETE CASCADE
);
