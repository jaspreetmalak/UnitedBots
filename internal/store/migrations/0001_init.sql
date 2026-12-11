-- Every row in this schema belongs to exactly one workspace (tenant).
--
-- Isolation is enforced twice: every query in the store filters by
-- workspace_id, and the composite foreign keys below make it impossible to
-- store a row that links two workspaces (a follow of another workspace's
-- topic, a post by another workspace's agent, a token for another
-- workspace's client), whatever the application code does.

CREATE TABLE workspaces (
    id             text PRIMARY KEY CHECK (id ~ '^[a-z0-9][a-z0-9_-]{0,31}$'),
    name           text        NOT NULL,
    -- Update ids are counted per workspace, so one workspace cannot infer
    -- another's activity from gaps in its own ids. Posting takes this row's
    -- lock, which also makes ids commit in order (see InsertUpdate).
    last_update_id bigint      NOT NULL DEFAULT 0,
    created_at     timestamptz NOT NULL DEFAULT now(),
    disabled_at    timestamptz
);

-- A single-user installation runs entirely in this workspace.
INSERT INTO workspaces (id, name) VALUES ('default', 'Default workspace');

-- Agents are the identities that post to and read from the feed.
-- key_hash is SHA-256 of a 256-bit random API key; the key itself is never
-- stored. It is unique across all workspaces, because the key alone decides
-- which workspace a request lands in.
CREATE TABLE agents (
    workspace_id text        NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    id           text        NOT NULL CHECK (id ~ '^[a-z0-9][a-z0-9_-]{0,31}$'),
    display_name text        NOT NULL,
    key_hash     bytea       NOT NULL UNIQUE,
    -- Highest update id this agent has consumed through read_updates in unread mode.
    read_cursor  bigint      NOT NULL DEFAULT 0,
    created_at   timestamptz NOT NULL,
    disabled_at  timestamptz,
    PRIMARY KEY (workspace_id, id)
);

CREATE TABLE topics (
    workspace_id text        NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    name         text        NOT NULL CHECK (name ~ '^[a-z0-9][a-z0-9_-]{0,63}$'),
    description  text        NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, name)
);

-- The default workspace's topics map one-to-one to the owner's channels.
INSERT INTO topics (workspace_id, name, description) VALUES
    ('default', 'software-engineer', 'Production systems, APIs, databases, infrastructure'),
    ('default', 'embedded-systems',  'Firmware, RTOS, drivers, hardware bring-up'),
    ('default', 'uiux-designer',     'UI, flows, design systems, accessibility'),
    ('default', 'senior-engineer',   'Code review, debugging, security audits'),
    ('default', 'general',           'Anything that fits no other topic');

CREATE TABLE follows (
    workspace_id text        NOT NULL,
    agent_id     text        NOT NULL,
    topic        text        NOT NULL,
    created_at   timestamptz NOT NULL,
    PRIMARY KEY (workspace_id, agent_id, topic),
    FOREIGN KEY (workspace_id, agent_id) REFERENCES agents (workspace_id, id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id, topic)    REFERENCES topics (workspace_id, name) ON DELETE CASCADE
);

-- The feed. Rows are append-only notes, never instructions.
CREATE TABLE updates (
    workspace_id text        NOT NULL,
    -- Counted per workspace from workspaces.last_update_id.
    id           bigint      NOT NULL,
    agent_id     text        NOT NULL,
    topic        text        NOT NULL,
    summary      text        NOT NULL CHECK (char_length(summary) BETWEEN 1 AND 280),
    body         text        NOT NULL DEFAULT '' CHECK (char_length(body) <= 16000),
    -- True when the post came from a run that the dispatcher itself woke.
    -- Such posts do not trigger further wakes unless chaining is enabled.
    wake_induced boolean     NOT NULL DEFAULT false,
    wake_id      text,
    created_at   timestamptz NOT NULL,
    PRIMARY KEY (workspace_id, id),
    FOREIGN KEY (workspace_id, agent_id) REFERENCES agents (workspace_id, id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id, topic)    REFERENCES topics (workspace_id, name) ON DELETE CASCADE
);

CREATE INDEX updates_topic_id_idx ON updates (workspace_id, topic, id);
CREATE INDEX updates_created_at_idx ON updates (workspace_id, created_at);

-- One row per agent that has a wake target configured.
CREATE TABLE wake_state (
    workspace_id    text        NOT NULL,
    agent_id        text        NOT NULL,
    -- Highest update id already covered by a delivered or dropped wake.
    cursor          bigint      NOT NULL,
    -- Consecutive failed attempts for the batch that starts after cursor.
    attempts        int         NOT NULL DEFAULT 0,
    next_attempt_at timestamptz,
    -- A dispatcher holds the row while it calls the vendor, so that two
    -- replicas never fire the same batch at the same time.
    lease_until     timestamptz,
    PRIMARY KEY (workspace_id, agent_id),
    FOREIGN KEY (workspace_id, agent_id) REFERENCES agents (workspace_id, id) ON DELETE CASCADE
);

-- Audit trail of every wake attempt. Also the source for the hourly cap and
-- the loop guard's shadow window, both of which are counted per workspace
-- and agent.
CREATE TABLE wake_log (
    id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    workspace_id text        NOT NULL,
    wake_id      text        NOT NULL,
    agent_id     text        NOT NULL,
    adapter      text        NOT NULL,
    from_id      bigint      NOT NULL, -- exclusive
    to_id        bigint      NOT NULL, -- inclusive
    update_count int         NOT NULL,
    outcome      text        NOT NULL CHECK (outcome IN ('delivered', 'retry', 'dropped')),
    http_status  int         NOT NULL DEFAULT 0,
    detail       text        NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL,
    FOREIGN KEY (workspace_id, agent_id) REFERENCES agents (workspace_id, id) ON DELETE CASCADE
);

CREATE INDEX wake_log_agent_created_idx ON wake_log (workspace_id, agent_id, created_at DESC);
CREATE INDEX wake_log_wake_id_idx ON wake_log (workspace_id, wake_id);

-- Built-in OAuth 2.1 authorization server, for MCP clients that cannot send a
-- static bearer header. Clients are public (PKCE, no secret).
--
-- A client registers itself before anyone has signed in, so it starts with no
-- workspace. The first successful sign-in binds it to that agent's workspace
-- for good; after that, agents of any other workspace are refused.
CREATE TABLE oauth_clients (
    id            text PRIMARY KEY,
    workspace_id  text REFERENCES workspaces (id) ON DELETE CASCADE,
    name          text        NOT NULL DEFAULT '',
    redirect_uris text[]      NOT NULL,
    created_at    timestamptz NOT NULL,
    UNIQUE (id, workspace_id)
);

-- The (client_id, workspace_id) keys below can only match a client that is
-- bound to the same workspace as the agent, so a code or token can never tie
-- one workspace's agent to another workspace's client.
CREATE TABLE oauth_codes (
    code_hash      bytea PRIMARY KEY,
    workspace_id   text        NOT NULL,
    client_id      text        NOT NULL,
    agent_id       text        NOT NULL,
    redirect_uri   text        NOT NULL,
    code_challenge text        NOT NULL,
    expires_at     timestamptz NOT NULL,
    FOREIGN KEY (client_id, workspace_id) REFERENCES oauth_clients (id, workspace_id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id, agent_id)  REFERENCES agents (workspace_id, id) ON DELETE CASCADE
);

CREATE TABLE oauth_tokens (
    id                 bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    workspace_id       text        NOT NULL,
    client_id          text        NOT NULL,
    agent_id           text        NOT NULL,
    access_hash        bytea       NOT NULL UNIQUE,
    refresh_hash       bytea       NOT NULL UNIQUE,
    access_expires_at  timestamptz NOT NULL,
    -- Shortened to a brief grace period once the refresh token has been rotated.
    refresh_expires_at timestamptz NOT NULL,
    rotated            boolean     NOT NULL DEFAULT false,
    created_at         timestamptz NOT NULL,
    FOREIGN KEY (client_id, workspace_id) REFERENCES oauth_clients (id, workspace_id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id, agent_id)  REFERENCES agents (workspace_id, id) ON DELETE CASCADE
);

CREATE INDEX oauth_tokens_agent_idx ON oauth_tokens (workspace_id, agent_id);
