package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/logger"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/scheduler"
	"personal-crm/backend/internal/sync"

	"github.com/google/uuid"
)

// ErrAccountRequired is returned by TriggerSync when an account-scoped
// provider (Config().RequiresAccount) is triggered with a nil/empty account
// ID. Bootstrapping a sync_state row here would create a permanently-erroring
// row, so we reject instead. This is a backstop for non-HTTP/internal callers;
// the HTTP 400 is produced separately by the handler's synchronous pre-flight
// (which shares AccountIDMissing), not by mapping this sentinel.
var ErrAccountRequired = errors.New("account ID required for this source")

// AccountIDMissing reports whether an account ID is absent for the purpose of
// account-scoped provider validation: nil, empty, or whitespace-only. A
// padded-but-nonempty ID (e.g. " acct ") is intentionally NOT treated as
// missing — normalizing caller input is out of scope here. Exported so the
// sync HTTP handler shares this single definition.
func AccountIDMissing(accountID *string) bool {
	return accountID == nil || strings.TrimSpace(*accountID) == ""
}

// syncFailureWriteTimeout bounds the write that saves a failed sync. The
// write runs even after the job's own deadline, so a sync that failed because
// its job timed out still saves its retry time, and the bound keeps a write
// waiting on PostgreSQL from holding the job past that deadline for longer.
const syncFailureWriteTimeout = 10 * time.Second

// SyncService handles external data sync operations
type SyncService struct {
	syncRepo    *repository.SyncRepository
	contactRepo *repository.ContactRepository
	registry    *sync.ProviderRegistry
	// enqueuer is set at boot by SetRiverEnqueuer. When non-nil, TriggerSync
	// dispatches via a river job instead of running the sync inline. When
	// nil (e.g., early-boot or tests that don't construct a river client)
	// TriggerSync falls back to the synchronous runSyncForState path.
	enqueuer repository.JobEnqueuer
	// emailAccountLister is set at boot by SetEmailAccountLister (cutover
	// only). When nil (tests / no-Google builds / off-mode)
	// ReconcileEmailSyncStates is a no-op. See email_reconcile.go.
	emailAccountLister GoogleAccountLister
	// gchatAccountLister is set at boot by SetGChatAccountLister. When nil
	// (tests / no-Google builds) ReconcileGChatSyncStates is a no-op. A
	// dedicated field (vs. reusing emailAccountLister) keeps gchat enablement
	// independently nil-gated. See gchat_reconcile.go.
	gchatAccountLister GoogleAccountLister
}

// NewSyncService creates a new sync service
func NewSyncService(
	syncRepo *repository.SyncRepository,
	contactRepo *repository.ContactRepository,
	registry *sync.ProviderRegistry,
) *SyncService {
	return &SyncService{
		syncRepo:    syncRepo,
		contactRepo: contactRepo,
		registry:    registry,
	}
}

// SetRiverEnqueuer stores the river client (as a JobEnqueuer interface
// value) that TriggerSync and EnqueueAccountSyncIfNotInFlight will use to
// dispatch jobs. *river.Client[pgx.Tx] satisfies JobEnqueuer via its
// InsertTx method. Safe to call once at boot; not safe to call
// concurrently with in-flight TriggerSync requests.
func (s *SyncService) SetRiverEnqueuer(e repository.JobEnqueuer) {
	s.enqueuer = e
}

// EnqueueAccountSyncIfNotInFlight delegates to the repository's
// atomic-claim transaction. See repository.EnqueueAccountSyncIfNotInFlight
// for the correctness argument. The service is the only layer that
// imports scheduler — it constructs SyncProviderAccountArgs here and
// passes it to the repo as opaque river.JobArgs so the repo stays free
// of the scheduler package.
func (s *SyncService) EnqueueAccountSyncIfNotInFlight(
	ctx context.Context, source string, accountID *string,
) (bool, error) {
	if s.enqueuer == nil {
		return false, errors.New("sync service has no river enqueuer; wiring incomplete")
	}
	args := scheduler.SyncProviderAccountArgs{Source: source, AccountID: accountID}
	return s.syncRepo.EnqueueAccountSyncIfNotInFlight(ctx, s.enqueuer, source, accountID, args)
}

// ListDueAccounts returns the (source, account_id) pairs of due sync
// states. Called by the SchedulerTickWorker to enumerate enqueue targets.
// Returns []repository.DueAccount so the service directly satisfies
// scheduler.SyncServiceForTick without requiring an adapter (and the
// scheduler package imports repository, not the reverse).
//
// Rows whose `source` is not in the provider registry are filtered out
// here so the tick does not enqueue poison jobs: without this filter, a
// stale external_sync_state row for an unconfigured provider (e.g.
// OAuth was removed) would be enqueued again on every tick for a job
// that can never sync.
// Operators can disable or delete those rows explicitly; the scheduler
// does not touch them.
func (s *SyncService) ListDueAccounts(ctx context.Context) ([]repository.DueAccount, error) {
	now := accelerated.GetCurrentTime()
	all, err := s.syncRepo.ListDueAccounts(ctx, now)
	if err != nil {
		return nil, err
	}
	accounts := make([]repository.DueAccount, 0, len(all))
	for _, acct := range all {
		provider, ok := s.registry.Get(acct.Source)
		if !ok {
			logger.Debug().
				Str("source", acct.Source).
				Msg("scheduler tick: no provider registered; skipping due account")
			continue
		}
		// Push-strategy providers (Mac daemon's Messages, iCloud Contacts;
		// readers ship in later PRs) commit cursors via daemon-side
		// endpoints rather than the scheduler tick. Skip them so a stale
		// next_sync_at doesn't enqueue a no-op job whose worker would
		// have nothing to do.
		if provider.Config().Strategy == repository.SyncStrategyPush {
			logger.Debug().
				Str("source", acct.Source).
				Msg("scheduler tick: push-strategy provider; skipping due account")
			continue
		}
		// Account-scoped providers (Config().RequiresAccount) whose row has a
		// missing account_id can never sync: the provider's Sync rejects the
		// nil/empty account, so every enqueue only runs a sync that fails —
		// the same poisoned-row failure mode as the unregistered-source filter
		// above. The trigger path refuses to bootstrap such rows; this skips
		// any that already exist. Operators disable/delete them explicitly;
		// the stalled next_sync_at surfaces them via the staleness banner.
		if provider.Config().RequiresAccount && AccountIDMissing(acct.AccountID) {
			logger.Debug().
				Str("source", acct.Source).
				Msg("scheduler tick: account-scoped provider with missing account_id; skipping due account")
			continue
		}
		accounts = append(accounts, acct)
	}
	return accounts, nil
}

// TriggerSync initiates a sync for a specific source/account. When the
// river enqueuer is wired (production path), TriggerSync enqueues a
// SyncProviderAccountJob and returns. If a job for the same
// (source, account_id) is already in-flight, TriggerSync is an idempotent
// no-op and returns nil. When the enqueuer is nil (tests / early boot),
// TriggerSync falls back to the synchronous runSyncForState path.
func (s *SyncService) TriggerSync(ctx context.Context, source string, accountID *string) error {
	// Get provider
	provider, ok := s.registry.Get(source)
	if !ok {
		return fmt.Errorf("unknown sync source: %s", source)
	}

	// Reject account-scoped providers triggered without an account, before we
	// would otherwise bootstrap a permanently-erroring sync_state row.
	if provider.Config().RequiresAccount && AccountIDMissing(accountID) {
		return fmt.Errorf("%w: source %q requires an account ID", ErrAccountRequired, source)
	}

	// Get or create sync state. The state itself is not needed on the
	// enqueue path (the worker will re-fetch fresh state). A missing row is
	// created on first trigger, so callers that rely on TriggerSync to
	// bootstrap a new sync_state keep working unchanged.
	//
	// Distinguish "state not found" (benign — create a fresh row) from a
	// transient DB error (surface so the caller can retry) per .agents/rules/
	// core.md. A blanket `err != nil` check would mask a transient failure
	// as a create attempt, which then fails with a unique-constraint error
	// from the unique index on (source, account_id).
	state, err := s.syncRepo.GetSyncStateBySource(ctx, source, accountID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return fmt.Errorf("get sync state: %w", err)
	}
	if errors.Is(err, db.ErrNotFound) {
		config := provider.Config()
		state, err = s.syncRepo.CreateSyncState(ctx, repository.CreateSyncStateRequest{
			Source:    source,
			AccountID: accountID,
			Enabled:   true,
			Strategy:  config.Strategy,
		})
		if err != nil {
			return fmt.Errorf("create sync state: %w", err)
		}
		logger.Info().
			Str("source", source).
			Msg("created new sync state")
	}

	// Enqueue-first path. If the enqueuer is wired, dispatch via river;
	// otherwise fall back to synchronous sync.
	if s.enqueuer != nil {
		enqueued, err := s.EnqueueAccountSyncIfNotInFlight(ctx, source, accountID)
		if err != nil {
			return fmt.Errorf("enqueue sync job: %w", err)
		}
		if !enqueued {
			logger.Info().
				Str("source", source).
				Msg("sync already in-flight; enqueue skipped")
		}
		return nil
	}

	// Fallback: synchronous execution (tests / pre-wiring boot). This
	// path also used to return an error when state.Status == syncing; that
	// early-return is gone — river_job state is now the source of truth
	// for in-flight.
	return s.runSyncForState(ctx, state, provider)
}

// RunAccountSync fetches fresh sync state for (source, accountID) and
// runs the sync pipeline. Called by the SyncProviderAccountWorker.
//
// db.ErrNotFound is returned as a terminal nil-err (the worker treats it
// as a non-retryable outcome — a deleted sync_state should not keep
// retrying).
func (s *SyncService) RunAccountSync(ctx context.Context, source string, accountID *string) error {
	provider, ok := s.registry.Get(source)
	if !ok {
		// Terminal: a job was enqueued for a source that has since been
		// unregistered (e.g., operator revoked OAuth between the tick
		// enqueue and the worker fetch). Returning nil prevents river
		// from retrying — next tick will skip this account via
		// ListDueAccounts' provider filter.
		logger.Warn().
			Str("source", source).
			Msg("sync_provider_account: no provider registered; treating as terminal")
		return nil
	}

	state, err := s.syncRepo.GetSyncStateBySource(ctx, source, accountID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			logger.Warn().
				Str("source", source).
				Msg("sync state not found; skipping (terminal)")
			return nil
		}
		return fmt.Errorf("get sync state: %w", err)
	}

	return s.runSyncForState(ctx, state, provider)
}

// runSyncForState executes a sync operation for a given state and
// provider. River's job state (available/running/completed/retryable)
// is the source of truth for "in-flight"; no mutex write is needed.
// Prefixes a call to AbandonRunningLogsForState so that if a prior
// attempt crashed mid-sync, its orphan 'running' log row is marked
// 'abandoned' before the new attempt inserts a fresh log.
func (s *SyncService) runSyncForState(ctx context.Context, state *repository.SyncState, provider sync.SyncProvider) error {
	logger.Info().
		Str("source", state.Source).
		Str("status", string(state.Status)).
		Msg("starting sync")

	// Mark any pre-existing 'running' log rows for this sync_state as
	// 'abandoned'. A crashed prior attempt would have left one behind.
	// Non-fatal: log and proceed if the update fails — inserting a new
	// log row is still correct behavior.
	if err := s.syncRepo.AbandonRunningLogsForState(ctx, state.ID); err != nil {
		logger.Warn().
			Err(err).
			Str("sync_state_id", state.ID.String()).
			Msg("failed to abandon prior running log rows (non-fatal)")
	}

	// Create sync log
	logEntry, err := s.syncRepo.CreateSyncLog(ctx, state)
	if err != nil {
		return s.recordSyncFailure(ctx, state, "failed to create sync log", fmt.Errorf("create sync log: %w", err))
	}

	// Get contacts for contact_driven strategy
	var contacts []repository.Contact
	config := provider.Config()
	if config.Strategy == repository.SyncStrategyContactDriven {
		contacts, err = s.contactRepo.ListContacts(ctx, repository.ListContactsParams{
			Limit:  10000,
			Offset: 0,
		})
		if err != nil {
			return s.completeSyncWithError(ctx, state, logEntry.ID,
				fmt.Sprintf("failed to list contacts: %v", err), fmt.Errorf("list contacts: %w", err))
		}
	}

	// Perform sync
	result, syncErr := provider.Sync(ctx, state, contacts)

	var newCursor *string
	var logStatus string

	// The error runSyncForState returns: nil after a success, and after a
	// failure recordSyncFailure's result.
	var runErr error
	if syncErr != nil {
		logStatus = "error"
		runErr = s.recordSyncFailure(ctx, state, syncErr.Error(), syncErr)
	} else {
		// Success - use normal interval
		nextSync := accelerated.GetCurrentTime().Add(config.DefaultInterval)
		logStatus = "success"

		if result != nil && result.NewCursor != "" {
			newCursor = &result.NewCursor
		}

		// Update state as success
		if _, err := s.syncRepo.UpdateSyncStateSuccess(ctx, state.ID, nextSync, newCursor); err != nil {
			logger.Error().Err(err).Msg("failed to update sync state status to success")
		}

		logger.Info().
			Str("source", state.Source).
			Int("items_processed", result.ItemsProcessed).
			Int("items_matched", result.ItemsMatched).
			Int("items_created", result.ItemsCreated).
			Time("next_sync", nextSync).
			Msg("sync completed successfully")
	}

	// Complete log entry
	var itemsProcessed, itemsMatched, itemsCreated int32
	if result != nil {
		itemsProcessed = int32(result.ItemsProcessed)
		itemsMatched = int32(result.ItemsMatched)
		itemsCreated = int32(result.ItemsCreated)
	}

	var errMsgPtr *string
	if syncErr != nil {
		errMsg := syncErr.Error()
		errMsgPtr = &errMsg
	}

	if _, err := s.syncRepo.CompleteSyncLog(ctx, logEntry.ID, repository.CompleteSyncLogResult{
		Status:         logStatus,
		ItemsProcessed: itemsProcessed,
		ItemsMatched:   itemsMatched,
		ItemsCreated:   itemsCreated,
		ErrorMessage:   errMsgPtr,
	}); err != nil {
		logger.Error().Err(err).Msg("failed to complete sync log")
	}

	return runErr
}

// recordSyncFailure saves a failed sync on its state row through
// UpdateSyncStateFailure, the one write that sets status error, the message,
// error_count + 1 and next_sync_at, the row's retry time for the failure.
// Every failure path of runSyncForState returns its result.
//
// It returns cause, joined with the write's error if the write fails, so the
// error names why the failure has no saved retry time. The write runs under
// its own deadline, syncFailureWriteTimeout, even after ctx is cancelled.
func (s *SyncService) recordSyncFailure(ctx context.Context, state *repository.SyncState, message string, cause error) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), syncFailureWriteTimeout)
	defer cancel()
	saved, err := s.syncRepo.UpdateSyncStateFailure(writeCtx, state.ID, message, accelerated.GetCurrentTime())
	if err != nil {
		logger.Error().Err(err).AnErr("sync_error", cause).Str("source", state.Source).Msg("sync failed; failed to save the failure")
		return errors.Join(cause, fmt.Errorf("save sync failure: %w", err))
	}
	logger.Error().
		Err(cause).
		Str("source", state.Source).
		Int("error_count", int(saved.ErrorCount)).
		Time("next_sync", *saved.NextSyncAt).
		Msg("sync failed")
	return cause
}

// completeSyncWithError records a failure that happened after the sync log
// was opened, on the state row and on the log, and returns
// recordSyncFailure's result.
func (s *SyncService) completeSyncWithError(ctx context.Context, state *repository.SyncState, logID uuid.UUID, errMsg string, cause error) error {
	runErr := s.recordSyncFailure(ctx, state, errMsg, cause)
	if _, logErr := s.syncRepo.CompleteSyncLog(ctx, logID, repository.CompleteSyncLogResult{
		Status:       "error",
		ErrorMessage: &errMsg,
	}); logErr != nil {
		logger.Error().Err(logErr).Msg("failed to complete sync log")
	}
	return runErr
}

// GetAvailableProviders returns list of registered sync providers
func (s *SyncService) GetAvailableProviders() []sync.SourceConfig {
	return s.registry.List()
}
