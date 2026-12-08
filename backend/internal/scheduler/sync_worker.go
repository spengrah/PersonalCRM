package scheduler

import (
	"context"
	"errors"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/logger"

	"github.com/riverqueue/river"
)

// SyncServiceForAccountSync is the narrow interface
// SyncProviderAccountWorker needs. service.SyncService satisfies it via
// RunAccountSync.
type SyncServiceForAccountSync interface {
	RunAccountSync(ctx context.Context, source string, accountID *string) error
}

// SyncProviderAccountWorker is the river.Worker for per-account sync
// jobs. It is a thin dispatcher to SyncService.RunAccountSync so that
// the business logic stays in the service layer.
type SyncProviderAccountWorker struct {
	river.WorkerDefaults[SyncProviderAccountArgs]
	svc SyncServiceForAccountSync
}

// NewSyncProviderAccountWorker constructs a SyncProviderAccountWorker
// over the given service.
func NewSyncProviderAccountWorker(svc SyncServiceForAccountSync) *SyncProviderAccountWorker {
	return &SyncProviderAccountWorker{svc: svc}
}

// Work implements river.Worker for SyncProviderAccountArgs.
//
// A failed sync ends its job with river.JobCancel, which keeps the error on
// the job and schedules no River retry: the row's next_sync_at is the one
// retry schedule for a failed sync, and the scheduler tick enqueues the row
// again once it is due. A River retry would be a second schedule, and while
// it waited as retryable the enqueue dedup would block every other sync of
// the row. The job ends this way even when the failure was not saved on the
// row, such as when the row could not be read or the write that saves the
// failure failed: the job's error then says why, and the row keeps the
// next_sync_at it had before the attempt.
//
// db.ErrNotFound is a terminal non-error (the sync_state was deleted;
// another attempt won't help).
func (w *SyncProviderAccountWorker) Work(ctx context.Context, job *river.Job[SyncProviderAccountArgs]) error {
	source := job.Args.Source
	err := w.svc.RunAccountSync(ctx, source, job.Args.AccountID)
	if err == nil {
		return nil
	}
	if errors.Is(err, db.ErrNotFound) {
		logger.Warn().
			Str("source", source).
			Msg("sync_provider_account: state not found; treating as terminal")
		return nil
	}
	return river.JobCancel(err)
}
