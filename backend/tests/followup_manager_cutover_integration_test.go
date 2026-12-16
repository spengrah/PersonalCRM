// Integration coverage for FollowUpManager.
//
// Acceptance matrix:
//   - Backdated outbound (non-manual) → no contact_task row, no Todoist call.
//     Closes #267. Covered by TestIntegration_FollowUpManager_BackdatedOutbound.
//   - Out-of-order delivery (inbound at T, outbound at T-1d) → guard 2
//     fires; no follow-up created. Covered by
//     TestIntegration_FollowUpManager_OutOfOrderSkips.
//   - Cutover outbound-fresh → pending_remote_create row inserted + Todoist
//     create job enqueued inside the event tx. Covered by
//     TestIntegration_FollowUpManager_OutboundFreshCreatesPendingRow.
//   - Inbound completion → existing pending_remote_create row transitions to
//     completed in tx; create worker handles the close-while-pending race
//     itself (single-owner). Covered by
//     TestIntegration_FollowUpManager_InboundCompletesPending.
//   - Manual source bypasses the backdated guard. Covered by
//     TestIntegration_FollowUpManager_ManualSourceBypassesBackdatedGuard.
//
// These tests exercise the consumer's HandleEvent against a live DB,
// focusing on observable SQL side-effects (contact_task rows + states +
// river_job enqueues). Worker-level Todoist behavior is unit-tested in
// consumer/todoist_followup_workers_test.go with a Todoist client mock;
// the create worker's three-phase body isn't re-exercised here because
// the phase 2 HTTP call requires a real or mocked Todoist server
// harness beyond the scope of a DB integration test.
package tests

import (
	"context"
	"encoding/json"
	"errors"
	"personal-crm/backend/tests/testsupport"
	"testing"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/config"
	"personal-crm/backend/internal/consumer"
	"personal-crm/backend/internal/consumer/consumerjobs"
	"personal-crm/backend/internal/contacttask"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/events"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/internal/todoist"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newFollowUpIntegrationDB returns a per-test isolated DB clone for the
// followup integration tests. Each clone owns a private river_job table, so
// the fixed external_task_id fixtures these tests use no longer collide under
// t.Parallel(). newIsolatedRiverTestDB registers the clone-drop + pool-close
// cleanups, so the returned closeFn is a no-op kept for call-site stability.
func newFollowUpIntegrationDB(t *testing.T) (*db.Database, func()) {
	t.Helper()
	ctx := t.Context()
	database, _ := newIsolatedRiverTestDB(t, ctx)
	return database, func() {}
}

// followUpIntegrationEnv bundles the repos + consumer the cutover tests
// share. The tests use their own river client (not the test-event-bus
// harness) because follow-up create / close jobs need to stay in the
// enqueued state for inspection — we don't want a worker to pick them
// up and HTTP out to a nonexistent Todoist.
type followUpIntegrationEnv struct {
	database    *db.Database
	gen         *factory.Generator
	contactRepo *repository.ContactRepository
	taskRepo    *repository.ContactTaskRepository
	interRepo   *repository.InteractionRepository
	eventRepo   *repository.EventRepository
	claimRepo   *repository.EventConsumerClaimRepository
	riverClient *river.Client[pgx.Tx]
	manager     *consumer.FollowUpManager
	bus         *events.Bus
	settings    consumer.TodoistSettingsFunc
	watchdog    config.WatchdogConfig
	// decisions is populated by the DecisionObserver installed on the
	// manager; integration tests inspect it to assert on the manager's
	// terminal classification (action, skip reason) for each branch
	// without a DB round trip.
	decisions *[]consumer.Decision
}

// newFollowUpIntegrationEnv builds a FollowUpManager with a real river
// client that has NO worker registered for the Todoist follow-up
// create/close kinds. That lets these tests assert on the river_job
// table (presence + kind + args) without the worker actually running
// and drifting state during assertions.
func newFollowUpIntegrationEnv(t *testing.T) (*followUpIntegrationEnv, func()) {
	t.Helper()
	database, closeFn := newFollowUpIntegrationDB(t)
	ctx := t.Context()

	contactRepo := repository.NewContactRepository(database.Queries)
	contactRepo.SetPool(database.Pool)
	taskRepo := repository.NewContactTaskRepository(database.Queries)
	interRepo := repository.NewInteractionRepository(database.Queries)
	eventRepo := repository.NewEventRepository(database.Queries)
	claimRepo := repository.NewEventConsumerClaimRepository(database.Queries)

	// River client with zero workers — jobs enqueue into river_job but
	// never run. Exactly what we need to assert on enqueue + dedupe
	// without worker-driven HTTP side effects.
	workers := river.NewWorkers()
	river.AddWorker(workers, &followUpTestNoopOp{})
	// PublishTx's fanout for interaction.recorded enqueues Cadence +
	// FollowUpManager jobs; those kinds must be registered even though
	// the test never runs them.
	river.AddWorker(workers, &followUpTestNoopCadence{})
	river.AddWorker(workers, &followUpTestNoopFollowUpMgr{})
	river.AddWorker(workers, &followUpTestNoopInteractionRec{})
	riverClient, err := river.NewClient(riverpgxv5.New(database.Pool), &river.Config{
		Queues: map[string]river.QueueConfig{
			river.QueueDefault: {MaxWorkers: 1},
		},
		Workers:  workers,
		TestOnly: true,
	})
	require.NoError(t, err)
	bus := events.NewBus(database.Pool, riverClient, eventRepo)

	settings := func(context.Context) (*todoist.Settings, string, error) {
		return &todoist.Settings{
			ProjectID:             "proj-test",
			LabelName:             "followup",
			IntegrationInstanceID: "inst-test",
		}, "token-test", nil
	}

	watchdog := config.TestConfig().Watchdog
	if watchdog.WeeklyDays == 0 {
		watchdog = config.WatchdogConfig{
			WeeklyDays: 3, BiweeklyDays: 5, MonthlyDays: 7,
			QuarterlyDays: 14, BiannualDays: 21, AnnualDays: 21,
		}
	}
	manager := consumer.NewFollowUpManager(
		consumer.FollowUpModeCutover,
		claimRepo,
		contactRepo,
		taskRepo,
		taskRepo,
		interRepo,
		riverClient,
		settings,
		"http://localhost:3000",
		watchdog,
	)
	var decisions []consumer.Decision
	manager.SetDecisionObserver(func(d consumer.Decision) {
		decisions = append(decisions, d)
	})

	gen, _ := migrationGenerator(t)
	env := &followUpIntegrationEnv{
		database:    database,
		gen:         gen,
		contactRepo: contactRepo,
		taskRepo:    taskRepo,
		interRepo:   interRepo,
		eventRepo:   eventRepo,
		claimRepo:   claimRepo,
		riverClient: riverClient,
		manager:     manager,
		bus:         bus,
		settings:    settings,
		watchdog:    watchdog,
		decisions:   &decisions,
	}
	return env, func() {
		// Don't Start() the client — no workers, and we only want the
		// database-side InsertTx path. Stop is a no-op on an unstarted
		// client but call it for symmetry.
		_ = riverClient.Stop(ctx)
		closeFn()
	}
}

// followUpTestNoopOp satisfies river's "known kind" requirement for the
// unified todoist_task_op kind so InsertTx succeeds; Work never runs
// because we never call Start().
type followUpTestNoopOp struct {
	river.WorkerDefaults[consumerjobs.TodoistTaskOpArgs]
}

func (*followUpTestNoopOp) Work(context.Context, *river.Job[consumerjobs.TodoistTaskOpArgs]) error {
	return nil
}

type followUpTestNoopCadence struct {
	river.WorkerDefaults[consumerjobs.CadenceUpdaterJobArgs]
}

func (*followUpTestNoopCadence) Work(context.Context, *river.Job[consumerjobs.CadenceUpdaterJobArgs]) error {
	return nil
}

type followUpTestNoopFollowUpMgr struct {
	river.WorkerDefaults[consumerjobs.FollowUpManagerJobArgs]
}

func (*followUpTestNoopFollowUpMgr) Work(context.Context, *river.Job[consumerjobs.FollowUpManagerJobArgs]) error {
	return nil
}

type followUpTestNoopInteractionRec struct {
	river.WorkerDefaults[consumerjobs.InteractionRecorderJobArgs]
}

func (*followUpTestNoopInteractionRec) Work(context.Context, *river.Job[consumerjobs.InteractionRecorderJobArgs]) error {
	return nil
}

// seedContact creates a contact with an optional cadence.
func (e *followUpIntegrationEnv) seedContact(t *testing.T, cadenceStr string) *repository.Contact {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	req := repository.CreateContactRequest{FullName: e.gen.Contact(factory.WithNoMethods()).FullName}
	if cadenceStr != "" {
		req.Cadence = &cadenceStr
	}
	c, err := e.contactRepo.CreateContact(ctx, req)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = e.contactRepo.HardDeleteContact(ctx, c.ID)
	})
	return c
}

// recordedEnv builds a V2 interaction.recorded envelope + inserts the
// event row (so event_consumer_claim.TryClaimTx's FK is valid).
func (e *followUpIntegrationEnv) recordedEnv(
	t *testing.T, contactID uuid.UUID, direction, source string, occurredAt time.Time, cadenceStr string,
) *events.Envelope {
	t.Helper()
	payload := events.InteractionRecordedPayload{
		Version:       2,
		ContactID:     contactID,
		InteractionID: uuid.New(),
		Direction:     direction,
		OccurredAt:    occurredAt,
		Source:        source,
	}
	if cadenceStr != "" {
		payload.PrevCadenceValue = &cadenceStr
	}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	env := &events.Envelope{
		ID:         uuid.New(),
		Kind:       events.KindInteractionRecorded,
		Source:     source,
		SourceID:   uuid.NewString(),
		Payload:    raw,
		ObservedAt: occurredAt,
	}
	ctx := t.Context()
	// Insert the event row so claim + shadow FK constraints hold.
	require.NoError(t, pgx.BeginTxFunc(ctx, e.database.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return e.bus.PublishTx(ctx, tx, env)
	}))
	return env
}

// countContactTaskRows counts follow-up tasks for the contact.
func (e *followUpIntegrationEnv) countContactTaskRows(t *testing.T, contactID uuid.UUID) int {
	t.Helper()
	ctx := t.Context()
	rows, err := e.taskRepo.ListContactTasksFiltered(ctx, contactID, nil, nil, ptr(contacttask.LifecycleFollowUpLoop))
	require.NoError(t, err)
	return len(rows)
}

// countOpJobs returns the count of todoist_task_op river_job rows for a
// contact_task id + op verb.
func (e *followUpIntegrationEnv) countOpJobs(t *testing.T, contactTaskID uuid.UUID, op string) int {
	t.Helper()
	ctx := t.Context()
	n, err := e.taskRepo.CountTodoistOpJobsByOp(ctx, contactTaskID, op)
	require.NoError(t, err)
	return int(n)
}

func ptr[T any](v T) *T { return &v }

// applyInEventTx opens a tx, calls manager.HandleEvent inside, and
// commits. All remote effects leave via op jobs enqueued in that tx.
func (e *followUpIntegrationEnv) applyInEventTx(t *testing.T, env *events.Envelope) {
	t.Helper()
	ctx := t.Context()
	err := pgx.BeginTxFunc(ctx, e.database.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return e.manager.HandleEvent(ctx, tx, env)
	})
	require.NoError(t, err)
}

// TestIntegration_FollowUpManager_BackdatedOutbound asserts guard 1: a
// 90-day-old telegram outbound with weekly cadence (3-day watchdog)
// produces a skip observation and NO contact_task row. Closes #267.
func TestIntegration_FollowUpManager_BackdatedOutbound(t *testing.T) {
	t.Parallel()
	testsupport.RequireDatabase(t)
	env, cleanup := newFollowUpIntegrationEnv(t)
	defer cleanup()
	contact := env.seedContact(t, "weekly")

	occurred := accelerated.GetCurrentTime().Add(-90 * 24 * time.Hour)
	recorded := env.recordedEnv(t, contact.ID, repository.InteractionDirectionOutbound, repository.InteractionSourceTelegram, occurred, "weekly")

	env.applyInEventTx(t, recorded)

	assert.Equal(t, 0, env.countContactTaskRows(t, contact.ID), "backdated outbound must not create a contact_task row")

	// Decision classification: skip with reason=backdated.
	require.Len(t, *env.decisions, 1)
	d := (*env.decisions)[0]
	assert.Equal(t, repository.FollowUpActionSkip, d.Action)
	assert.Equal(t, repository.FollowUpSkipReasonBackdated, d.SkipReason)
}

// TestIntegration_FollowUpManager_ManualSourceBypassesBackdatedGuard
// asserts that a 90-day-old MANUAL outbound is NOT skipped by guard 1;
// it proceeds to create the pending_remote_create row.
func TestIntegration_FollowUpManager_ManualSourceBypassesBackdatedGuard(t *testing.T) {
	t.Parallel()
	testsupport.RequireDatabase(t)
	env, cleanup := newFollowUpIntegrationEnv(t)
	defer cleanup()
	contact := env.seedContact(t, "weekly")

	occurred := accelerated.GetCurrentTime().Add(-90 * 24 * time.Hour)
	recorded := env.recordedEnv(t, contact.ID, repository.InteractionDirectionOutbound, repository.InteractionSourceManual, occurred, "weekly")

	env.applyInEventTx(t, recorded)

	assert.Equal(t, 1, env.countContactTaskRows(t, contact.ID),
		"manual source must bypass the backdated guard and create a pending_remote_create row")
}

// TestIntegration_FollowUpManager_OutOfOrderSkips asserts guard 2: if
// an inbound response is already on record after the outbound's
// occurred_at, the outbound is skipped.
func TestIntegration_FollowUpManager_OutOfOrderSkips(t *testing.T) {
	t.Parallel()
	testsupport.RequireDatabase(t)
	env, cleanup := newFollowUpIntegrationEnv(t)
	defer cleanup()
	ctx := t.Context()
	contact := env.seedContact(t, "weekly")

	// Record an inbound at T+1h FIRST — this is the "response after the
	// outbound" guard 2 checks for.
	outboundAt := accelerated.GetCurrentTime().Add(-1 * time.Hour)
	inboundAt := outboundAt.Add(1 * time.Hour)
	_, err := env.interRepo.CreateInteraction(ctx, repository.CreateInteractionRequest{
		ContactID:  contact.ID,
		Source:     repository.InteractionSourceTelegram,
		OccurredAt: inboundAt,
		Direction:  repository.InteractionDirectionInbound,
	})
	require.NoError(t, err)

	// Now publish the "older" outbound — guard 2 should fire.
	recorded := env.recordedEnv(t, contact.ID, repository.InteractionDirectionOutbound, repository.InteractionSourceTelegram, outboundAt, "weekly")
	env.applyInEventTx(t, recorded)

	assert.Equal(t, 0, env.countContactTaskRows(t, contact.ID), "out-of-order outbound must not create a follow-up")
	require.Len(t, *env.decisions, 1)
	d := (*env.decisions)[0]
	assert.Equal(t, repository.FollowUpActionSkip, d.Action)
	assert.Equal(t, repository.FollowUpSkipReasonOutOfOrder, d.SkipReason)
}

// TestIntegration_FollowUpManager_OutboundFreshCreatesPendingRow asserts
// the cutover happy-path: an outbound with weekly cadence + no prior
// response yields a pending_remote_create row with a non-empty
// idempotency key, and enqueues a TodoistFollowUpCreateJob.
func TestIntegration_FollowUpManager_OutboundFreshCreatesPendingRow(t *testing.T) {
	t.Parallel()
	testsupport.RequireDatabase(t)
	env, cleanup := newFollowUpIntegrationEnv(t)
	defer cleanup()
	ctx := t.Context()
	contact := env.seedContact(t, "weekly")

	occurred := accelerated.GetCurrentTime()
	recorded := env.recordedEnv(t, contact.ID, repository.InteractionDirectionOutbound, repository.InteractionSourceTelegram, occurred, "weekly")
	env.applyInEventTx(t, recorded)

	pending, err := env.taskRepo.FindPendingFollowUp(ctx, contact.ID)
	require.NoError(t, err)
	require.NotNil(t, pending)
	assert.Equal(t, repository.ContactTaskStatePendingRemoteCreate, pending.State, "step-1 insert lands in state=pending_remote_create")
	assert.Empty(t, pending.ExternalTaskID, "step-1 insert has empty external_task_id until step-2 finalize")
	require.NotNil(t, pending.IdempotencyKey, "step-1 insert must populate idempotency_key")
	assert.NotEmpty(t, *pending.IdempotencyKey)

	// E2 call-site wire-format lock: the stored marker_json must decode to
	// (reach_out, followup_loop) with the contact's id and the configured
	// integration instance — proving the follow-up create passes the correct
	// fields to EncodeMarker.
	markerJSON, ok := pending.Metadata["marker_json"].(string)
	require.True(t, ok, "pending follow-up metadata must carry marker_json")
	marker, ok := contacttask.DecodeMarker(markerJSON)
	require.True(t, ok, "marker_json must decode as a CRM marker")
	assert.Equal(t, contact.ID.String(), marker.ContactID)
	assert.Equal(t, contacttask.KindReachOut, marker.Kind)
	assert.Equal(t, contacttask.LifecycleFollowUpLoop, marker.Lifecycle)
	assert.Equal(t, "inst-test", marker.Instance)

	// river_job row: kind=todoist_task_op with op=create for this row.
	n := env.countOpJobs(t, pending.ID, consumerjobs.TaskOpCreate)
	assert.Equal(t, 1, n, "a single create op must be enqueued in the same tx")

	// Decision classification: create action with matching idempotency key.
	require.Len(t, *env.decisions, 1)
	d := (*env.decisions)[0]
	assert.Equal(t, repository.FollowUpActionCreate, d.Action)
	require.NotNil(t, d.WouldIdempotencyKey)
	assert.Equal(t, *pending.IdempotencyKey, *d.WouldIdempotencyKey)
	_ = recorded // envelope id is no longer read after decision-observer move
}

// TestIntegration_FollowUpManager_InboundCompletesPending asserts that
// when a pending_remote_create follow-up exists and an inbound fires,
// the row transitions to state='completed' and — per the single-owner
// rule — NO TodoistFollowUpCloseJob is enqueued (create worker will
// handle the race when it runs).
func TestIntegration_FollowUpManager_InboundCompletesPending(t *testing.T) {
	t.Parallel()
	testsupport.RequireDatabase(t)
	env, cleanup := newFollowUpIntegrationEnv(t)
	defer cleanup()
	ctx := t.Context()
	contact := env.seedContact(t, "weekly")

	// Seed a pending_remote_create row via the outbound path first.
	occurred := accelerated.GetCurrentTime()
	outboundEnv := env.recordedEnv(t, contact.ID, repository.InteractionDirectionOutbound, repository.InteractionSourceTelegram, occurred, "weekly")
	env.applyInEventTx(t, outboundEnv)
	pending, err := env.taskRepo.FindPendingFollowUp(ctx, contact.ID)
	require.NoError(t, err)
	require.NotNil(t, pending)
	assert.Equal(t, repository.ContactTaskStatePendingRemoteCreate, pending.State)

	// Then publish an inbound response. It should transition the
	// pending row to completed in the event tx.
	inboundEnv := env.recordedEnv(t, contact.ID, repository.InteractionDirectionInbound, repository.InteractionSourceTelegram, occurred.Add(1*time.Hour), "weekly")
	env.applyInEventTx(t, inboundEnv)

	got, err := env.taskRepo.GetContactTask(ctx, pending.ID)
	require.NoError(t, err)
	assert.Equal(t, repository.ContactTaskStateCompleted, got.State, "inbound must flip pending_remote_create → completed")

	// Single-owner rule: no close op enqueued for a pending_remote_create
	// row. The create op's finalize handles the create-then-close race.
	closeN := env.countOpJobs(t, pending.ID, consumerjobs.TaskOpClose)
	assert.Equal(t, 0, closeN, "single-owner rule: no close op when pending row was still pending_remote_create")

	// Decision classification: outbound→create, then inbound→complete.
	require.Len(t, *env.decisions, 2)
	assert.Equal(t, repository.FollowUpActionCreate, (*env.decisions)[0].Action)
	assert.Equal(t, repository.FollowUpActionComplete, (*env.decisions)[1].Action)
	_ = inboundEnv // envelope id is no longer read after decision-observer move
}

// TestIntegration_FollowUpManager_DuplicateEventClaimBlocks asserts
// that replaying the same event envelope a second time finds the
// existing claim and returns early without inserting a duplicate row.
// Guards the durable-dedupe invariant: two deliveries of the same
// event never both land follow-up work.
func TestIntegration_FollowUpManager_DuplicateEventClaimBlocks(t *testing.T) {
	t.Parallel()
	testsupport.RequireDatabase(t)
	env, cleanup := newFollowUpIntegrationEnv(t)
	defer cleanup()
	contact := env.seedContact(t, "weekly")
	ctx := t.Context()

	occurred := accelerated.GetCurrentTime()
	recorded := env.recordedEnv(t, contact.ID, repository.InteractionDirectionOutbound, repository.InteractionSourceTelegram, occurred, "weekly")
	env.applyInEventTx(t, recorded)

	first, err := env.taskRepo.FindPendingFollowUp(ctx, contact.ID)
	require.NoError(t, err)
	require.NotNil(t, first)

	// Replay the same envelope — the claim already exists, so the
	// consumer returns nil immediately.
	env.applyInEventTx(t, recorded)

	rows, err := env.taskRepo.ListContactTasksFiltered(ctx, contact.ID, nil, nil, ptr(contacttask.LifecycleFollowUpLoop))
	require.NoError(t, err)
	require.Len(t, rows, 1, "replay must not insert a duplicate row — claim dedupe enforcement")
	assert.Equal(t, first.ID, rows[0].ID, "same row returned on replay")
}

// TestIntegration_FollowUpManager_UniqueLiveCollisionRecovers forces
// the savepoint recovery path by driving two concurrent outbound
// HandleEvent calls for the same contact. Each tx opens its own DB
// session, both pass guard 3 (neither sees a pending follow-up), and
// one hits idx_contact_task_followup_unique_live when inserting.
// The losing tx must recover via savepoint rollback + refresh rather
// than aborting the outer interaction tx.
//
// Uses SERIALIZABLE isolation to make the race deterministic: both
// txs observe an empty guard-3 snapshot, then the second tx's insert
// collides and triggers the recovery. We don't need goroutines — we
// can just open two sequential txs that each keep their snapshot open
// past their own guard-3 read.
func TestIntegration_FollowUpManager_UniqueLiveCollisionRecovers(t *testing.T) {
	t.Parallel()
	testsupport.RequireDatabase(t)
	env, cleanup := newFollowUpIntegrationEnv(t)
	defer cleanup()
	ctx := context.WithoutCancel(t.Context())
	contact := env.seedContact(t, "weekly")

	// Build two distinct envelopes for the same contact so the consumer
	// takes distinct claims (event_consumer_claim is keyed by event_id).
	eventAOccurred := accelerated.GetCurrentTime().Add(-2 * time.Hour)
	eventBOccurred := accelerated.GetCurrentTime().Add(-1 * time.Hour)
	envA := env.recordedEnv(t, contact.ID, repository.InteractionDirectionOutbound, repository.InteractionSourceTelegram, eventAOccurred, "weekly")
	envB := env.recordedEnv(t, contact.ID, repository.InteractionDirectionOutbound, repository.InteractionSourceTelegram, eventBOccurred, "weekly")

	// Open tx A and run guard 3 by starting HandleEvent inside tx A.
	// We can't cleanly pause mid-HandleEvent, so instead we simulate
	// the race by: (1) opening tx A with REPEATABLE READ, snapshotting
	// before any follow-up row exists; (2) starting tx B, running
	// HandleEvent to completion (winner inserts the row); (3) resuming
	// tx A — it still sees no row in its snapshot, so its insert hits
	// the unique index and triggers recovery. After A commits, only
	// one row exists.
	txA, err := env.database.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	require.NoError(t, err)
	defer func() { _ = txA.Rollback(ctx) }()

	// Prime tx A's snapshot with a no-op read so the snapshot is taken
	// BEFORE tx B commits.
	_, err = env.taskRepo.FindPendingFollowUpTx(ctx, txA, contact.ID)
	require.True(t, err == nil || errors.Is(err, db.ErrNotFound))

	// Tx B: full HandleEvent, commits. Winner row is now visible to new
	// transactions but NOT to tx A's snapshot.
	_, err = txA.Conn().Exec(ctx, "-- snapshot primed")
	require.NoError(t, err)

	require.NoError(t, runHandleEventInFreshTx(ctx, env, envB))

	// Tx A: HandleEvent. Guard 3 reads txA's snapshot → no row.
	// The insert hits idx_contact_task_followup_unique_live → savepoint
	// rollback → recovery via re-read of the winner's row → refresh.
	// NOTE: the re-read after savepoint rollback uses the outer tx
	// (tx A) which STILL doesn't see the winner in REPEATABLE READ,
	// so the recovery path falls through to "no live row on re-read;
	// skipping" and returns nil. The outer tx must commit cleanly.
	err = env.manager.HandleEvent(ctx, txA, envA)
	require.NoError(t, err, "savepoint recovery must not bubble an error out to the outer tx")
	require.NoError(t, txA.Commit(ctx))

	// Only one follow-up row exists.
	rows, err := env.taskRepo.ListContactTasksFiltered(ctx, contact.ID, nil, nil, ptr(contacttask.LifecycleFollowUpLoop))
	require.NoError(t, err)
	require.Len(t, rows, 1, "collision recovery must not insert a duplicate row")
}

// runHandleEventInFreshTx opens a fresh tx on the pool, runs
// HandleEvent, and commits. Used by the concurrency test so it can
// drive a second consumer invocation while another tx holds an older
// snapshot.
func runHandleEventInFreshTx(ctx context.Context, env *followUpIntegrationEnv, envelope *events.Envelope) error {
	return pgx.BeginTxFunc(ctx, env.database.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return env.manager.HandleEvent(ctx, tx, envelope)
	})
}

// raceAfterFirstPendingRead runs race once, right after the manager's first
// pending-follow-up read (guard 3), so a competing writer can commit a row
// that read did not see.
type raceAfterFirstPendingRead struct {
	*repository.ContactTaskRepository
	race func()
}

func (r *raceAfterFirstPendingRead) FindPendingFollowUpTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID) (*repository.ContactTask, error) {
	task, err := r.ContactTaskRepository.FindPendingFollowUpTx(ctx, tx, contactID)
	if race := r.race; race != nil {
		r.race = nil
		race()
	}
	return task, err
}

// TestIntegration_FollowUpManager_UniqueLiveCollisionRefreshesWinner covers
// the collision path at READ COMMITTED, the isolation production runs at.
// The winner commits after the loser's guard 3, so the loser's insert hits
// idx_contact_task_followup_unique_live; the re-read after the savepoint
// rollback sees the winner's row, and the loser refreshes it.
func TestIntegration_FollowUpManager_UniqueLiveCollisionRefreshesWinner(t *testing.T) {
	t.Parallel()
	testsupport.RequireDatabase(t)
	env, cleanup := newFollowUpIntegrationEnv(t)
	defer cleanup()
	ctx := t.Context()
	contact := env.seedContact(t, "weekly")

	winnerOccurred := accelerated.GetCurrentTime().Add(-2 * time.Hour)
	loserOccurred := accelerated.GetCurrentTime().Add(-1 * time.Hour)
	envWinner := env.recordedEnv(t, contact.ID, repository.InteractionDirectionOutbound, repository.InteractionSourceTelegram, winnerOccurred, "weekly")
	envLoser := env.recordedEnv(t, contact.ID, repository.InteractionDirectionOutbound, repository.InteractionSourceTelegram, loserOccurred, "weekly")

	reader := &raceAfterFirstPendingRead{
		ContactTaskRepository: env.taskRepo,
		race: func() {
			require.NoError(t, runHandleEventInFreshTx(ctx, env, envWinner))
		},
	}
	loser := consumer.NewFollowUpManager(
		consumer.FollowUpModeCutover,
		env.claimRepo,
		env.contactRepo,
		reader,
		env.taskRepo,
		env.interRepo,
		env.riverClient,
		env.settings,
		"http://localhost:3000",
		env.watchdog,
	)
	var decisions []consumer.Decision
	loser.SetDecisionObserver(func(d consumer.Decision) {
		decisions = append(decisions, d)
	})

	require.NoError(t, pgx.BeginTxFunc(ctx, env.database.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return loser.HandleEvent(ctx, tx, envLoser)
	}), "collision recovery must not bubble an error out to the outer tx")

	rows, err := env.taskRepo.ListContactTasksFiltered(ctx, contact.ID, nil, nil, ptr(contacttask.LifecycleFollowUpLoop))
	require.NoError(t, err)
	require.Len(t, rows, 1, "collision recovery must not insert a duplicate row")
	require.Len(t, decisions, 1)
	assert.Equal(t, repository.FollowUpActionRefresh, decisions[0].Action, "the loser refreshes the winner's row")
	require.NotNil(t, decisions[0].ContactTaskID)
	assert.Equal(t, rows[0].ID, *decisions[0].ContactTaskID)
	assert.Equal(t, 1, env.countOpJobs(t, rows[0].ID, consumerjobs.TaskOpUpdateDeadline), "the refresh pushes the advanced deadline")
}

// TestIntegration_FollowUpManager_InboundClosesFinalizedRow asserts the
// post-update close-decision path: when a pending_remote_create row has
// been finalized to managed + populated external_task_id between guard 3
// and the completion update, the close job MUST still be enqueued.
// Pre-update state said "pending, skip close" but the row is actually
// finalized; post-update state carries the external_task_id which is
// the authoritative signal.
func TestIntegration_FollowUpManager_InboundClosesFinalizedRow(t *testing.T) {
	t.Parallel()
	testsupport.RequireDatabase(t)
	env, cleanup := newFollowUpIntegrationEnv(t)
	defer cleanup()
	ctx := t.Context()
	contact := env.seedContact(t, "weekly")

	// Seed a fully-finalized follow-up row: state=managed with a
	// populated external_task_id, as if the create worker already ran.
	occurred := accelerated.GetCurrentTime()
	outbound := env.recordedEnv(t, contact.ID, repository.InteractionDirectionOutbound, repository.InteractionSourceTelegram, occurred, "weekly")
	env.applyInEventTx(t, outbound)
	pending, err := env.taskRepo.FindPendingFollowUp(ctx, contact.ID)
	require.NoError(t, err)
	require.NotNil(t, pending)

	// Finalize the row to managed + external_task_id directly (simulating
	// the create worker's phase 3 write).
	require.NoError(t, pgx.BeginTxFunc(ctx, env.database.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		_, err := env.taskRepo.UpdateContactTaskExternalIDTx(ctx, tx, pending.ID, "ext-finalized-"+uuid.NewString()[:8])
		return err
	}))

	// Now publish an inbound response. The consumer must enqueue a close
	// job because the row now has an external_task_id.
	inbound := env.recordedEnv(t, contact.ID, repository.InteractionDirectionInbound, repository.InteractionSourceTelegram, occurred.Add(1*time.Hour), "weekly")
	env.applyInEventTx(t, inbound)

	got, err := env.taskRepo.GetContactTask(ctx, pending.ID)
	require.NoError(t, err)
	assert.Equal(t, repository.ContactTaskStateCompleted, got.State)
	assert.NotEmpty(t, got.ExternalTaskID, "external_task_id preserved through state update")

	closeN := env.countOpJobs(t, pending.ID, consumerjobs.TaskOpClose)
	assert.Equal(t, 1, closeN, "inbound on a finalized row must enqueue a close op (post-update state check)")
}

// recordOutboundRow stores an outbound interaction for the contact without
// running the follow-up manager on it, so it counts as a participation the
// guards read and opens no follow-up of its own.
func (e *followUpIntegrationEnv) recordOutboundRow(t *testing.T, contactID uuid.UUID, at time.Time) {
	t.Helper()
	_, err := e.interRepo.CreateInteraction(t.Context(), repository.CreateInteractionRequest{
		ContactID:  contactID,
		Source:     repository.InteractionSourceTelegram,
		OccurredAt: at,
		Direction:  repository.InteractionDirectionOutbound,
	})
	require.NoError(t, err)
}

// lastDecision is the manager's most recent classification.
func (e *followUpIntegrationEnv) lastDecision(t *testing.T) consumer.Decision {
	t.Helper()
	require.NotEmpty(t, *e.decisions)
	return (*e.decisions)[len(*e.decisions)-1]
}

// followUpPath is one way a recording of an interaction reaches the follow-up
// manager: the interaction.recorded event (HandleEvent), or the direct call
// (ApplyInteraction) that Anarlog sessions, recordings that publish no event,
// and email and messaging extensions and promotions make.
type followUpPath struct {
	name   string
	source string
	direct bool
}

var followUpPaths = []followUpPath{
	{name: "event, synced", source: repository.InteractionSourceTelegram},
	{name: "event, manual", source: repository.InteractionSourceManual},
	{name: "direct, meeting note", source: repository.InteractionSourceAnarlogSessions, direct: true},
}

// record runs an interaction of direction at at through path's entry to the
// manager, in its own committed tx.
func (e *followUpIntegrationEnv) record(t *testing.T, path followUpPath, contactID uuid.UUID, direction string, at time.Time) {
	t.Helper()
	if !path.direct {
		e.applyInEventTx(t, e.recordedEnv(t, contactID, direction, path.source, at, "weekly"))
		return
	}
	ctx := t.Context()
	require.NoError(t, pgx.BeginTxFunc(ctx, e.database.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return e.manager.ApplyInteraction(ctx, tx, repository.ApplyInteractionRequest{
			ContactID: contactID, Direction: direction, Source: path.source, OccurredAt: at,
		})
	}))
}

// TestIntegration_FollowUpManager_OlderOutboundLeavesFollowUps records an
// outbound older than the contact's latest outbound through each path. It
// opens no follow-up and leaves a live one's deadline and awaited outbound as
// they were.
func TestIntegration_FollowUpManager_OlderOutboundLeavesFollowUps(t *testing.T) {
	t.Parallel()
	testsupport.RequireDatabase(t)
	for _, path := range followUpPaths {
		t.Run(path.name, func(t *testing.T) {
			// spec: CAD-012.not-latest-outbound-out-of-order
			t.Parallel()
			env, cleanup := newFollowUpIntegrationEnv(t)
			t.Cleanup(cleanup)
			ctx := t.Context()
			contact := env.seedContact(t, "weekly")
			latest := accelerated.GetCurrentTime().Add(-time.Hour)
			env.recordOutboundRow(t, contact.ID, latest)

			env.record(t, path, contact.ID, repository.InteractionDirectionOutbound, latest.Add(-48*time.Hour))
			assert.Equal(t, 0, env.countContactTaskRows(t, contact.ID), "an older outbound opens no follow-up")
			assert.Equal(t, repository.FollowUpSkipReasonOutOfOrder, env.lastDecision(t).SkipReason)

			env.applyInEventTx(t, env.recordedEnv(t, contact.ID, repository.InteractionDirectionOutbound, repository.InteractionSourceTelegram, latest, "weekly"))
			opened, err := env.taskRepo.FindPendingFollowUp(ctx, contact.ID)
			require.NoError(t, err)
			require.NotNil(t, opened)

			env.record(t, path, contact.ID, repository.InteractionDirectionOutbound, latest.Add(-24*time.Hour))
			got, err := env.taskRepo.FindPendingFollowUp(ctx, contact.ID)
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, opened.ID, got.ID)
			assert.Equal(t, opened.Metadata["due_date"], got.Metadata["due_date"], "an older outbound leaves the live follow-up's deadline")
			assert.Equal(t, opened.Metadata["awaited_outbound_at"], got.Metadata["awaited_outbound_at"], "an older outbound leaves the outbound the follow-up awaits")
			assert.Equal(t, 0, env.countOpJobs(t, got.ID, consumerjobs.TaskOpUpdateDeadline))
			assert.Equal(t, repository.FollowUpSkipReasonOutOfOrder, env.lastDecision(t).SkipReason)

			// An inbound between the older outbound and the awaited one
			// answers nothing the follow-up waits for.
			env.record(t, path, contact.ID, repository.InteractionDirectionInbound, latest.Add(-12*time.Hour))
			got, err = env.taskRepo.GetContactTask(ctx, opened.ID)
			require.NoError(t, err)
			assert.Equal(t, repository.ContactTaskStatePendingRemoteCreate, got.State, "a reply earlier than the awaited outbound leaves the follow-up open")
		})
	}
}

// TestIntegration_FollowUpManager_ReplyComparedWithAwaitedOutbound records
// replies through each path around the outbound a live follow-up awaits. One
// earlier than that outbound leaves the follow-up open; one later completes
// it, although a still later outbound is on record.
func TestIntegration_FollowUpManager_ReplyComparedWithAwaitedOutbound(t *testing.T) {
	t.Parallel()
	testsupport.RequireDatabase(t)
	for _, path := range followUpPaths {
		for _, direction := range []string{repository.InteractionDirectionInbound, repository.InteractionDirectionMutual} {
			t.Run(path.name+", "+direction, func(t *testing.T) {
				t.Parallel()
				env, cleanup := newFollowUpIntegrationEnv(t)
				t.Cleanup(cleanup)
				ctx := t.Context()
				contact := env.seedContact(t, "weekly")
				awaited := accelerated.GetCurrentTime().Add(-4 * time.Hour)
				env.applyInEventTx(t, env.recordedEnv(t, contact.ID, repository.InteractionDirectionOutbound, repository.InteractionSourceTelegram, awaited, "weekly"))
				pending, err := env.taskRepo.FindPendingFollowUp(ctx, contact.ID)
				require.NoError(t, err)
				require.NotNil(t, pending)

				// spec: CAD-015.earlier-reply-leaves-open
				env.record(t, path, contact.ID, direction, awaited.Add(-time.Hour))
				got, err := env.taskRepo.GetContactTask(ctx, pending.ID)
				require.NoError(t, err)
				assert.Equal(t, repository.ContactTaskStatePendingRemoteCreate, got.State, "a reply earlier than the awaited outbound leaves the follow-up open")
				assert.Equal(t, repository.FollowUpSkipReasonOutOfOrder, env.lastDecision(t).SkipReason)

				// spec: CAD-015.later-reply-completes
				env.recordOutboundRow(t, contact.ID, awaited.Add(2*time.Hour))
				env.record(t, path, contact.ID, direction, awaited.Add(time.Hour))
				got, err = env.taskRepo.GetContactTask(ctx, pending.ID)
				require.NoError(t, err)
				assert.Equal(t, repository.ContactTaskStateCompleted, got.State, "a reply later than the awaited outbound completes the follow-up")
			})
		}
	}
}

// TestIntegration_FollowUpManager_ReplyCompletesFollowUpWithoutAwaitedOutbound
// observes a live follow-up opened before the CRM recorded which outbound it
// awaits: any inbound completes it.
func TestIntegration_FollowUpManager_ReplyCompletesFollowUpWithoutAwaitedOutbound(t *testing.T) {
	// spec: CAD-015.earlier-reply-leaves-open
	t.Parallel()
	testsupport.RequireDatabase(t)
	env, cleanup := newFollowUpIntegrationEnv(t)
	defer cleanup()
	ctx := t.Context()
	contact := env.seedContact(t, "weekly")
	task, err := env.taskRepo.CreateContactTask(ctx, repository.CreateContactTaskRequest{
		ContactID: contact.ID, Provider: todoist.SourceName, Kind: contacttask.KindReachOut, Lifecycle: contacttask.LifecycleFollowUpLoop,
		State: string(repository.ContactTaskStateManaged), ExternalTaskID: "ext-legacy-" + uuid.NewString()[:8],
		Metadata: map[string]any{"due_date": "2026-01-01"},
	})
	require.NoError(t, err)

	env.applyInEventTx(t, env.recordedEnv(t, contact.ID, repository.InteractionDirectionInbound, repository.InteractionSourceManual, accelerated.GetCurrentTime().Add(-30*24*time.Hour), "weekly"))

	got, err := env.taskRepo.GetContactTask(ctx, task.ID)
	require.NoError(t, err)
	assert.Equal(t, repository.ContactTaskStateCompleted, got.State)
}

// silence "imported and not used" when rivertype isn't directly
// referenced on some tagged builds.
var _ rivertype.JobInsertResult
