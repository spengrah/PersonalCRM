package tests

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/events"
	"personal-crm/backend/internal/logger"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/scheduler"
	"personal-crm/backend/internal/service"
	syncpkg "personal-crm/backend/internal/sync"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errInjectedSyncFailure = errors.New("injected failure")

// errFailureWriteRefused is the failure-write fixture's own cause, distinct
// from errInjectedSyncFailure so a test can tell the two apart on a job.
var errFailureWriteRefused = errors.New("failure write refused")

// createSyncLogFails runs every query on the real database except
// CreateSyncLog, which fails: the sync fails before its provider runs.
type createSyncLogFails struct {
	db.Querier
	fail func() error
}

func (q createSyncLogFails) CreateSyncLog(context.Context, db.CreateSyncLogParams) (*db.ExternalSyncLog, error) {
	return nil, q.fail()
}

// listContactsFails runs every query on the real database except
// ListContacts, which fails: a contact-driven sync fails before its provider
// runs.
type listContactsFails struct {
	db.Querier
	fail func() error
}

func (q listContactsFails) ListContacts(context.Context, db.ListContactsParams) ([]*db.Contact, error) {
	return nil, q.fail()
}

// saveSyncFailureFails runs every query on the real database except
// UpdateSyncStateFailure, which fails with errFailureWriteRefused: a failed
// sync's retry time is never saved.
type saveSyncFailureFails struct {
	db.Querier
}

func (q saveSyncFailureFails) UpdateSyncStateFailure(context.Context, db.UpdateSyncStateFailureParams) (*db.ExternalSyncState, error) {
	return nil, errFailureWriteRefused
}

// backoffTestProvider is a provider whose Sync fails while failing is set and
// succeeds once it is cleared.
type backoffTestProvider struct {
	cfg     syncpkg.SourceConfig
	calls   atomic.Int32
	failing atomic.Bool
	fail    func() error
}

func (p *backoffTestProvider) Config() syncpkg.SourceConfig { return p.cfg }

func (p *backoffTestProvider) ValidateCredentials(context.Context, *string) error { return nil }

func (p *backoffTestProvider) Sync(context.Context, *repository.SyncState, []repository.Contact) (*syncpkg.SyncResult, error) {
	p.calls.Add(1)
	if p.failing.Load() {
		return &syncpkg.SyncResult{}, p.fail()
	}
	return &syncpkg.SyncResult{ItemsProcessed: 1}, nil
}

const (
	backoffTestSource   = "backoff_test_source"
	backoffTestInterval = 15 * time.Minute
	// backoffTestFailureDelay is how far the app clock moves between the
	// start of a sync and its injected failure, so a backoff measured from
	// the attempt's start differs from one measured from the failure.
	backoffTestFailureDelay = 7 * time.Second
)

// backoffTestEnv is one sync state row, due now, served by the
// real SyncProviderAccountWorker under a started River client with the Config
// fields cmd/crm-api/main.go sets (no RetryPolicy), the real
// SchedulerTickWorker and SyncService, on a per-test PostgreSQL clone. The
// app clock is frozen and moved by the test, so each failure time and each
// tick is exact; River runs on the real clock.
type backoffTestEnv struct {
	t         *testing.T
	ctx       context.Context
	database  *db.Database
	syncRepo  *repository.SyncRepository
	svc       *service.SyncService
	tick      *scheduler.SchedulerTickWorker
	provider  *backoffTestProvider
	client    *river.Client[pgx.Tx]
	clock     atomic.Pointer[time.Time]
	accountID *string
}

type backoffTestOptions struct {
	strategy repository.SyncStrategy
	// unscoped makes the row and its provider unscoped: no account ID.
	unscoped bool
	// syncQueries and contactQueries wrap the real queries; fail is the
	// env's injectFailure.
	syncQueries    func(q db.Querier, fail func() error) db.Querier
	contactQueries func(q db.Querier, fail func() error) db.Querier
	providerFails  bool
}

func newBackoffTestEnv(t *testing.T, opts backoffTestOptions) *backoffTestEnv {
	t.Helper()
	ctx := t.Context()
	database, cfg := newIsolatedRiverTestDB(t, ctx)

	env := &backoffTestEnv{t: t, ctx: ctx, database: database}
	if !opts.unscoped {
		accountID := "backoff-test-account"
		env.accountID = &accountID
	}
	env.setClock(accelerated.GetCurrentTime().UTC().Truncate(time.Microsecond))
	t.Cleanup(accelerated.SetNowForTest(func() time.Time { return *env.clock.Load() }))

	var syncQueries, contactQueries db.Querier = database.Queries, database.Queries
	if opts.syncQueries != nil {
		syncQueries = opts.syncQueries(database.Queries, env.injectFailure)
	}
	if opts.contactQueries != nil {
		contactQueries = opts.contactQueries(database.Queries, env.injectFailure)
	}
	env.syncRepo = repository.NewSyncRepositoryWithPool(syncQueries, database.Pool)
	registry := syncpkg.NewProviderRegistry()
	env.provider = &backoffTestProvider{cfg: syncpkg.SourceConfig{
		Name:            backoffTestSource,
		DisplayName:     backoffTestSource,
		Strategy:        opts.strategy,
		DefaultInterval: backoffTestInterval,
		RequiresAccount: !opts.unscoped,
	}, fail: env.injectFailure}
	env.provider.failing.Store(opts.providerFails)
	registry.Register(env.provider)
	env.svc = service.NewSyncService(env.syncRepo, repository.NewContactRepository(contactQueries), registry)

	workers := river.NewWorkers()
	river.AddWorker(workers, scheduler.NewSyncProviderAccountWorker(env.svc))
	client, err := river.NewClient(riverpgxv5.New(database.Pool), &river.Config{
		JobTimeout:   cfg.River.JobTimeout,
		Queues:       map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: cfg.River.WorkerConcurrency}},
		Workers:      workers,
		ErrorHandler: events.NewRiverErrorHandler(logger.Get()),
		Logger:       logger.NewSlogLogger(logger.Get()),
	})
	require.NoError(t, err)
	env.client = client
	env.svc.SetRiverEnqueuer(client)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		_ = client.Stop(stopCtx)
	})

	due := env.now().Add(-time.Minute)
	_, err = env.syncRepo.CreateSyncState(ctx, repository.CreateSyncStateRequest{
		Source:     backoffTestSource,
		AccountID:  env.accountID,
		Enabled:    true,
		Strategy:   opts.strategy,
		NextSyncAt: &due,
	})
	require.NoError(t, err)

	env.tick = scheduler.NewSchedulerTickWorker(env.svc)
	return env
}

func (e *backoffTestEnv) setClock(at time.Time) { e.clock.Store(&at) }

func (e *backoffTestEnv) now() time.Time { return *e.clock.Load() }

// injectFailure moves the app clock forward by backoffTestFailureDelay, as a
// slow call would, and returns the injected error.
func (e *backoffTestEnv) injectFailure() error {
	e.setClock(e.now().Add(backoffTestFailureDelay))
	return errInjectedSyncFailure
}

func (e *backoffTestEnv) runTick() {
	e.t.Helper()
	require.NoError(e.t, e.tick.Work(e.ctx, &river.Job[scheduler.SchedulerTickArgs]{}))
}

func (e *backoffTestEnv) jobCount() int64 {
	e.t.Helper()
	n, err := e.database.Queries.CountRiverJobsBySourceArgForTest(e.ctx, backoffTestSource)
	require.NoError(e.t, err)
	return n
}

func (e *backoffTestEnv) state() *repository.SyncState {
	e.t.Helper()
	state, err := e.syncRepo.GetSyncStateBySource(e.ctx, backoffTestSource, e.accountID)
	require.NoError(e.t, err)
	return state
}

func (e *backoffTestEnv) logCount(status string) int64 {
	e.t.Helper()
	n, err := e.database.Queries.CountSyncLogsByStatusForTest(e.ctx, db.CountSyncLogsByStatusForTestParams{
		Source: backoffTestSource,
		Status: status,
	})
	require.NoError(e.t, err)
	return n
}

// waitForSavedFailure waits until the row records failure number n and no
// sync job for the row is in an active state, and returns the row.
func (e *backoffTestEnv) waitForSavedFailure(n int) *repository.SyncState {
	e.t.Helper()
	require.EventuallyWithT(e.t, func(c *assert.CollectT) {
		state, err := e.syncRepo.GetSyncStateBySource(e.ctx, backoffTestSource, e.accountID)
		if assert.NoError(c, err) {
			assert.Equal(c, int32(n), state.ErrorCount)
		}
	}, 20*time.Second, 50*time.Millisecond, "failure %d was never recorded on the row", n)

	// spec: ING-052.no-job-retry
	require.EventuallyWithT(e.t, func(c *assert.CollectT) {
		active, err := e.database.Queries.CountActiveRiverJobsByStateBySourceForTest(e.ctx, backoffTestSource)
		if assert.NoError(c, err) {
			assert.Empty(c, active)
		}
	}, 10*time.Second, 50*time.Millisecond, "failure %d left a sync job for the row waiting to run again", n)

	return e.state()
}

// TestSync_FailedAccountSyncRetriesOnSavedBackoff fails a row's sync five
// times in a row, in each place a sync can fail, and checks after each
// failure the saved backoff and the scheduler tick's enqueues around it.
//
//nolint:paralleltest // replaces the package clock with accelerated.SetNowForTest
func TestSync_FailedAccountSyncRetriesOnSavedBackoff(t *testing.T) {
	backoffs := []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, time.Hour, time.Hour}

	cases := []struct {
		name string
		opts backoffTestOptions
		// errorLogsPerFailure is the error log rows one failure leaves: none
		// when the sync log itself could not be created.
		errorLogsPerFailure int64
	}{
		{
			name:                "provider sync fails",
			opts:                backoffTestOptions{strategy: repository.SyncStrategyFetchAll, providerFails: true},
			errorLogsPerFailure: 1,
		},
		{
			name:                "unscoped provider sync fails",
			opts:                backoffTestOptions{strategy: repository.SyncStrategyFetchAll, unscoped: true, providerFails: true},
			errorLogsPerFailure: 1,
		},
		{
			name: "sync log creation fails",
			opts: backoffTestOptions{
				strategy: repository.SyncStrategyFetchAll,
				syncQueries: func(q db.Querier, fail func() error) db.Querier {
					return createSyncLogFails{Querier: q, fail: fail}
				},
			},
			errorLogsPerFailure: 0,
		},
		{
			name: "contact listing fails",
			opts: backoffTestOptions{
				strategy: repository.SyncStrategyContactDriven,
				contactQueries: func(q db.Querier, fail func() error) db.Querier {
					return listContactsFails{Querier: q, fail: fail}
				},
			},
			errorLogsPerFailure: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newBackoffTestEnv(t, tc.opts)

			for i, backoff := range backoffs {
				// The row is due: the tick enqueues a sync of it, which fails
				// backoffTestFailureDelay after the sync starts.
				failedAt := env.now().Add(backoffTestFailureDelay)
				env.runTick()
				require.Equal(t, int64(i+1), env.jobCount(), "failure %d: the due row's tick enqueues one sync job", i+1)

				state := env.waitForSavedFailure(i + 1)
				require.True(t, env.now().Equal(failedAt), "failure %d: the injected failure moved the clock once", i+1)

				// spec: ING-052.backoff-saved
				require.Equal(t, repository.SyncStatusError, state.Status)
				require.NotNil(t, state.ErrorMessage)
				require.NotNil(t, state.LastSyncAt)
				require.True(t, state.LastSyncAt.Equal(failedAt),
					"failure %d: last_sync_at %v, want failure time %v", i+1, *state.LastSyncAt, failedAt)
				require.NotNil(t, state.NextSyncAt)
				require.True(t, state.NextSyncAt.Equal(failedAt.Add(backoff)),
					"failure %d: next_sync_at %v, want failure time %v + %v", i+1, *state.NextSyncAt, failedAt, backoff)

				// spec: ING-052.tick-retries-when-due
				// One second before next_sync_at the tick enqueues nothing; at
				// next_sync_at it enqueues one sync, which the next iteration,
				// or the check after the loop, observes.
				env.setClock(failedAt.Add(backoff - time.Second))
				env.runTick()
				require.Equal(t, int64(i+1), env.jobCount(), "failure %d: the tick enqueued a sync before next_sync_at", i+1)
				env.setClock(failedAt.Add(backoff))
			}

			// spec: ING-052.tick-retries-when-due
			// After the last backoff step the tick enqueues the row once it is
			// due, and that sync fails too.
			failures := len(backoffs) + 1
			env.runTick()
			require.Equal(t, int64(failures), env.jobCount(), "the tick enqueued no sync once the last backoff step was due")
			env.waitForSavedFailure(failures)
			require.Equal(t, tc.errorLogsPerFailure*int64(failures), env.logCount("error"), "each failure's sync log ends error")

			if !tc.opts.providerFails {
				require.Zero(t, env.provider.calls.Load(), "the sync failed before its provider ran")
				return
			}
			require.Equal(t, int32(failures), env.provider.calls.Load(), "each failed sync called the provider once")

			// spec: ING-052.sync-request-runs-after-recovery
			// The provider works again before the row is due: "Sync now" runs a
			// sync at once and the row ends idle.
			env.provider.failing.Store(false)
			recoveredAt := env.now().Add(time.Minute)
			env.setClock(recoveredAt)
			require.NoError(t, env.svc.TriggerSync(env.ctx, backoffTestSource, env.accountID))
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				state, err := env.syncRepo.GetSyncStateBySource(env.ctx, backoffTestSource, env.accountID)
				if assert.NoError(c, err) {
					assert.Equal(c, repository.SyncStatusIdle, state.Status)
				}
			}, 20*time.Second, 50*time.Millisecond, "Sync now ran no sync after the provider worked again")
			state := env.state()
			require.Zero(t, state.ErrorCount)
			require.NotNil(t, state.NextSyncAt)
			require.True(t, state.NextSyncAt.Equal(recoveredAt.Add(backoffTestInterval)))
			require.Equal(t, int32(failures+1), env.provider.calls.Load())
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				n, err := env.database.Queries.CountSyncLogsByStatusForTest(env.ctx, db.CountSyncLogsByStatusForTestParams{
					Source: backoffTestSource,
					Status: "success",
				})
				if assert.NoError(c, err) {
					assert.Equal(c, int64(1), n)
				}
			}, 10*time.Second, 50*time.Millisecond, "the recovered sync's log never ended success")
			require.Equal(t, int64(failures), env.logCount("error"), "the recovered sync left the earlier error logs as they were")
			require.Zero(t, env.logCount("running"), "no sync log is left running")
		})
	}
}

// TestSync_UnsavedSyncFailureEndsJobWithoutRetry fails a sync whose failure
// cannot be saved on the row. The job still ends with no River retry and
// keeps both errors; the row keeps its earlier next_sync_at, so the
// scheduler tick runs the next sync.
//
//nolint:paralleltest // replaces the package clock with accelerated.SetNowForTest
func TestSync_UnsavedSyncFailureEndsJobWithoutRetry(t *testing.T) {
	env := newBackoffTestEnv(t, backoffTestOptions{
		strategy: repository.SyncStrategyFetchAll,
		syncQueries: func(q db.Querier, _ func() error) db.Querier {
			return saveSyncFailureFails{Querier: q}
		},
		providerFails: true,
	})
	dueAt := env.state().NextSyncAt
	require.NotNil(t, dueAt)

	env.runTick()
	require.Equal(t, int64(1), env.jobCount())

	// spec: ING-052.no-job-retry
	var job *rivertype.JobRow
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		res, err := env.client.JobList(env.ctx, river.NewJobListParams().
			Kinds(scheduler.SyncProviderAccountArgs{}.Kind()).
			States(rivertype.JobStateCancelled))
		if assert.NoError(c, err) && assert.Len(c, res.Jobs, 1) {
			job = res.Jobs[0]
		}
	}, 20*time.Second, 50*time.Millisecond, "the failed attempt did not end its job as cancelled")
	active, err := env.database.Queries.CountActiveRiverJobsByStateBySourceForTest(env.ctx, backoffTestSource)
	require.NoError(t, err)
	require.Empty(t, active, "no sync job for the row waits to run again")
	require.Equal(t, int32(1), env.provider.calls.Load(), "River did not run the sync again")
	// spec: ING-052.unsaved-failure-keeps-next-sync
	require.Len(t, job.Errors, 1)
	require.Contains(t, job.Errors[0].Error, errInjectedSyncFailure.Error(), "the job keeps the sync's error")
	require.Contains(t, job.Errors[0].Error, "save sync failure: "+errFailureWriteRefused.Error(), "the job keeps the error that stopped the failure being saved")

	state := env.state()
	require.Zero(t, state.ErrorCount, "no failure was saved on the row")
	require.NotNil(t, state.NextSyncAt)
	require.True(t, state.NextSyncAt.Equal(*dueAt), "the row keeps the next_sync_at it had before the attempt")

	// The row is still due, so the next tick enqueues a new sync of it.
	env.runTick()
	require.Equal(t, int64(2), env.jobCount())
	require.Eventually(t, func() bool { return env.provider.calls.Load() == 2 }, 20*time.Second, 50*time.Millisecond,
		"the tick's sync never ran")
}
