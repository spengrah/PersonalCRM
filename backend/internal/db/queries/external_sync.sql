-- External Sync State Queries

-- name: GetSyncState :one
SELECT * FROM external_sync_state
WHERE id = $1;

-- name: GetSyncStateBySource :one
SELECT * FROM external_sync_state
WHERE source = $1 AND COALESCE(account_id, '') = COALESCE($2, '');

-- name: ListSyncStates :many
SELECT * FROM external_sync_state
ORDER BY source, account_id;

-- name: ListEnabledSyncStates :many
SELECT * FROM external_sync_state
WHERE enabled = TRUE AND status != 'disabled'
ORDER BY source, account_id;

-- name: ListEnabledSyncStatesBySource :many
SELECT * FROM external_sync_state
WHERE source = @source
  AND enabled = TRUE
  AND status != 'disabled'
ORDER BY account_id;

-- name: ListDueSyncStates :many
-- The 'syncing' status value stays in the CHECK constraint for
-- down-migration safety but is no longer written by any code path.
-- River job state (available/running/completed/retryable) is the
-- source of truth for "in-flight" — this query only needs to filter
-- out 'disabled' rows whose next_sync_at has come due.
SELECT * FROM external_sync_state
WHERE enabled = TRUE
  AND status != 'disabled'
  AND (next_sync_at IS NULL OR next_sync_at <= $1)
ORDER BY next_sync_at ASC NULLS FIRST;

-- name: AbandonRunningLogsForState :exec
-- Called at the start of a retry attempt: marks any pre-existing 'running'
-- log row for this sync_state as 'abandoned' so that the new retry attempt
-- can insert a fresh log row without leaving orphan 'running' rows behind.
-- Requires migration 037 (widens the status CHECK).
UPDATE external_sync_log
SET completed_at = @completed_at::timestamptz,
    status = 'abandoned',
    error_message = 'abandoned by retry; worker did not finish'
WHERE sync_state_id = @sync_state_id AND status = 'running';

-- name: CountInFlightSyncJobs :one
-- Counts river_job rows that represent an in-flight SyncProviderAccountJob
-- for the given (source, account_id). Used by
-- EnqueueAccountSyncIfNotInFlight as a pre-insert dedup check inside the
-- advisory-lock transaction. The args->>'source' and args->>'account_id'
-- JSONB paths match the struct tags on scheduler.SyncProviderAccountArgs;
-- TestSyncProviderAccountArgs_JSONContract guards the key names.
SELECT COUNT(*) FROM river_job
WHERE kind = 'sync_provider_account'
  AND state IN ('available', 'pending', 'running', 'retryable', 'scheduled')
  AND (args->>'source') = sqlc.arg('source')::text
  AND COALESCE(args->>'account_id', '') = COALESCE(sqlc.narg('account_id')::text, '');

-- name: CreateSyncState :one
INSERT INTO external_sync_state (
    source,
    account_id,
    enabled,
    status,
    strategy,
    next_sync_at,
    metadata
) VALUES (
    @source,
    @account_id,
    @enabled,
    COALESCE(@status, 'idle'),
    COALESCE(@strategy, 'contact_driven'),
    @next_sync_at,
    COALESCE(@metadata::jsonb, '{}'::jsonb)
) RETURNING *;

-- name: UpdateSyncStateStatus :one
UPDATE external_sync_state
SET status = $2,
    error_message = CASE WHEN $2 = 'error' THEN $3 ELSE NULL END,
    error_count = CASE WHEN $2 = 'error' THEN error_count + 1 ELSE 0 END,
    last_sync_at = NOW(),
    updated_at = NOW()
WHERE id = $1
RETURNING *;

-- name: UpdateSyncStateFailure :one
-- Records a failed sync and the time to retry it in one statement. The retry
-- waits 1 minute after a first failure, 5 minutes after a second, 30 minutes
-- after a third and 1 hour after every later one. SET reads error_count from
-- the row version it updates, so the backoff step and the new count come
-- from one version even when another write reset the count during the sync.
-- next_sync_at is the one retry schedule for a failed sync, which the
-- scheduler tick reads.
UPDATE external_sync_state
SET status = 'error',
    error_message = @error_message,
    error_count = error_count + 1,
    last_sync_at = @failed_at,
    next_sync_at = sqlc.arg(failed_at)::timestamptz + CASE error_count
        WHEN 0 THEN INTERVAL '1 minute'
        WHEN 1 THEN INTERVAL '5 minutes'
        WHEN 2 THEN INTERVAL '30 minutes'
        ELSE INTERVAL '1 hour'
    END,
    updated_at = NOW()
WHERE id = @id
RETURNING *;

-- name: UpdateSyncStateSuccess :one
UPDATE external_sync_state
SET status = 'idle',
    last_sync_at = NOW(),
    last_successful_sync_at = NOW(),
    next_sync_at = $2,
    sync_cursor = $3,
    error_message = NULL,
    error_count = 0,
    updated_at = NOW()
WHERE id = $1
RETURNING *;

-- name: UpdateSyncStateNextSync :exec
UPDATE external_sync_state
SET next_sync_at = $2,
    updated_at = NOW()
WHERE id = $1;

-- name: UpdateSyncStateEnabled :one
UPDATE external_sync_state
SET enabled = $2,
    status = CASE WHEN $2 = FALSE THEN 'disabled' ELSE 'idle' END,
    updated_at = NOW()
WHERE id = $1
RETURNING *;

-- name: UpdateSyncStateCursor :exec
UPDATE external_sync_state
SET sync_cursor = $2,
    updated_at = NOW()
WHERE id = $1;

-- name: ResetSyncStateBackfillCursor :one
UPDATE external_sync_state
SET sync_cursor = @sync_cursor,
    next_sync_at = @next_sync_at,
    status = 'idle',
    error_message = NULL,
    error_count = 0,
    updated_at = NOW()
WHERE id = @id
RETURNING *;

-- name: UpdateSyncStateMetadata :one
UPDATE external_sync_state
SET metadata = $2,
    updated_at = NOW()
WHERE id = $1
RETURNING *;

-- name: SetSyncStateMetadataKey :one
-- Sets one metadata key and keeps every other key the row holds when the
-- statement runs, so writers of different keys cannot erase each other.
UPDATE external_sync_state
SET metadata = COALESCE(metadata, '{}'::jsonb) || jsonb_build_object(@key::text, @value::jsonb),
    updated_at = NOW()
WHERE id = @id
RETURNING *;

-- name: DeleteSyncStateMetadataKey :one
-- Removes one metadata key and keeps every other key the row holds when the
-- statement runs.
UPDATE external_sync_state
SET metadata = COALESCE(metadata, '{}'::jsonb) - @key::text,
    updated_at = NOW()
WHERE id = @id
RETURNING *;

-- name: MarkSyncStateTerminal :one
-- Records a manager-driven source's permanent-disconnect decision: the durable
-- terminal metadata AND the error status, in one statement.
--
-- They cannot be two writes. The staleness watchdog opens an immediate breach
-- only for a row that is BOTH status='error' and carries a terminal reason, so
-- a metadata write that landed while the status write failed would leave a row
-- that is durably terminal and permanently invisible.
UPDATE external_sync_state
SET status = 'error',
    error_message = $2,
    error_count = error_count + 1,
    metadata = $3,
    last_sync_at = NOW(),
    updated_at = NOW()
WHERE id = $1
RETURNING *;

-- name: DeleteSyncState :exec
DELETE FROM external_sync_state
WHERE id = $1;

-- name: DeleteSyncStatesByAccountID :exec
DELETE FROM external_sync_state
WHERE account_id IS NOT NULL AND account_id = $1;

-- Mac-daemon push-cursor queries (see backend/internal/repository/mac_host.go).
-- Cursors for push providers live in external_sync_state keyed by
-- (source, account_id) where account_id = mac_host.id. cursor_epoch is
-- read from mac_host (see GetMacHostCursorEpoch) — the row lock there
-- serializes concurrent commits for the same host.

-- name: GetMacHostSyncState :one
-- Returns the push-cursor row for (source, host_id). The handler treats
-- db.ErrNotFound as "no cursor committed yet" and surfaces an empty
-- cursor + the host's current cursor_epoch.
SELECT * FROM external_sync_state
WHERE source = @source
  AND COALESCE(account_id, '') = @account_id::text
  AND strategy = 'push';

-- name: InsertMacHostSyncCursor :one
-- First-commit insert path. ON CONFLICT DO NOTHING handles the
-- concurrent-first-write race: the loser gets zero rows, re-reads the
-- now-committed state, and surfaces ErrCursorBaseMismatch with the
-- winner's cursor. backfill_complete is stored as a JSONB key on the
-- metadata column — see the cursor wire contract in the handler.
INSERT INTO external_sync_state
    (source, account_id, enabled, status, strategy, sync_cursor, next_sync_at, metadata)
VALUES (
    @source, @account_id, TRUE, 'idle', 'push', @new_cursor, NULL,
    jsonb_build_object('backfill_complete', @backfill_complete::boolean)
)
ON CONFLICT (source, COALESCE(account_id, '')) DO NOTHING
RETURNING id, sync_cursor, metadata;

-- name: UpdateMacHostSyncCursor :one
-- CAS-style update: only updates when sync_cursor matches base_cursor.
-- Zero rows returned means another writer slipped in between the
-- planning read and this update; the caller re-reads and surfaces 409.
-- metadata.backfill_complete is rewritten on every successful commit.
UPDATE external_sync_state
SET sync_cursor = @new_cursor,
    metadata    = jsonb_set(
        COALESCE(metadata, '{}'::jsonb),
        '{backfill_complete}',
        to_jsonb(@backfill_complete::boolean),
        TRUE
    ),
    updated_at  = NOW()
WHERE id = @id
  AND COALESCE(sync_cursor, '') = @base_cursor::text
RETURNING id, sync_cursor, metadata;

-- name: DeleteMacHostSyncStates :execrows
-- Cascade-on-revoke: when a host is uninstalled, drop its push-cursor
-- rows. Filters by strategy='push' so OAuth-driven rows that happen to
-- share an account_id string can never be deleted by this path (defence
-- in depth; account_id collisions between Mac UUIDs and OAuth account
-- emails are not possible by format but the explicit strategy filter
-- locks the contract).
DELETE FROM external_sync_state
WHERE strategy = 'push' AND COALESCE(account_id, '') = @account_id::text;

-- External Sync Log Queries

-- name: CreateSyncLog :one
-- started_at and completed_at are stamped by the caller from the app clock
-- (accelerated.GetCurrentTime()), never SQL NOW(): the sync_log_trim cutoff is
-- computed on the app clock, and under time acceleration a NOW()-stamped row
-- would look weeks old the moment it was written. created_at keeps its
-- database default; nothing reads it against the app clock.
INSERT INTO external_sync_log (
    sync_state_id,
    source,
    account_id,
    status,
    started_at
) VALUES (
    @sync_state_id,
    @source,
    @account_id,
    'running',
    @started_at::timestamptz
) RETURNING *;

-- name: CompleteSyncLog :one
UPDATE external_sync_log
SET completed_at = @completed_at::timestamptz,
    status = @status,
    items_processed = @items_processed,
    items_matched = @items_matched,
    items_created = @items_created,
    error_message = @error_message
WHERE id = @id
RETURNING *;

-- name: GetSyncLog :one
SELECT * FROM external_sync_log
WHERE id = $1;

-- name: ListSyncLogsByState :many
SELECT * FROM external_sync_log
WHERE sync_state_id = $1
ORDER BY started_at DESC
LIMIT $2 OFFSET $3;

-- name: ListRecentSyncLogs :many
SELECT * FROM external_sync_log
ORDER BY started_at DESC
LIMIT $1;

-- name: CountSyncLogsByState :one
SELECT COUNT(*) FROM external_sync_log
WHERE sync_state_id = $1;

-- name: DeleteOldSyncLogs :execrows
-- Housekeeping DELETE run by the sync_log_trim periodic worker. Cutoff is
-- accelerated-now minus the retention window, computed by the caller (NOT SQL
-- NOW()). Filters on started_at, which is indexed (idx_external_sync_log_started_at).
DELETE FROM external_sync_log
WHERE started_at < @cutoff::timestamptz;

-- name: SetSyncLogStartedAtForTest :exec
-- Test-only: backdates a log row's started_at so retention tests can plant rows
-- older than the cutoff without driving the real write path (which always
-- stamps the current app-clock time). Production code must never call this.
UPDATE external_sync_log
SET started_at = @started_at
WHERE id = @id;

-- name: SetSyncStateFreshnessForTest :exec
-- Test-only: stamps the freshness/error columns of an external_sync_state
-- row directly so staleness-watchdog tests can plant past
-- last_successful_sync_at / error_count values without driving the real
-- sync write path (which always uses NOW()). Production code must never call
-- this — the scheduler + provider sync are the only legitimate writers.
UPDATE external_sync_state
SET status = @status,
    last_sync_at = @last_sync_at,
    last_successful_sync_at = @last_successful_sync_at,
    error_count = @error_count,
    error_message = @error_message
WHERE id = @id;
