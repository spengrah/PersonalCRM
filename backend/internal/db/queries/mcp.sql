-- MCP server queries: agents, credentials, the call log and the change log.
-- repository.MCPRepository is their only caller. mcp_call and mcp_change are
-- insert-only: no query here updates or deletes them.

-- name: InsertMCPAgent :one
-- ON CONFLICT DO NOTHING turns a taken name into no row, which the repository
-- reports as db.ErrDuplicate. A NULL grants array, a Go nil slice, stores as
-- no grants.
INSERT INTO mcp_agent (name, grants)
VALUES (sqlc.arg(name), COALESCE(sqlc.arg(grants)::text[], '{}'))
ON CONFLICT (name) DO NOTHING
RETURNING *;

-- name: GetMCPAgentByName :one
SELECT * FROM mcp_agent WHERE name = sqlc.arg(name);

-- name: ListMCPAgents :many
SELECT * FROM mcp_agent ORDER BY name;

-- name: SetMCPAgentGrants :one
-- A NULL grants array, a Go nil slice, stores as no grants.
UPDATE mcp_agent SET grants = COALESCE(sqlc.arg(grants)::text[], '{}')
WHERE id = sqlc.arg(id)
RETURNING id;

-- name: RevokeMCPAgent :one
-- A second revocation keeps the first revocation's time.
UPDATE mcp_agent SET revoked_at = COALESCE(revoked_at, sqlc.arg(revoked_at))
WHERE id = sqlc.arg(id)
RETURNING id;

-- name: InsertMCPCredential :one
-- Inserts nothing, and so returns no row, when the agent does not exist.
INSERT INTO mcp_credential (id, agent_id, secret_sha256)
SELECT sqlc.arg(id), a.id, sqlc.arg(secret_sha256)
FROM mcp_agent a
WHERE a.id = sqlc.arg(agent_id)
RETURNING id;

-- name: RevokeMCPAgentCredentials :exec
-- Revokes every unrevoked credential of the agent.
UPDATE mcp_credential SET revoked_at = sqlc.arg(revoked_at)
WHERE agent_id = sqlc.arg(agent_id)
  AND revoked_at IS NULL;

-- name: ListMCPCredentials :many
-- Every credential of every agent, without the secret's digest.
SELECT id, agent_id, created_at, revoked_at
FROM mcp_credential
ORDER BY agent_id, created_at, id;

-- name: GetMCPCredentialForAuth :one
SELECT
    sqlc.embed(c),
    sqlc.embed(a)
FROM mcp_credential c
JOIN mcp_agent a ON a.id = c.agent_id
WHERE c.id = sqlc.arg(id);

-- name: AcquireMCPRequestLock :exec
-- The transaction-scoped advisory lock keyed mcp_request:<agent id>:<request
-- id>. hashtextextended folds the key into the bigint lock space; a hash
-- collision only serializes two unrelated keys.
SELECT pg_advisory_xact_lock(hashtextextended(
    'mcp_request:' || sqlc.arg(agent_id)::uuid::text || ':' || sqlc.arg(request_id)::text, 0));

-- name: FindMCPOKCall :one
-- The top-level ok row that owns an agent's request id.
SELECT * FROM mcp_call
WHERE agent_id = sqlc.arg(agent_id)
  AND request_id = sqlc.arg(request_id)::text
  AND outcome = 'ok'
  AND parent_call_id IS NULL;

-- name: InsertMCPCall :exec
INSERT INTO mcp_call (
    id, agent_id, credential_id, tool, intent, arguments, request_id,
    arguments_sha256, outcome, error_code, replay_of, parent_call_id, result,
    duration_ms, reverts
) VALUES (
    sqlc.arg(id), sqlc.arg(agent_id), sqlc.arg(credential_id), sqlc.arg(tool),
    sqlc.narg(intent), sqlc.narg(arguments), sqlc.narg(request_id),
    sqlc.narg(arguments_sha256), sqlc.arg(outcome), sqlc.narg(error_code),
    sqlc.narg(replay_of), sqlc.narg(parent_call_id), sqlc.narg(result),
    sqlc.arg(duration_ms), sqlc.narg(reverts)
);

-- name: ListMCPTopLevelCallsByRequest :many
-- Every top-level row of an agent's request id, ok or not, in the order they
-- were written.
SELECT * FROM mcp_call
WHERE agent_id = sqlc.arg(agent_id)
  AND request_id = sqlc.arg(request_id)::text
  AND parent_call_id IS NULL
ORDER BY seq;

-- name: FindMCPRevertOf :one
-- The revert_call row that reversed the call, when one did.
SELECT * FROM mcp_call WHERE reverts = sqlc.arg(call_id)::uuid;

-- name: InsertMCPChange :exec
-- A NULL previous or current, a Go nil json.RawMessage, stores as the JSON
-- null, as encoding/json marshals a nil json.RawMessage.
INSERT INTO mcp_change (call_id, entity, entity_id, field, previous, current)
VALUES (
    sqlc.arg(call_id), sqlc.arg(entity), sqlc.arg(entity_id), sqlc.arg(field),
    COALESCE(sqlc.arg(previous)::jsonb, 'null'), COALESCE(sqlc.arg(current)::jsonb, 'null')
);

-- name: ListMCPCalls :many
-- Top-level calls, newest first, keyset-paged by (created_at, id). A NULL
-- filter matches every row. feedback true selects send_feedback calls and
-- false excludes them.
SELECT * FROM mcp_call
WHERE parent_call_id IS NULL
  AND (sqlc.narg(agent_id)::uuid IS NULL OR agent_id = sqlc.narg(agent_id)::uuid)
  AND (sqlc.narg(tool)::text IS NULL OR tool = sqlc.narg(tool)::text)
  AND (sqlc.narg(outcome)::text IS NULL OR outcome = sqlc.narg(outcome)::text)
  AND (sqlc.narg(feedback)::boolean IS NULL OR (tool = 'send_feedback') = sqlc.narg(feedback)::boolean)
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit);

-- name: GetMCPCall :one
SELECT * FROM mcp_call WHERE id = sqlc.arg(id);

-- name: ListMCPCallChildren :many
-- The child rows of the given calls, in the order their batches inserted them.
SELECT * FROM mcp_call
WHERE parent_call_id = ANY(sqlc.arg(parent_ids)::uuid[])
ORDER BY seq;

-- name: ListMCPChanges :many
-- The change rows of the given calls, in the order they were recorded.
SELECT * FROM mcp_change
WHERE call_id = ANY(sqlc.arg(call_ids)::uuid[])
ORDER BY seq;

-- name: AcquireMCPResearchLock :exec
-- The transaction-scoped advisory lock keyed mcp_research, which serializes
-- research submissions from their lookup to their commit. A call takes it
-- after its request-id lock.
SELECT pg_advisory_xact_lock(hashtextextended('mcp_research', 0));
