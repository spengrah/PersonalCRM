-- MCP server: agents, their credentials, the call log and the change log.
--
-- mcp_agent holds an agent's name and stored grants; grants admit any string,
-- since the server ignores one outside the closed permission set. Each
-- mcp_credential is one token: its id is the token's key id, and only the
-- secret's SHA-256 digest is stored.
--
-- mcp_call holds one row per authenticated tools/call attempt that names a
-- tool, and mcp_change one row per value a call overwrote. Both are
-- insert-only and kept without expiry: the change log is the recovery path.
-- No foreign key on them deletes by cascade, and none references a table the
-- synthetic reset truncates, so the reset's TRUNCATE ... CASCADE never reaches
-- them. mcp_change.entity_id names rows of several tables and has no foreign
-- key.
--
-- The outcome and entity check constraints are the database's one copy of the
-- call outcomes and change entities the mcp package defines.
--
-- note.source_ref is nullable: an MCP call writes mcp:<call id> into it, and
-- no existing note changes.

BEGIN;

CREATE TABLE mcp_agent (
    id UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    name TEXT NOT NULL UNIQUE,
    grants TEXT[] NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at TIMESTAMPTZ
);

CREATE TABLE mcp_credential (
    id UUID PRIMARY KEY,
    agent_id UUID NOT NULL REFERENCES mcp_agent(id),
    secret_sha256 BYTEA NOT NULL CHECK (octet_length(secret_sha256) = 32),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at TIMESTAMPTZ,
    -- Target of mcp_call's (credential_id, agent_id) foreign key.
    UNIQUE (id, agent_id)
);

-- An agent has at most one unrevoked credential, so a rotation that overlaps
-- another rotation of the same agent fails rather than leave two usable
-- tokens.
CREATE UNIQUE INDEX idx_mcp_credential_agent_unrevoked ON mcp_credential (agent_id)
    WHERE revoked_at IS NULL;

CREATE INDEX idx_mcp_credential_agent ON mcp_credential (agent_id);

-- intent, arguments, request_id, arguments_sha256 and result are NULL when a
-- denied or malformed attempt did not parse them, or a read call has no
-- request id. seq orders a batch's child rows as the batch inserted them.
CREATE TABLE mcp_call (
    id UUID PRIMARY KEY,
    seq BIGINT GENERATED ALWAYS AS IDENTITY,
    agent_id UUID NOT NULL REFERENCES mcp_agent(id),
    credential_id UUID NOT NULL,
    tool TEXT NOT NULL,
    intent TEXT,
    arguments JSONB,
    request_id TEXT,
    arguments_sha256 BYTEA,
    outcome TEXT NOT NULL CHECK (outcome IN ('ok', 'replayed', 'tool_error', 'refused', 'denied', 'malformed')),
    error_code TEXT,
    replay_of UUID REFERENCES mcp_call(id),
    parent_call_id UUID REFERENCES mcp_call(id),
    result JSONB,
    duration_ms INTEGER NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- A call's credential belongs to the call's agent.
    FOREIGN KEY (credential_id, agent_id) REFERENCES mcp_credential(id, agent_id)
);

-- Only a top-level ok row owns a request id. This index backs the request-id
-- advisory lock: if the lock is ever bypassed, a second ok row for one agent
-- and request id is refused.
CREATE UNIQUE INDEX idx_mcp_call_request_ok ON mcp_call (agent_id, request_id)
    WHERE outcome = 'ok' AND parent_call_id IS NULL;

-- list_calls pages top-level calls newest first.
CREATE INDEX idx_mcp_call_top_level_created ON mcp_call (created_at DESC, id DESC)
    WHERE parent_call_id IS NULL;

CREATE INDEX idx_mcp_call_parent ON mcp_call (parent_call_id, seq)
    WHERE parent_call_id IS NOT NULL;

-- previous and current are NOT NULL: a value that was absent is the JSON null,
-- so absence has one representation.
CREATE TABLE mcp_change (
    seq BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    call_id UUID NOT NULL REFERENCES mcp_call(id),
    entity TEXT NOT NULL CHECK (entity IN ('contact', 'contact_method', 'assertion', 'household', 'household_member', 'holiday_card')),
    entity_id UUID NOT NULL,
    field TEXT NOT NULL,
    previous JSONB NOT NULL,
    current JSONB NOT NULL
);

CREATE INDEX idx_mcp_change_call ON mcp_change (call_id, seq);

ALTER TABLE note ADD COLUMN source_ref TEXT;

COMMIT;
