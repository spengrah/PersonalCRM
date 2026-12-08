package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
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

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// authRecoveryProvider is an account-scoped provider whose Sync fails with
// the wrapped OAuth invalid_grant error the Google providers return while
// failing is set, and succeeds once it is cleared.
type authRecoveryProvider struct {
	cfg     syncpkg.SourceConfig
	calls   atomic.Int32
	failing atomic.Bool
}

func (p *authRecoveryProvider) Config() syncpkg.SourceConfig { return p.cfg }

func (p *authRecoveryProvider) ValidateCredentials(_ context.Context, _ *string) error {
	return nil
}

func (p *authRecoveryProvider) Sync(_ context.Context, _ *repository.SyncState, _ []repository.Contact) (*syncpkg.SyncResult, error) {
	p.calls.Add(1)
	if p.failing.Load() {
		// The chain internal/google builds: "list events: %w" over the
		// *url.Error net/http returns, over "refresh token: %w", over
		// oauth2's *RetrieveError.
		return &syncpkg.SyncResult{}, fmt.Errorf("list events: %w", &url.Error{
			Op:  "Get",
			URL: "https://www.googleapis.com/calendar/v3/calendars/primary/events",
			Err: fmt.Errorf("refresh token: %w", &oauth2.RetrieveError{
				ErrorCode:        "invalid_grant",
				ErrorDescription: "Token has been expired or revoked.",
			}),
		})
	}
	return &syncpkg.SyncResult{ItemsProcessed: 1}, nil
}

type authRecoveryJob struct {
	ID          int64
	State       string
	Attempt     int
	ScheduledAt time.Time
}

func (j authRecoveryJob) String() string {
	return fmt.Sprintf("job %d state=%s attempt=%d scheduled_at in %s",
		j.ID, j.State, j.Attempt, time.Until(j.ScheduledAt).Round(time.Second))
}

func authRecoveryJobs(t *testing.T, ctx context.Context, database *db.Database, source string) []authRecoveryJob {
	t.Helper()
	rows, err := database.Queries.ListSyncProviderAccountJobsBySourceForTest(ctx, source)
	require.NoError(t, err)
	jobs := make([]authRecoveryJob, 0, len(rows))
	for _, r := range rows {
		jobs = append(jobs, authRecoveryJob{
			ID:          r.ID,
			State:       string(r.State),
			Attempt:     int(r.Attempt),
			ScheduledAt: r.ScheduledAt,
		})
	}
	return jobs
}

// TestSync_AccountRecoversAfterRepeatedAuthFailures reproduces the stall of
// an account-scoped Google source whose OAuth token failed with invalid_grant
// fifteen times in a row and then works again.
//
// It runs the real SyncProviderAccountWorker and SchedulerTickWorker under a
// River client with the Config fields cmd/crm-api/main.go sets (no
// RetryPolicy) against real PostgreSQL. The row's single sync job is inserted
// through the production enqueue path and given the fourteen failed attempts
// production recorded; River then runs and fails the fifteenth attempt itself.
// Once the token works again, the scheduler tick and a "Sync now" press
// (SyncService.TriggerSync) ask for a sync. The correct end state is that a
// sync of the row runs and succeeds within seconds, leaving the row idle.
func TestSync_AccountRecoversAfterRepeatedAuthFailures(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database, cfg := newIsolatedRiverTestDB(t, ctx)

	const source = "auth_recovery_gcal"
	accountID := "auth-recovery-account"

	syncRepo := repository.NewSyncRepositoryWithPool(database.Queries, database.Pool)
	contactRepo := repository.NewContactRepository(database.Queries)
	registry := syncpkg.NewProviderRegistry()
	provider := &authRecoveryProvider{cfg: syncpkg.SourceConfig{
		Name:            source,
		DisplayName:     source,
		Strategy:        repository.SyncStrategyFetchAll,
		DefaultInterval: 15 * time.Minute,
		RequiresAccount: true,
	}}
	provider.failing.Store(true)
	registry.Register(provider)
	svc := service.NewSyncService(syncRepo, contactRepo, registry)

	workers := river.NewWorkers()
	river.AddWorker(workers, scheduler.NewSyncProviderAccountWorker(svc))
	river.AddWorker(workers, scheduler.NewSchedulerTickWorker(svc))
	client, err := river.NewClient(riverpgxv5.New(database.Pool), &river.Config{
		JobTimeout:   cfg.River.JobTimeout,
		Queues:       map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: cfg.River.WorkerConcurrency}},
		Workers:      workers,
		ErrorHandler: events.NewRiverErrorHandler(logger.Get()),
		Logger:       logger.NewSlogLogger(logger.Get()),
	})
	require.NoError(t, err)
	svc.SetRiverEnqueuer(client)

	past := accelerated.GetCurrentTime().Add(-time.Minute)
	_, err = syncRepo.CreateSyncState(ctx, repository.CreateSyncStateRequest{
		Source:     source,
		AccountID:  &accountID,
		Enabled:    true,
		Strategy:   repository.SyncStrategyFetchAll,
		NextSyncAt: &past,
	})
	require.NoError(t, err)

	enqueued, err := svc.EnqueueAccountSyncIfNotInFlight(ctx, source, &accountID)
	require.NoError(t, err)
	require.True(t, enqueued)
	jobs := authRecoveryJobs(t, ctx, database, source)
	require.Len(t, jobs, 1)
	jobID := jobs[0].ID

	// Give the job the fourteen invalid_grant attempts production recorded,
	// so River's own retry policy decides the delay after the fifteenth.
	attemptErrors := make([][]byte, 0, 14)
	for i := 1; i <= 14; i++ {
		b, err := json.Marshal(map[string]any{
			"at":      accelerated.GetCurrentTime().UTC().Add(-time.Duration(15-i) * time.Hour),
			"attempt": i,
			"error":   `list events: refresh token: oauth2: "invalid_grant" "Token has been expired or revoked."`,
		})
		require.NoError(t, err)
		attemptErrors = append(attemptErrors, b)
	}
	lastAttemptAt := accelerated.GetCurrentTime().UTC().Add(-14 * time.Hour)
	err = database.Queries.SetRiverJobPriorAttemptsForTest(ctx, db.SetRiverJobPriorAttemptsForTestParams{
		ID:          jobID,
		Attempt:     14,
		AttemptedAt: &lastAttemptAt,
		Errors:      attemptErrors,
		ScheduledAt: accelerated.GetCurrentTime().UTC(),
	})
	require.NoError(t, err)

	require.NoError(t, client.Start(ctx))
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		_ = client.Stop(stopCtx)
	})

	// Setup: River runs the fifteenth attempt, which fails with invalid_grant.
	// pollUntil runs the check in the test goroutine, where authRecoveryJobs may
	// call require.
	fifteenthFinished := func() bool {
		jobs = authRecoveryJobs(t, ctx, database, source)
		return len(jobs) == 1 && jobs[0].Attempt == 15 && jobs[0].State != "available" && jobs[0].State != "running"
	}
	if !pollUntil(fifteenthFinished, 30*time.Second) {
		t.Fatalf("fifteenth attempt never finished: sync jobs for the row: %v", jobs)
	}
	require.Equal(t, int32(1), provider.calls.Load(), "the fifteenth attempt called the provider once")
	failed, err := syncRepo.GetSyncStateBySource(ctx, source, &accountID)
	require.NoError(t, err)
	require.Equal(t, repository.SyncStatusError, failed.Status, "the failed attempt marks the row error")

	// The token works again. The scheduler tick runs and the user presses
	// "Sync now".
	provider.failing.Store(false)
	_, err = client.Insert(ctx, scheduler.SchedulerTickArgs{}, nil)
	require.NoError(t, err)
	require.NoError(t, svc.TriggerSync(ctx, source, &accountID))

	// Correct end state: a sync of the row runs and succeeds promptly.
	var state *repository.SyncState
	recovered := func() bool {
		state, err = syncRepo.GetSyncStateBySource(ctx, source, &accountID)
		require.NoError(t, err)
		return provider.calls.Load() > 1 && state.Status == repository.SyncStatusIdle
	}
	if !pollUntil(recovered, 20*time.Second) {
		t.Fatalf("no sync ran within 20s of the token working again and a scheduler tick and TriggerSync asking for one: "+
			"provider calls after recovery=%d, row status=%s error_count=%d, sync jobs for the row: %v",
			provider.calls.Load()-1, state.Status, state.ErrorCount, authRecoveryJobs(t, ctx, database, source))
	}
	require.Zero(t, state.ErrorCount)
	require.NotNil(t, state.LastSuccessfulSyncAt)
}

func pollUntil(cond func() bool, within time.Duration) bool {
	timeout := time.After(within)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		if cond() {
			return true
		}
		select {
		case <-timeout:
			return cond()
		case <-ticker.C:
		}
	}
}
