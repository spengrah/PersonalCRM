package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"personal-crm/backend/internal/accelerated"
	"time"

	"personal-crm/backend/internal/db"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// SyncStateMetadataTerminalReason is the external_sync_state.metadata key a
// manager-driven source writes when its connection ends permanently — unlinked
// from the phone, session replaced, client too old, temporarily banned.
//
// It lives here rather than in the owning integration because two packages read
// it: the integration that writes it, and the staleness watchdog, which treats
// a row carrying one as an immediate breach. A terminal reason is not a
// transient error streak — the connection will not come back without user
// action, and the integration deliberately stops writing errors once it is set.
const SyncStateMetadataTerminalReason = "terminal_reason"

// SyncStateTerminalReason reads the terminal reason off a sync state's metadata.
// The bool reports whether one is present and non-empty.
func SyncStateTerminalReason(st SyncState) (string, bool) {
	reason, ok := st.Metadata[SyncStateMetadataTerminalReason].(string)
	if !ok || reason == "" {
		return "", false
	}
	return reason, true
}

// SyncStatus represents the status of a sync source. The legacy
// 'syncing' status value is no longer written by any Go code path —
// river_job state (available / running / completed / retryable) is the
// source of truth for "in-flight". The CHECK value remains in the
// schema and the ListDueSyncStates query still tolerates it on read so
// any historical row surfaces on the next scheduler tick. New code
// MUST NOT write 'syncing'.
type SyncStatus string

const (
	SyncStatusIdle     SyncStatus = "idle"
	SyncStatusError    SyncStatus = "error"
	SyncStatusDisabled SyncStatus = "disabled"
)

// DueAccount identifies a (source, account_id) pair whose sync is due.
// Returned by ListDueAccounts; consumed by the scheduler tick worker.
// Lives in the repository package so the worker package can depend on
// it without the repository depending on the worker (which would cause
// an import cycle).
type DueAccount struct {
	Source    string
	AccountID *string
}

// JobEnqueuer is the minimal *river.Client surface the repository needs
// to enqueue a job within a caller-supplied pgx.Tx. *river.Client[pgx.Tx]
// satisfies this via its InsertTx method. Tests can substitute a fake.
//
// Note: the repository does NOT construct concrete job-arg types. It
// accepts an opaque river.JobArgs value from the caller (see
// EnqueueAccountSyncIfNotInFlight's signature). That keeps the
// worker/args package a top-level dependency — the repository doesn't
// import scheduler.
type JobEnqueuer interface {
	InsertTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error)
}

// SyncStrategy represents how a source syncs data
type SyncStrategy string

const (
	SyncStrategyContactDriven SyncStrategy = "contact_driven"
	SyncStrategyFetchAll      SyncStrategy = "fetch_all"
	SyncStrategyFetchFiltered SyncStrategy = "fetch_filtered"
	// SyncStrategyPush is used by Mac-daemon push providers (Messages,
	// iCloud Contacts; readers ship in later PRs). Push-strategy rows are
	// not polled by the scheduler — the service layer skips them at the
	// ListDueAccounts boundary.
	SyncStrategyPush SyncStrategy = "push"
)

// SyncState represents the current state of a sync source
type SyncState struct {
	ID                   uuid.UUID      `json:"id"`
	Source               string         `json:"source"`
	AccountID            *string        `json:"account_id,omitempty"`
	Enabled              bool           `json:"enabled"`
	Status               SyncStatus     `json:"status"`
	Strategy             SyncStrategy   `json:"strategy"`
	LastSyncAt           *time.Time     `json:"last_sync_at,omitempty"`
	LastSuccessfulSyncAt *time.Time     `json:"last_successful_sync_at,omitempty"`
	NextSyncAt           *time.Time     `json:"next_sync_at,omitempty"`
	SyncCursor           *string        `json:"sync_cursor,omitempty"`
	ErrorMessage         *string        `json:"error_message,omitempty"`
	ErrorCount           int32          `json:"error_count"`
	Metadata             map[string]any `json:"metadata,omitempty"`
	CreatedAt            time.Time      `json:"created_at"`
	UpdatedAt            time.Time      `json:"updated_at"`
}

// SyncLog represents a sync run audit log entry
type SyncLog struct {
	ID             uuid.UUID  `json:"id"`
	SyncStateID    uuid.UUID  `json:"sync_state_id"`
	Source         string     `json:"source"`
	AccountID      *string    `json:"account_id,omitempty"`
	StartedAt      time.Time  `json:"started_at"`
	CompletedAt    *time.Time `json:"completed_at,omitempty"`
	Status         string     `json:"status"`
	ItemsProcessed int32      `json:"items_processed"`
	ItemsMatched   int32      `json:"items_matched"`
	ItemsCreated   int32      `json:"items_created"`
	ErrorMessage   *string    `json:"error_message,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
}

// CreateSyncStateRequest holds parameters for creating a sync state
type CreateSyncStateRequest struct {
	Source     string         `json:"source"`
	AccountID  *string        `json:"account_id,omitempty"`
	Enabled    bool           `json:"enabled"`
	Status     SyncStatus     `json:"status,omitempty"`
	Strategy   SyncStrategy   `json:"strategy,omitempty"`
	NextSyncAt *time.Time     `json:"next_sync_at,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

// SyncRepository handles sync state and log persistence
type SyncRepository struct {
	queries db.Querier
	// pool is only required by repository methods that need to open an
	// explicit pgx.Tx (currently EnqueueAccountSyncIfNotInFlight). It is
	// populated by NewSyncRepositoryWithPool; NewSyncRepository keeps it
	// nil for call sites that don't need the transactional helpers.
	pool *pgxpool.Pool
}

// NewSyncRepository creates a new sync repository without a pool. Callers
// that need EnqueueAccountSyncIfNotInFlight must use
// NewSyncRepositoryWithPool instead.
func NewSyncRepository(queries db.Querier) *SyncRepository {
	return &SyncRepository{queries: queries}
}

// NewSyncRepositoryWithPool creates a new sync repository wired with a
// pgxpool reference so transactional helpers (e.g.,
// EnqueueAccountSyncIfNotInFlight) can open a pgx.Tx on the shared pool.
func NewSyncRepositoryWithPool(queries db.Querier, pool *pgxpool.Pool) *SyncRepository {
	return &SyncRepository{queries: queries, pool: pool}
}

// convertDbSyncState converts a database sync state to a repository sync state
func convertDbSyncState(dbState *db.ExternalSyncState) SyncState {
	state := SyncState{
		Source:     dbState.Source,
		Enabled:    dbState.Enabled,
		Status:     SyncStatus(dbState.Status),
		Strategy:   SyncStrategy(dbState.Strategy),
		ErrorCount: dbState.ErrorCount,
	}

	// Convert UUID
	state.ID = dbState.ID

	// Convert timestamps
	if dbState.CreatedAt != nil {
		state.CreatedAt = *dbState.CreatedAt
	}
	if dbState.UpdatedAt != nil {
		state.UpdatedAt = *dbState.UpdatedAt
	}
	state.LastSyncAt = dbState.LastSyncAt
	state.LastSuccessfulSyncAt = dbState.LastSuccessfulSyncAt
	state.NextSyncAt = dbState.NextSyncAt

	// Convert nullable fields
	state.AccountID = dbState.AccountID
	state.SyncCursor = dbState.SyncCursor
	state.ErrorMessage = dbState.ErrorMessage

	// Convert JSONB metadata
	if len(dbState.Metadata) > 0 {
		var metadata map[string]any
		if err := json.Unmarshal(dbState.Metadata, &metadata); err == nil {
			state.Metadata = metadata
		}
	}

	return state
}

// convertDbSyncLog converts a database sync log to a repository sync log
func convertDbSyncLog(dbLog *db.ExternalSyncLog) SyncLog {
	log := SyncLog{
		Source: dbLog.Source,
		Status: dbLog.Status,
	}

	// Convert UUIDs
	log.ID = dbLog.ID
	log.SyncStateID = dbLog.SyncStateID

	// Convert timestamps
	log.StartedAt = dbLog.StartedAt
	log.CompletedAt = dbLog.CompletedAt
	if dbLog.CreatedAt != nil {
		log.CreatedAt = *dbLog.CreatedAt
	}

	// Convert nullable int fields
	if dbLog.ItemsProcessed != nil {
		log.ItemsProcessed = *dbLog.ItemsProcessed
	}
	if dbLog.ItemsMatched != nil {
		log.ItemsMatched = *dbLog.ItemsMatched
	}
	if dbLog.ItemsCreated != nil {
		log.ItemsCreated = *dbLog.ItemsCreated
	}

	// Convert nullable fields
	log.AccountID = dbLog.AccountID
	log.ErrorMessage = dbLog.ErrorMessage

	return log
}

// GetSyncState retrieves a sync state by ID
func (r *SyncRepository) GetSyncState(ctx context.Context, id uuid.UUID) (*SyncState, error) {
	dbState, err := r.queries.GetSyncState(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, err
	}

	state := convertDbSyncState(dbState)
	return &state, nil
}

// GetSyncStateBySource retrieves a sync state by source and account ID
func (r *SyncRepository) GetSyncStateBySource(ctx context.Context, source string, accountID *string) (*SyncState, error) {
	dbState, err := r.queries.GetSyncStateBySource(ctx, db.GetSyncStateBySourceParams{
		Source:    source,
		AccountID: accountID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, err
	}

	state := convertDbSyncState(dbState)
	return &state, nil
}

// ListSyncStates retrieves all sync states
func (r *SyncRepository) ListSyncStates(ctx context.Context) ([]SyncState, error) {
	dbStates, err := r.queries.ListSyncStates(ctx)
	if err != nil {
		return nil, err
	}

	states := make([]SyncState, len(dbStates))
	for i, dbState := range dbStates {
		states[i] = convertDbSyncState(dbState)
	}

	return states, nil
}

// ListEnabledSyncStates retrieves all enabled sync states
func (r *SyncRepository) ListEnabledSyncStates(ctx context.Context) ([]SyncState, error) {
	dbStates, err := r.queries.ListEnabledSyncStates(ctx)
	if err != nil {
		return nil, err
	}

	states := make([]SyncState, len(dbStates))
	for i, dbState := range dbStates {
		states[i] = convertDbSyncState(dbState)
	}

	return states, nil
}

// ListEnabledSyncStatesBySource retrieves enabled sync states for one source.
func (r *SyncRepository) ListEnabledSyncStatesBySource(ctx context.Context, source string) ([]SyncState, error) {
	dbStates, err := r.queries.ListEnabledSyncStatesBySource(ctx, source)
	if err != nil {
		return nil, err
	}

	states := make([]SyncState, len(dbStates))
	for i, dbState := range dbStates {
		states[i] = convertDbSyncState(dbState)
	}

	return states, nil
}

// ListDueSyncStates retrieves sync states that are due for syncing
func (r *SyncRepository) ListDueSyncStates(ctx context.Context, now time.Time) ([]SyncState, error) {
	dbStates, err := r.queries.ListDueSyncStates(ctx, &now)
	if err != nil {
		return nil, err
	}

	states := make([]SyncState, len(dbStates))
	for i, dbState := range dbStates {
		states[i] = convertDbSyncState(dbState)
	}

	return states, nil
}

// CreateSyncState creates a new sync state
func (r *SyncRepository) CreateSyncState(ctx context.Context, req CreateSyncStateRequest) (*SyncState, error) {
	// Set defaults
	status := req.Status
	if status == "" {
		status = SyncStatusIdle
	}
	strategy := req.Strategy
	if strategy == "" {
		strategy = SyncStrategyContactDriven
	}

	// Convert metadata to JSON
	var metadataBytes []byte
	if req.Metadata != nil {
		var err error
		metadataBytes, err = json.Marshal(req.Metadata)
		if err != nil {
			return nil, err
		}
	}

	dbState, err := r.queries.CreateSyncState(ctx, db.CreateSyncStateParams{
		Source:     req.Source,
		AccountID:  req.AccountID,
		Enabled:    req.Enabled,
		Status:     string(status),
		Strategy:   string(strategy),
		NextSyncAt: req.NextSyncAt,
		Metadata:   metadataBytes,
	})
	if err != nil {
		return nil, err
	}

	state := convertDbSyncState(dbState)
	return &state, nil
}

// UpdateSyncStateStatus updates the status of a sync state
func (r *SyncRepository) UpdateSyncStateStatus(ctx context.Context, id uuid.UUID, status SyncStatus, errorMessage *string) (*SyncState, error) {
	dbState, err := r.queries.UpdateSyncStateStatus(ctx, db.UpdateSyncStateStatusParams{
		ID:           id,
		Status:       string(status),
		ErrorMessage: errorMessage,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, err
	}

	state := convertDbSyncState(dbState)
	return &state, nil
}

// UpdateSyncStateFailure records a failed sync in one write: status error,
// the message, error_count + 1, last_sync_at = failedAt, and next_sync_at =
// failedAt plus the backoff step for the row's error_count before this
// failure. The returned state carries the saved next_sync_at.
func (r *SyncRepository) UpdateSyncStateFailure(ctx context.Context, id uuid.UUID, errorMessage string, failedAt time.Time) (*SyncState, error) {
	dbState, err := r.queries.UpdateSyncStateFailure(ctx, db.UpdateSyncStateFailureParams{
		ID:           id,
		ErrorMessage: &errorMessage,
		FailedAt:     &failedAt,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, err
	}

	state := convertDbSyncState(dbState)
	return &state, nil
}

// UpdateSyncStateSuccess updates a sync state after a successful sync
func (r *SyncRepository) UpdateSyncStateSuccess(ctx context.Context, id uuid.UUID, nextSyncAt time.Time, cursor *string) (*SyncState, error) {
	dbState, err := r.queries.UpdateSyncStateSuccess(ctx, db.UpdateSyncStateSuccessParams{
		ID:         id,
		NextSyncAt: &nextSyncAt,
		SyncCursor: cursor,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, err
	}

	state := convertDbSyncState(dbState)
	return &state, nil
}

// ResetSyncStateBackfillCursor rewinds a sync state's cursor and marks it due.
func (r *SyncRepository) ResetSyncStateBackfillCursor(ctx context.Context, id uuid.UUID, cursor string, nextSyncAt time.Time) (*SyncState, error) {
	dbState, err := r.queries.ResetSyncStateBackfillCursor(ctx, db.ResetSyncStateBackfillCursorParams{
		ID:         id,
		SyncCursor: &cursor,
		NextSyncAt: &nextSyncAt,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, err
	}

	state := convertDbSyncState(dbState)
	return &state, nil
}

// UpdateSyncStateEnabled enables or disables a sync state
func (r *SyncRepository) UpdateSyncStateEnabled(ctx context.Context, id uuid.UUID, enabled bool) (*SyncState, error) {
	dbState, err := r.queries.UpdateSyncStateEnabled(ctx, db.UpdateSyncStateEnabledParams{
		ID:      id,
		Enabled: enabled,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, err
	}

	state := convertDbSyncState(dbState)
	return &state, nil
}

// DeleteSyncState deletes a sync state
func (r *SyncRepository) DeleteSyncState(ctx context.Context, id uuid.UUID) error {
	return r.queries.DeleteSyncState(ctx, id)
}

// DeleteSyncStatesByAccountID deletes all sync states for a specific account
func (r *SyncRepository) DeleteSyncStatesByAccountID(ctx context.Context, accountID string) error {
	return r.queries.DeleteSyncStatesByAccountID(ctx, &accountID)
}

// UpdateSyncStateMetadata updates just the metadata field of a sync state
func (r *SyncRepository) UpdateSyncStateMetadata(ctx context.Context, id uuid.UUID, metadata map[string]any) (*SyncState, error) {
	var metadataBytes []byte
	if metadata != nil {
		var err error
		metadataBytes, err = json.Marshal(metadata)
		if err != nil {
			return nil, err
		}
	}

	dbState, err := r.queries.UpdateSyncStateMetadata(ctx, db.UpdateSyncStateMetadataParams{
		ID:       id,
		Metadata: metadataBytes,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, err
	}

	state := convertDbSyncState(dbState)
	return &state, nil
}

// SetSyncStateMetadataKey sets metadata[key] to value in one statement, keeping
// every other key the row holds when the statement runs. Unlike
// UpdateSyncStateMetadata, two writers of different keys cannot erase each
// other's key.
func (r *SyncRepository) SetSyncStateMetadataKey(ctx context.Context, id uuid.UUID, key string, value any) (*SyncState, error) {
	valueBytes, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	dbState, err := r.queries.SetSyncStateMetadataKey(ctx, db.SetSyncStateMetadataKeyParams{
		ID:    id,
		Key:   key,
		Value: valueBytes,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, err
	}
	state := convertDbSyncState(dbState)
	return &state, nil
}

// DeleteSyncStateMetadataKey removes metadata[key] in one statement, keeping
// every other key the row holds when the statement runs.
func (r *SyncRepository) DeleteSyncStateMetadataKey(ctx context.Context, id uuid.UUID, key string) (*SyncState, error) {
	dbState, err := r.queries.DeleteSyncStateMetadataKey(ctx, db.DeleteSyncStateMetadataKeyParams{
		ID:  id,
		Key: key,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, err
	}
	state := convertDbSyncState(dbState)
	return &state, nil
}

// MarkSyncStateTerminal records a manager-driven source's permanent-disconnect
// decision — the durable terminal metadata and the error status the staleness
// watchdog reads — as a single write.
//
// It is deliberately not expressible as UpdateSyncStateStatus followed by
// UpdateSyncStateMetadata: the watchdog opens an immediate breach only for a row
// that is both in error and carries a terminal reason, so a failure between two
// writes would leave a row that is durably terminal and permanently invisible.
func (r *SyncRepository) MarkSyncStateTerminal(ctx context.Context, id uuid.UUID, reason string, metadata map[string]any) (*SyncState, error) {
	var metadataBytes []byte
	if metadata != nil {
		var err error
		metadataBytes, err = json.Marshal(metadata)
		if err != nil {
			return nil, err
		}
	}

	dbState, err := r.queries.MarkSyncStateTerminal(ctx, db.MarkSyncStateTerminalParams{
		ID:           id,
		ErrorMessage: &reason,
		Metadata:     metadataBytes,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, err
	}

	state := convertDbSyncState(dbState)
	return &state, nil
}

// CreateSyncLog opens a 'running' log row for a sync run. The row carries only
// per-run counters and status; provider metadata lives solely on the state row.
func (r *SyncRepository) CreateSyncLog(ctx context.Context, state *SyncState) (*SyncLog, error) {
	dbLog, err := r.queries.CreateSyncLog(ctx, db.CreateSyncLogParams{
		SyncStateID: state.ID,
		Source:      state.Source,
		AccountID:   state.AccountID,
		StartedAt:   accelerated.GetCurrentTime(),
	})
	if err != nil {
		return nil, err
	}

	log := convertDbSyncLog(dbLog)
	return &log, nil
}

// CompleteSyncLogResult contains the result data for completing a sync log
type CompleteSyncLogResult struct {
	Status         string
	ItemsProcessed int32
	ItemsMatched   int32
	ItemsCreated   int32
	ErrorMessage   *string
}

// CompleteSyncLog completes a sync log entry
func (r *SyncRepository) CompleteSyncLog(ctx context.Context, logID uuid.UUID, result CompleteSyncLogResult) (*SyncLog, error) {
	dbLog, err := r.queries.CompleteSyncLog(ctx, db.CompleteSyncLogParams{
		ID:             logID,
		CompletedAt:    accelerated.GetCurrentTime(),
		Status:         result.Status,
		ItemsProcessed: &result.ItemsProcessed,
		ItemsMatched:   &result.ItemsMatched,
		ItemsCreated:   &result.ItemsCreated,
		ErrorMessage:   result.ErrorMessage,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, err
	}

	log := convertDbSyncLog(dbLog)
	return &log, nil
}

// GetSyncLog retrieves a sync log by ID
func (r *SyncRepository) GetSyncLog(ctx context.Context, id uuid.UUID) (*SyncLog, error) {
	dbLog, err := r.queries.GetSyncLog(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, err
	}

	log := convertDbSyncLog(dbLog)
	return &log, nil
}

// ListSyncLogsByState retrieves sync logs for a specific state
func (r *SyncRepository) ListSyncLogsByState(ctx context.Context, stateID uuid.UUID, limit, offset int32) ([]SyncLog, error) {
	dbLogs, err := r.queries.ListSyncLogsByState(ctx, db.ListSyncLogsByStateParams{
		SyncStateID: stateID,
		Limit:       limit,
		Offset:      offset,
	})
	if err != nil {
		return nil, err
	}

	logs := make([]SyncLog, len(dbLogs))
	for i, dbLog := range dbLogs {
		logs[i] = convertDbSyncLog(dbLog)
	}

	return logs, nil
}

// ListRecentSyncLogs retrieves the most recent sync logs
func (r *SyncRepository) ListRecentSyncLogs(ctx context.Context, limit int32) ([]SyncLog, error) {
	dbLogs, err := r.queries.ListRecentSyncLogs(ctx, limit)
	if err != nil {
		return nil, err
	}

	logs := make([]SyncLog, len(dbLogs))
	for i, dbLog := range dbLogs {
		logs[i] = convertDbSyncLog(dbLog)
	}

	return logs, nil
}

// CountSyncLogsByState returns the count of sync logs for a specific state
func (r *SyncRepository) CountSyncLogsByState(ctx context.Context, stateID uuid.UUID) (int64, error) {
	return r.queries.CountSyncLogsByState(ctx, stateID)
}

// DeleteOldSyncLogs deletes sync log rows whose started_at is before cutoff and
// returns how many were removed. Called by scheduler.SyncLogTrimWorker.
func (r *SyncRepository) DeleteOldSyncLogs(ctx context.Context, cutoff time.Time) (int64, error) {
	n, err := r.queries.DeleteOldSyncLogs(ctx, cutoff)
	if err != nil {
		return 0, fmt.Errorf("delete old sync logs: %w", err)
	}
	return n, nil
}

// SetSyncLogStartedAtForTest backdates a log row's started_at. Test-only: lets
// retention tests plant rows older than the trim cutoff. Production code must
// never call this.
func (r *SyncRepository) SetSyncLogStartedAtForTest(ctx context.Context, id uuid.UUID, startedAt time.Time) error {
	return r.queries.SetSyncLogStartedAtForTest(ctx, db.SetSyncLogStartedAtForTestParams{
		ID:        id,
		StartedAt: startedAt,
	})
}

// ListDueAccounts returns the (source, account_id) pairs of sync states
// whose next_sync_at has come due. Thin wrapper over ListDueSyncStates
// for callers (the tick worker) that only need the dispatch keys.
// Filtering for registered providers is done at the service layer (see
// service.SyncService.ListDueAccounts) so this repo method stays pure
// DB access.
func (r *SyncRepository) ListDueAccounts(ctx context.Context, now time.Time) ([]DueAccount, error) {
	states, err := r.ListDueSyncStates(ctx, now)
	if err != nil {
		return nil, err
	}
	accounts := make([]DueAccount, len(states))
	for i, st := range states {
		accounts[i] = DueAccount{Source: st.Source, AccountID: st.AccountID}
	}
	return accounts, nil
}

// AbandonRunningLogsForState marks any pre-existing 'running' log rows for
// this sync_state as 'abandoned' with a fixed explanatory error_message.
// Called at the start of a retry attempt so that orphan rows from a prior
// crashed run don't accumulate. Requires migration 037.
func (r *SyncRepository) AbandonRunningLogsForState(ctx context.Context, stateID uuid.UUID) error {
	return r.queries.AbandonRunningLogsForState(ctx, db.AbandonRunningLogsForStateParams{
		SyncStateID: stateID,
		CompletedAt: accelerated.GetCurrentTime(),
	})
}

// EnqueueAccountSyncIfNotInFlight atomically claims-and-enqueues the
// caller-supplied job args for (source, accountID) iff no in-flight job
// for the same pair exists. Returns (enqueued=true, nil) when a job was
// inserted, (enqueued=false, nil) when a duplicate was skipped, and
// (false, err) on infrastructure errors.
//
// The `args` parameter is opaque river.JobArgs — typically a
// scheduler.SyncProviderAccountArgs, but the repository does not import
// scheduler (to keep Handler → Service → Repository layering clean).
// Callers (service.SyncService) are responsible for constructing a
// JobArgs whose JSON shape matches the CountInFlightSyncJobs dedup
// query's expectations (keys `source` and `account_id`).
//
// Enqueue is atomic under a per-account advisory lock:
//  1. Begin a pgx.Tx on the shared pool.
//  2. Acquire a per-account advisory lock via
//     pg_advisory_xact_lock(hashtextextended($1||'|'||COALESCE($2,”), 0)).
//     The lock releases at transaction end.
//  3. Inside the lock, CountInFlightSyncJobs checks river_job for a live
//     job with matching (source, account_id) JSONB args.
//  4. If count>0, rollback and return (false, nil).
//  5. If count==0, InsertTx the new job and commit.
//
// Concurrent callers for the same (source, account_id) serialize on the
// advisory lock, so the pre-check cannot race with a concurrent insert.
// Different accounts enqueue in parallel.
func (r *SyncRepository) EnqueueAccountSyncIfNotInFlight(
	ctx context.Context,
	enqueuer JobEnqueuer,
	source string,
	accountID *string,
	args river.JobArgs,
) (bool, error) {
	if r.pool == nil {
		return false, errors.New("sync repository was not constructed with a pool; use NewSyncRepositoryWithPool")
	}
	if enqueuer == nil {
		return false, errors.New("nil JobEnqueuer passed to EnqueueAccountSyncIfNotInFlight")
	}
	// Validate args upfront, BEFORE opening a tx or acquiring the advisory
	// lock. In production args is never nil (the service always constructs
	// SyncProviderAccountArgs{...}), but the fail-fast guard belongs
	// outside the critical section.
	if args == nil {
		return false, errors.New("nil args passed to EnqueueAccountSyncIfNotInFlight")
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin enqueue tx: %w", err)
	}
	// defer Rollback is safe even after a successful Commit per pgx docs.
	defer func() { _ = tx.Rollback(ctx) }()

	// Acquire the per-account advisory lock. The key is a stable string so
	// two concurrent callers for the same (source, account_id) hash to the
	// same bigint and serialize. COALESCE handles nil accountID.
	acct := ""
	if accountID != nil {
		acct = *accountID
	}
	lockKey := source + "|" + acct
	if _, err := tx.Exec(
		ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		lockKey,
	); err != nil {
		return false, fmt.Errorf("acquire enqueue advisory lock: %w", err)
	}

	// In-flight check against river_job, scoped to the same tx so the
	// advisory lock protects it from races. db.New(tx) wraps the pgx.Tx
	// as a sqlc Queries so the check runs inside the enqueue tx.
	cnt, err := db.New(tx).CountInFlightSyncJobs(ctx, db.CountInFlightSyncJobsParams{
		Source:    source,
		AccountID: accountID,
	})
	if err != nil {
		return false, fmt.Errorf("count in-flight sync jobs: %w", err)
	}
	if cnt > 0 {
		// Duplicate skip. Commit the tx so the advisory lock releases
		// promptly (Rollback would also release it, but Commit is slightly
		// cheaper and makes the "no-op happy path" explicit).
		if err := tx.Commit(ctx); err != nil {
			return false, fmt.Errorf("commit enqueue dedup tx: %w", err)
		}
		return false, nil
	}

	if _, err := enqueuer.InsertTx(ctx, tx, args, nil); err != nil {
		return false, fmt.Errorf("insert sync_provider_account job: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit enqueue tx: %w", err)
	}
	return true, nil
}

// Mac-daemon push-cursor methods.
//
// Push providers (Mac daemon's Messages, iCloud Contacts) commit their
// cursor via the daemon-side endpoints rather than the scheduler-tick
// loop. Cursors live in external_sync_state — one row per
// (source, account_id) where account_id is the mac_host.id stringified.
// cursor_epoch lives on mac_host (per-host concept; bumped on Pi
// restore) and is read in the same tx as the cursor commit with a row
// lock on mac_host.

// ErrCursorEpochMismatch is returned by CommitMacHostCursor when the
// caller-supplied epoch differs from the host's current cursor_epoch.
// The handler maps this to 409 with both current_epoch and
// current_cursor in the body so the daemon can fully reconcile its
// local cache in a single response.
type ErrCursorEpochMismatch struct {
	ServerEpoch   int64
	CurrentCursor string
}

func (e *ErrCursorEpochMismatch) Error() string {
	return fmt.Sprintf("cursor epoch mismatch: server has %d", e.ServerEpoch)
}

// ErrCursorBaseMismatch is returned by CommitMacHostCursor when the
// caller-supplied base_cursor differs from the cursor currently stored
// on the row (or when the daemon claims no row exists but one does).
// The handler maps this to 409 with both current_cursor and
// current_epoch in the body so the daemon can rebase against the
// server's value.
type ErrCursorBaseMismatch struct {
	CurrentCursor string
	CurrentEpoch  int64
}

func (e *ErrCursorBaseMismatch) Error() string {
	return fmt.Sprintf("cursor base mismatch: server has %q", e.CurrentCursor)
}

// MacHostCursor is the value returned by GetMacHostSyncCursor — cursor
// text (opaque to the Pi) plus the daemon-supplied backfill_complete
// flag stored alongside it in metadata.
type MacHostCursor struct {
	Cursor           string
	BackfillComplete bool
}

// GetMacHostSyncCursor returns the cursor + backfill_complete stored
// for (source, hostID). Returns db.ErrNotFound if no row has been
// committed yet — handler treats that as an empty cursor.
func (r *SyncRepository) GetMacHostSyncCursor(ctx context.Context, source string, hostID uuid.UUID) (*MacHostCursor, error) {
	row, err := r.queries.GetMacHostSyncState(ctx, db.GetMacHostSyncStateParams{
		Source:    source,
		AccountID: hostID.String(),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, fmt.Errorf("get mac_host sync cursor: %w", err)
	}
	out := &MacHostCursor{
		BackfillComplete: extractBackfillComplete(row.Metadata),
	}
	if row.SyncCursor != nil {
		out.Cursor = *row.SyncCursor
	}
	return out, nil
}

// extractBackfillComplete reads the boolean from external_sync_state.metadata
// JSONB. Missing keys / unexpected types default to false (matches the
// daemon's first-poll state).
func extractBackfillComplete(metadata []byte) bool {
	if len(metadata) == 0 {
		return false
	}
	var m map[string]any
	if err := json.Unmarshal(metadata, &m); err != nil {
		return false
	}
	if v, ok := m["backfill_complete"].(bool); ok {
		return v
	}
	return false
}

// CommitMacHostCursorParams carries the inputs for the three-stage
// transactional CAS implemented by CommitMacHostCursor.
type CommitMacHostCursorParams struct {
	HostID           uuid.UUID
	Source           string
	BaseCursor       string // caller's snapshot of the cursor before this commit
	NewCursor        string // cursor to install
	ClaimedEpoch     int64  // daemon's local cursor_epoch
	BackfillComplete bool   // daemon's claim about backfill state
}

// CommitMacHostCursor performs the three-stage transactional CAS for
// committing a push-strategy cursor:
//
//	Stage A: lock mac_host row, read host_epoch + revocation status,
//	         read the existing cursor row (if any). Branch on
//	         (epoch match, row presence, base match).
//	Stage B: INSERT path when no cursor row exists. Uses ON CONFLICT
//	         DO NOTHING to handle the concurrent-first-write race —
//	         loser re-reads inside the same tx and surfaces 409.
//	Stage C: UPDATE path when a cursor row exists. Predicate-conditional
//	         update with sync_cursor = base_cursor; zero rows returned
//	         means a concurrent writer slipped in.
//
// Returns:
//
//	nil                              — commit succeeded
//	db.ErrNotFound                   — host id missing or revoked
//	*ErrCursorEpochMismatch          — epoch mismatch
//	*ErrCursorBaseMismatch           — base mismatch (or first-write race)
//	other errors                     — wrapped DB errors
func (r *SyncRepository) CommitMacHostCursor(ctx context.Context, params CommitMacHostCursorParams) error {
	if r.pool == nil {
		return errors.New("CommitMacHostCursor requires a pool; use NewSyncRepositoryWithPool")
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin commit-cursor tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	q := db.New(tx)

	// Stage A: lock host + read epoch.
	epochRow, err := q.GetMacHostCursorEpoch(ctx, params.HostID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return db.ErrNotFound
		}
		return fmt.Errorf("read host cursor_epoch: %w", err)
	}
	if epochRow.ApiKeyRevokedAt != nil {
		// Revoked between auth check and commit. The middleware would
		// have caught this at the next request, but defending in depth
		// inside the tx prevents committing a cursor for a revoked host.
		return db.ErrNotFound
	}
	serverEpoch := epochRow.CursorEpoch

	// Stage A: read the existing cursor row (if any) — needed for both
	// the happy path (Stage C base check) AND the error path (so 409
	// responses can include the current_cursor alongside current_epoch).
	existing, err := q.GetMacHostSyncState(ctx, db.GetMacHostSyncStateParams{
		Source:    params.Source,
		AccountID: params.HostID.String(),
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read mac_host cursor row: %w", err)
	}
	currentCursor := ""
	cursorRowFound := err == nil
	if cursorRowFound && existing.SyncCursor != nil {
		currentCursor = *existing.SyncCursor
	}

	// Epoch check AFTER the cursor read so the 409 body can include both.
	if serverEpoch != params.ClaimedEpoch {
		return &ErrCursorEpochMismatch{
			ServerEpoch:   serverEpoch,
			CurrentCursor: currentCursor,
		}
	}

	if !cursorRowFound {
		// No existing row — daemon must have claimed base_cursor="".
		if params.BaseCursor != "" {
			return &ErrCursorBaseMismatch{
				CurrentCursor: "",
				CurrentEpoch:  serverEpoch,
			}
		}

		// Stage B: INSERT path. ON CONFLICT DO NOTHING handles the
		// concurrent-first-write race without aborting the tx (no
		// 23505 raised).
		hostIDStr := params.HostID.String()
		inserted, insErr := q.InsertMacHostSyncCursor(ctx, db.InsertMacHostSyncCursorParams{
			Source:           params.Source,
			AccountID:        &hostIDStr,
			NewCursor:        &params.NewCursor,
			BackfillComplete: params.BackfillComplete,
		})
		if insErr != nil && !errors.Is(insErr, pgx.ErrNoRows) {
			return fmt.Errorf("insert mac_host cursor row: %w", insErr)
		}
		if insErr != nil || inserted == nil {
			// Concurrent writer won the first-insert race. Re-read to
			// surface the winner's cursor. The re-read uses the same
			// READ COMMITTED tx; the concurrent writer has committed
			// — its row is visible to us now.
			current, reReadErr := readCursorForConflict(ctx, q, params)
			if reReadErr != nil {
				return reReadErr
			}
			return &ErrCursorBaseMismatch{
				CurrentCursor: current,
				CurrentEpoch:  serverEpoch,
			}
		}
		return tx.Commit(ctx)
	}

	// Existing row — Stage C: predicate-conditional UPDATE.
	if currentCursor != params.BaseCursor {
		return &ErrCursorBaseMismatch{
			CurrentCursor: currentCursor,
			CurrentEpoch:  serverEpoch,
		}
	}

	updated, err := q.UpdateMacHostSyncCursor(ctx, db.UpdateMacHostSyncCursorParams{
		NewCursor:        &params.NewCursor,
		ID:               existing.ID,
		BaseCursor:       params.BaseCursor,
		BackfillComplete: params.BackfillComplete,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("update mac_host cursor: %w", err)
	}
	if err != nil || updated == nil {
		// Zero rows updated: another writer slipped in between Stage A's
		// read and our UPDATE. Re-read and surface 409 with the latest.
		current, reReadErr := readCursorForConflict(ctx, q, params)
		if reReadErr != nil {
			return reReadErr
		}
		return &ErrCursorBaseMismatch{
			CurrentCursor: current,
			CurrentEpoch:  serverEpoch,
		}
	}
	return tx.Commit(ctx)
}

// readCursorForConflict re-reads the cursor row inside the same tx
// after a race-loss and returns the current cursor string (or "" when
// no row is present). Surfaces only conflict-readable values.
func readCursorForConflict(ctx context.Context, q db.Querier, params CommitMacHostCursorParams) (string, error) {
	latest, err := q.GetMacHostSyncState(ctx, db.GetMacHostSyncStateParams{
		Source:    params.Source,
		AccountID: params.HostID.String(),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("re-read mac_host cursor after CAS miss: %w", err)
	}
	if latest.SyncCursor == nil {
		return "", nil
	}
	return *latest.SyncCursor, nil
}

// DeleteMacHostSyncStatesTx removes all push-strategy external_sync_state
// rows for the given host inside the caller-supplied tx. Used by the
// delete-host handler so revoke + cursor-cleanup are atomic.
func (r *SyncRepository) DeleteMacHostSyncStatesTx(ctx context.Context, tx pgx.Tx, hostID uuid.UUID) (int64, error) {
	n, err := db.New(tx).DeleteMacHostSyncStates(ctx, hostID.String())
	if err != nil {
		return 0, fmt.Errorf("delete mac_host sync states: %w", err)
	}
	return n, nil
}

// DeleteSyncStatesBySourceForTest hard-deletes external_sync_state rows for
// the given source. TEST ONLY: sync-service tests use it for per-source
// teardown; the SQL lives in sqlc so tests don't inline raw queries
// (raw_sql_static_test.go).
func (r *SyncRepository) DeleteSyncStatesBySourceForTest(ctx context.Context, source string) error {
	_, err := r.queries.DeleteSyncStatesBySourceForTest(ctx, source)
	return err
}

// DeleteSyncLogsBySourceForTest hard-deletes external_sync_log rows with
// the given source. TEST ONLY.
func (r *SyncRepository) DeleteSyncLogsBySourceForTest(ctx context.Context, source string) error {
	_, err := r.queries.DeleteSyncLogsBySourceForTest(ctx, source)
	return err
}

// DeleteRiverJobsBySourceArgForTest hard-deletes sync_provider_account
// river_job rows whose args JSON source matches. TEST ONLY.
func (r *SyncRepository) DeleteRiverJobsBySourceArgForTest(ctx context.Context, source string) error {
	_, err := r.queries.DeleteRiverJobsBySourceArgForTest(ctx, source)
	return err
}

// CountRiverJobsBySourceArgForTest returns the number of
// sync_provider_account river_job rows whose args JSON source matches.
// TEST ONLY — backs enqueue/dedup assertions without inlining raw SQL.
func (r *SyncRepository) CountRiverJobsBySourceArgForTest(ctx context.Context, source string) (int64, error) {
	return r.queries.CountRiverJobsBySourceArgForTest(ctx, source)
}

// CountActiveRiverJobsBySourceArgForTest returns the number of ACTIVE (not yet
// finalized) sync_provider_account river_job rows whose args JSON source
// matches. TEST ONLY — backs the load test's drain-to-zero convergence check.
func (r *SyncRepository) CountActiveRiverJobsBySourceArgForTest(ctx context.Context, source string) (int64, error) {
	return r.queries.CountActiveRiverJobsBySourceArgForTest(ctx, source)
}

// ActiveRiverJobStateCountForTest pairs a river_job state with the number of
// active jobs in it. TEST ONLY — used for the load test's drain-timeout
// diagnostic breakdown.
type ActiveRiverJobStateCountForTest struct {
	State string
	Count int64
}

// CountActiveRiverJobsByStateBySourceForTest returns the per-state breakdown of
// ACTIVE sync_provider_account river_job rows whose args JSON source matches,
// ordered by state. TEST ONLY.
func (r *SyncRepository) CountActiveRiverJobsByStateBySourceForTest(ctx context.Context, source string) ([]ActiveRiverJobStateCountForTest, error) {
	rows, err := r.queries.CountActiveRiverJobsByStateBySourceForTest(ctx, source)
	if err != nil {
		return nil, err
	}
	out := make([]ActiveRiverJobStateCountForTest, len(rows))
	for i, row := range rows {
		out[i] = ActiveRiverJobStateCountForTest{State: string(row.State), Count: row.Count}
	}
	return out, nil
}

// CountSyncStatesByStatusForTest counts external_sync_state rows for the given
// source in the given status. TEST ONLY — backs the load test's 'syncing'
// quiescence assertion.
func (r *SyncRepository) CountSyncStatesByStatusForTest(ctx context.Context, source, status string) (int64, error) {
	return r.queries.CountSyncStatesByStatusForTest(ctx, db.CountSyncStatesByStatusForTestParams{
		Source: source,
		Status: status,
	})
}

// CountSyncLogsByStatusForTest counts external_sync_log rows for the given
// source in the given status. TEST ONLY — backs the load test's 'running'
// quiescence assertion.
func (r *SyncRepository) CountSyncLogsByStatusForTest(ctx context.Context, source, status string) (int64, error) {
	return r.queries.CountSyncLogsByStatusForTest(ctx, db.CountSyncLogsByStatusForTestParams{
		Source: source,
		Status: status,
	})
}

// InsertRiverJobForTest seeds an in-flight sync_provider_account river_job
// row with the given args JSON so the atomic-claim dedup path observes
// count>0. TEST ONLY.
func (r *SyncRepository) InsertRiverJobForTest(ctx context.Context, args []byte) error {
	return r.queries.InsertRiverJobForTest(ctx, args)
}

// SetSyncStateFreshnessForTestParams carries the freshness/error columns the
// staleness-watchdog tests plant directly on an external_sync_state row.
// Nil time pointers map to SQL NULL.
type SetSyncStateFreshnessForTestParams struct {
	ID                   uuid.UUID
	Status               SyncStatus
	LastSyncAt           *time.Time
	LastSuccessfulSyncAt *time.Time
	ErrorCount           int32
	ErrorMessage         *string
}

// SetSyncStateFreshnessForTest stamps an external_sync_state row's
// freshness/error columns to caller-supplied (typically past) values. TEST
// ONLY — the scheduler + provider sync are the only production writers, and
// they always use NOW(); this helper lets staleness tests plant the past
// timestamps the watchdog evaluates against.
func (r *SyncRepository) SetSyncStateFreshnessForTest(ctx context.Context, params SetSyncStateFreshnessForTestParams) error {
	return r.queries.SetSyncStateFreshnessForTest(ctx, db.SetSyncStateFreshnessForTestParams{
		ID:                   params.ID,
		Status:               string(params.Status),
		LastSyncAt:           params.LastSyncAt,
		LastSuccessfulSyncAt: params.LastSuccessfulSyncAt,
		ErrorCount:           params.ErrorCount,
		ErrorMessage:         params.ErrorMessage,
	})
}
