package consumer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/cadence"
	"personal-crm/backend/internal/config"
	"personal-crm/backend/internal/consumer/consumerjobs"
	"personal-crm/backend/internal/contacttask"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/events"
	"personal-crm/backend/internal/logger"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/todoist"

	"github.com/google/uuid"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

// followUpUniqueLiveIndex is the Postgres name of the partial unique
// index over live follow-up rows (see migration 041). A 23505 raised
// against this specific index means another concurrent writer has
// already inserted a pending follow-up for the same contact — recover
// by re-reading the existing row and routing to refresh.
const followUpUniqueLiveIndex = "idx_contact_task_followup_unique_live"

// isFollowUpLiveUniqueViolation returns true when err is a 23505 raised
// against idx_contact_task_followup_unique_live. Scoped narrowly so
// unrelated unique-violation surfaces (e.g. idempotency-key collisions
// from a crash-retried worker, or row-level checks) still propagate.
func isFollowUpLiveUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == pgerrcode.UniqueViolation && pgErr.ConstraintName == followUpUniqueLiveIndex
}

// FollowUpMode values mirror config.EventBusFollowUpMode*. Duplicated
// here so non-config callers don't import config just to name a mode.
//
// ModeOff is the emergency-override for disabling the consumer
// entirely; it is gated behind EVENT_BUS_FOLLOWUP_UNSAFE_ALLOW_OFF in
// config.Validate and is retained so rollback from the cutover series
// can silence the consumer without a code change.
const (
	FollowUpModeOff     = "off"
	FollowUpModeCutover = "cutover"
)

// ErrTodoistUnconfigured is the sentinel the TodoistSettingsFunc returns
// when Todoist is not wired (no account, no settings, missing label).
// The consumer treats it as a non-fatal skip so interaction recording
// doesn't roll back when the user has disabled Todoist integration.
// Matches the direct-path's best-effort degradation behavior — the
// local cadence advance still happens; only the follow-up Todoist task
// is skipped.
var ErrTodoistUnconfigured = errors.New("todoist integration not configured")

// contactTaskReader is the subset of ContactTaskRepository the consumer
// depends on for guard 3 (duplicate-pending check).
type contactTaskReader interface {
	FindPendingFollowUpTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID) (*repository.ContactTask, error)
}

// interactionResponseReader is the subset of InteractionRepository the
// consumer depends on for guard 2 (out-of-order delivery check).
type interactionResponseReader interface {
	HasParticipationAfterTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, outreachAt time.Time) (bool, error)
}

// followUpContactReader reads contact rows inside the caller's tx. Used
// by the cutover path to resolve cadence + full name for the Todoist
// task shape, and to synthesize the payload in ApplyInteraction direct
// invocations.
type followUpContactReader interface {
	GetContactTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*repository.Contact, error)
}

// followUpTaskWriter collects the contact_task mutation surface the
// cutover consumer needs. Tx-threaded throughout so the consumer's
// writes commit atomically with its claim.
type followUpTaskWriter interface {
	CreateContactTaskTx(ctx context.Context, tx pgx.Tx, req repository.CreateContactTaskRequest, idempotencyKey *string) (*repository.ContactTask, error)
	UpdateContactTaskStateTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, state repository.ContactTaskState) (*repository.ContactTask, error)
	UpdateContactTaskMetadataTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, metadata map[string]any) (*repository.ContactTask, error)
	UpdateContactTaskExternalIDTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, externalTaskID string) (*repository.ContactTask, error)
	SetContactTaskExternalIDOnlyTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, externalTaskID string) error
	GetContactTaskByIdempotencyKeyTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, key string) (*repository.ContactTask, error)
	GetContactTaskTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*repository.ContactTask, error)
}

// RiverInserter mirrors the repository.JobEnqueuer surface the consumer
// needs. Kept as a local alias so test doubles don't need to import the
// repository package graph.
type RiverInserter = repository.JobEnqueuer

// TodoistSettingsFunc resolves Todoist settings + access token for a
// given request. Matches the shape of the deleted FollowUpService's
// settings func so main.go can wire it through OAuthService as before.
type TodoistSettingsFunc func(ctx context.Context) (*todoist.Settings, string, error)

// FollowUpHandler is the subset of FollowUpManager used by
// InteractionRecorder's inline invoke. All remote effects leave via
// todoist_task_op jobs enqueued in the caller's tx, so no post-commit
// closure is returned.
type FollowUpHandler interface {
	HandleEvent(ctx context.Context, tx pgx.Tx, env *events.Envelope) error
}

// Decision is the observer payload emitted at each terminal branch of
// FollowUpManager.HandleEvent / ApplyInteraction. The hook has two
// consumers today:
//
//  1. Unit + integration tests install a DecisionObserver closure to
//     assert on the manager's classification (action, skip reason,
//     would-be deadline, idempotency key, contact_task id) without a
//     DB round trip.
//  2. Operators / future metrics can wire the observer to emit
//     Prometheus counters or a structured audit log without having to
//     modify the manager's branches.
//
// Production wiring leaves the observer nil — the hot path pays only
// a nil check per branch (`emit` is the only call site). Observer calls
// are emitted AT the decision point, inside the caller's tx — exactly
// once per handled event.
type Decision struct {
	// Action is one of FollowUpActionCreate / Refresh / Complete / Skip.
	Action string
	// SkipReason is set on outbound skip branches that fire one of the
	// three guards (backdated, out_of_order, duplicate_pending). Empty
	// string for non-skip actions and for non-guard-class skips.
	SkipReason string
	// WouldDeadline is the deadline the manager WOULD set for create /
	// refresh actions. Nil for skip / complete.
	WouldDeadline *time.Time
	// WouldIdempotencyKey is the local idempotency key the manager
	// WOULD use for a create branch. Non-nil only on create branches.
	WouldIdempotencyKey *string
	// ContactTaskID is the target contact_task.id for refresh /
	// complete branches, and on create after the row is inserted.
	ContactTaskID *uuid.UUID
}

// DecisionObserver receives Decision payloads at every terminal branch.
// Production wiring leaves this nil; unit tests install a closure that
// appends to a slice to assert on classification coverage.
type DecisionObserver func(Decision)

// FollowUpManager is the event-bus consumer for follow-up task
// management. In cutover mode it is the sole writer of the
// contact_task.kind='follow_up' lifecycle: the skip guards,
// two-step crash-safe create (pending_remote_create → managed once the
// executor's item_add succeeds), refresh (metadata due_date update +
// update_deadline op in the same tx), and complete (state transition +
// close op). Every remote effect leaves via a todoist_task_op job
// enqueued in the caller's tx — no post-commit Todoist call.
type FollowUpManager struct {
	mode            string
	claims          eventClaimer
	contacts        followUpContactReader
	taskRepo        contactTaskReader
	taskWriter      followUpTaskWriter
	interactionRepo interactionResponseReader
	riverInserter   RiverInserter
	settings        TodoistSettingsFunc
	frontendURL     string
	watchdog        config.WatchdogConfig
	// onDecision is an optional test-only hook emitted at every terminal
	// branch. Production wiring leaves it nil for zero cost. See Decision
	// docs above for semantics.
	onDecision DecisionObserver
}

// NewFollowUpManager constructs the consumer. mode must be one of
// FollowUpMode*; unknown values are treated as off so a misconfigured
// consumer never writes. The cutover-only dependencies (claims,
// contacts, taskWriter, riverInserter, settings, frontendURL) may be nil
// in off-mode tests — their use is gated on mode == cutover.
func NewFollowUpManager(
	mode string,
	claims eventClaimer,
	contacts followUpContactReader,
	taskRepo contactTaskReader,
	taskWriter followUpTaskWriter,
	interactionRepo interactionResponseReader,
	riverInserter RiverInserter,
	settings TodoistSettingsFunc,
	frontendURL string,
	watchdog config.WatchdogConfig,
) *FollowUpManager {
	return &FollowUpManager{
		mode:            mode,
		claims:          claims,
		contacts:        contacts,
		taskRepo:        taskRepo,
		taskWriter:      taskWriter,
		interactionRepo: interactionRepo,
		riverInserter:   riverInserter,
		settings:        settings,
		frontendURL:     frontendURL,
		watchdog:        watchdog,
	}
}

// SetDecisionObserver installs a test-only observer. Must be called
// BEFORE the manager is used concurrently; the field is read without
// synchronization on the hot path. Prod wiring must NOT call this.
func (h *FollowUpManager) SetDecisionObserver(obs DecisionObserver) {
	h.onDecision = obs
}

// emit invokes the observer if one is installed. Zero-cost nil check on
// the hot path.
func (h *FollowUpManager) emit(d Decision) {
	if h.onDecision != nil {
		h.onDecision(d)
	}
}

// validateCutoverDeps returns a wrapped error when a required cutover
// dependency is nil. Called at the top of every cutover entry point so
// a misconfigured wiring fails closed with a descriptive error instead
// of panicking inside a create / refresh / complete branch.
func (h *FollowUpManager) validateCutoverDeps() error {
	if h.claims == nil {
		return errors.New("followup_manager: cutover requires a claim repository")
	}
	if h.contacts == nil {
		return errors.New("followup_manager: cutover requires a contact reader")
	}
	if h.taskRepo == nil {
		return errors.New("followup_manager: cutover requires a contact-task reader")
	}
	if h.taskWriter == nil {
		return errors.New("followup_manager: cutover requires a contact-task writer")
	}
	if h.interactionRepo == nil {
		return errors.New("followup_manager: cutover requires an interaction reader")
	}
	if h.riverInserter == nil {
		return errors.New("followup_manager: cutover requires a river inserter")
	}
	if h.settings == nil {
		return errors.New("followup_manager: cutover requires a todoist settings func")
	}
	return nil
}

// HandleEvent processes an interaction.recorded envelope. In mode=off
// returns nil immediately. In mode=cutover it claims the event via
// event_consumer_claim then performs the authoritative follow-up
// write (create / refresh / complete / skip), enqueuing todoist_task_op
// create/close/update_deadline jobs in the caller's tx as needed. No
// post-commit closure — every remote effect leaves via an op job.
func (h *FollowUpManager) HandleEvent(ctx context.Context, tx pgx.Tx, env *events.Envelope) error {
	if env == nil {
		return errors.New("followup_manager: nil envelope")
	}
	if tx == nil {
		return errors.New("followup_manager: nil tx")
	}

	if h.mode == FollowUpModeOff {
		logger.Debug().
			Str("event_id", env.ID.String()).
			Msg("followup_manager: mode=off; skipping")
		return nil
	}
	if err := h.validateCutoverDeps(); err != nil {
		return err
	}

	var p events.InteractionRecordedPayload
	if err := events.Unmarshal(env, &p); err != nil {
		return fmt.Errorf("unmarshal interaction.recorded payload: %w", err)
	}
	if p.Version != 2 && p.Version != 3 {
		logger.Error().
			Str("event_id", env.ID.String()).
			Int("version", p.Version).
			Msg("followup_manager: rejecting interaction.recorded payload with Version not in {2, 3}")
		return nil
	}

	var cadenceStr string
	if p.PrevCadenceValue != nil {
		cadenceStr = *p.PrevCadenceValue
	}

	// Durable dedupe across inline + queued delivery. Whoever wins the
	// claim runs the write; the loser returns nil. Claim + write commit
	// atomically in the caller's tx.
	claimed, err := h.claims.TryClaimTx(ctx, tx, env.ID, repository.EventConsumerFollowUpManager)
	if err != nil {
		return fmt.Errorf("claim event for followup_manager: %w", err)
	}
	if !claimed {
		logger.Debug().
			Str("event_id", env.ID.String()).
			Msg("followup_manager: event already claimed by another path; no-op")
		return nil
	}

	switch p.Direction {
	case repository.InteractionDirectionOutbound:
		return h.handleOutbound(ctx, tx, env, p, cadenceStr)
	case repository.InteractionDirectionInbound, repository.InteractionDirectionMutual:
		return h.handleInboundMutual(ctx, tx, p)
	default:
		logger.Debug().
			Str("event_id", envIDString(env)).
			Str("direction", p.Direction).
			Msg("followup_manager: unknown direction; skipping")
		return nil
	}
}

// envIDString returns env.ID as a string or an empty marker when env is
// nil. ApplyInteraction and the other direct-invoke callers hand us a
// nil envelope by design (no event published), so log fields must
// tolerate that rather than dereferencing env.ID.
func envIDString(env *events.Envelope) string {
	if env == nil {
		return "(none)"
	}
	return env.ID.String()
}

// ApplyInteraction is the direct-invoke entry point for
// ContactService's non-bus RecordInteraction wrapper (Todoist
// completion path) + PromoteInteractionToMutual / ExtendInteraction.
// No event is published, so no claim is taken. Synthesizes the payload
// from the contact row (inside the caller's tx) and dispatches to the
// same create / refresh / complete branches the event-driven path
// uses. Every remote effect leaves via an op job; no post-commit closure.
func (h *FollowUpManager) ApplyInteraction(ctx context.Context, tx pgx.Tx, req repository.ApplyInteractionRequest) error {
	if tx == nil {
		return errors.New("followup_manager: nil tx")
	}
	if h.mode == FollowUpModeOff {
		return nil
	}
	if err := h.validateCutoverDeps(); err != nil {
		return err
	}
	contact, err := h.contacts.GetContactTx(ctx, tx, req.ContactID)
	if err != nil {
		return fmt.Errorf("get contact for apply interaction: %w", err)
	}
	var cadenceStr string
	if contact.Cadence != nil {
		cadenceStr = *contact.Cadence
	}
	payload := events.InteractionRecordedPayload{
		Version:          2,
		ContactID:        req.ContactID,
		Direction:        req.Direction,
		Source:           req.Source,
		OccurredAt:       req.OccurredAt,
		PrevCadenceValue: &cadenceStr,
	}
	switch req.Direction {
	case repository.InteractionDirectionOutbound:
		return h.applyOutbound(ctx, tx, nil, contact, payload, cadenceStr)
	case repository.InteractionDirectionInbound, repository.InteractionDirectionMutual:
		return h.applyInboundMutual(ctx, tx, payload)
	default:
		return nil
	}
}

// handleOutbound is the event-driven entry to the outbound branch. It
// runs the three skip guards and dispatches to applyOutbound.
func (h *FollowUpManager) handleOutbound(
	ctx context.Context, tx pgx.Tx, env *events.Envelope,
	p events.InteractionRecordedPayload, cadenceStr string,
) error {
	// SuppressFollowUp short-circuit (V3+). Set true by Todoist provider
	// when the completed task is kind=send. Polarity: zero=do-not-suppress
	// preserves the legacy behavior, so V1/V2 payloads (where the field
	// decodes to false) still spawn a follow-up.
	if p.SuppressFollowUp {
		h.emit(Decision{Action: repository.FollowUpActionSkip, SkipReason: repository.FollowUpSkipReasonSuppressed})
		return nil
	}

	// Guard 0 (implicit): no cadence → no follow-up. Matches direct-path
	// behavior (early-return when contact.Cadence is nil).
	days := h.watchdog.DaysForCadence(cadenceStr)
	if days == 0 {
		h.emit(Decision{Action: repository.FollowUpActionSkip})
		return nil
	}

	// Guard 1: backdated outbound. Manual interactions are exempt so a
	// user recording a stale outbound still gets a follow-up.
	isManual := p.Source == repository.InteractionSourceManual
	if !isManual {
		cutoff := time.Duration(days) * 24 * time.Hour
		if accelerated.GetCurrentTime().Sub(p.OccurredAt) > cutoff {
			h.emit(Decision{Action: repository.FollowUpActionSkip, SkipReason: repository.FollowUpSkipReasonBackdated})
			return nil
		}
	}

	// Guard 2: out of order (CAD-012). An outbound opens or refreshes a
	// follow-up only when it is the contact's latest outbound and no
	// response is later: a later participation in any direction means a
	// follow-up for this outbound would be stale, or would move the live
	// one's deadline back.
	hasLater, err := h.interactionRepo.HasParticipationAfterTx(ctx, tx, p.ContactID, p.OccurredAt)
	if err != nil {
		return fmt.Errorf("later-participation check: %w", err)
	}
	if hasLater {
		h.emit(Decision{Action: repository.FollowUpActionSkip, SkipReason: repository.FollowUpSkipReasonOutOfOrder})
		return nil
	}

	contact, err := h.contacts.GetContactTx(ctx, tx, p.ContactID)
	if err != nil {
		return fmt.Errorf("get contact for outbound: %w", err)
	}
	return h.applyOutbound(ctx, tx, env, contact, p, cadenceStr)
}

// applyOutbound dispatches guard 3 (find pending) and then create or
// refresh. env may be nil on the ApplyInteraction path.
func (h *FollowUpManager) applyOutbound(
	ctx context.Context, tx pgx.Tx, env *events.Envelope,
	contact *repository.Contact, p events.InteractionRecordedPayload, cadenceStr string,
) error {
	days := h.watchdog.DaysForCadence(cadenceStr)
	if days == 0 {
		// ApplyInteraction short-circuit: direct-invoke callers may get
		// here when the contact has no cadence.
		return nil
	}
	pending, err := h.taskRepo.FindPendingFollowUpTx(ctx, tx, p.ContactID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return fmt.Errorf("find pending follow-up: %w", err)
	}
	if pending != nil {
		return h.applyRefresh(ctx, tx, pending, p, days)
	}
	return h.applyCreate(ctx, tx, env, contact, p, days, buildFollowUpIdempotencyKey(p.ContactID, p.OccurredAt))
}

// applyCreate inserts a pending_remote_create row keyed by idemKey +
// enqueues the TodoistFollowUpCreateJob.
func (h *FollowUpManager) applyCreate(
	ctx context.Context, tx pgx.Tx, env *events.Envelope,
	contact *repository.Contact, p events.InteractionRecordedPayload, days int, idemKey string,
) error {
	deadline := cadence.AwaitingReplyUntil(p.OccurredAt, days)

	// Guard against a prior step-1 insert that raced us (crash-retry of
	// a queued worker, or duplicate inline call). If the idempotency-key
	// row already exists, we have nothing to do: the caller lost the
	// race and the winner's create op will finalize.
	if existing, err := h.taskWriter.GetContactTaskByIdempotencyKeyTx(ctx, tx, p.ContactID, idemKey); err != nil {
		if !errors.Is(err, db.ErrNotFound) {
			return fmt.Errorf("check idempotency key: %w", err)
		}
	} else if existing != nil {
		logger.Debug().
			Str("event_id", envIDString(env)).
			Str("contact_id", p.ContactID.String()).
			Str("contact_task_id", existing.ID.String()).
			Msg("followup_manager: idempotency key already present; skipping insert")
		return nil
	}

	if contact == nil {
		return errors.New("followup_manager: cutover create requires a contact")
	}

	// Build the Todoist item_add shape at step-1 time so step-2 can
	// reconstruct the command from stored metadata without re-reading
	// contact / settings. Settings may change between step-1 and step-2;
	// snapshotting here locks the user-visible task shape to the state
	// at event-record time.
	settings, _, err := h.settings(ctx)
	if err != nil {
		if errors.Is(err, ErrTodoistUnconfigured) {
			// Todoist not configured — skip follow-up creation without
			// rolling back the interaction write. The local cadence
			// advance still happens; the user sees no follow-up task
			// until they wire Todoist, matching the direct-path's
			// best-effort degradation. A log-only skip is sufficient
			// here: the skip is operationally observable via the WARN
			// log.
			logger.Warn().
				Str("event_id", envIDString(env)).
				Str("contact_id", p.ContactID.String()).
				Msg("followup_manager: todoist not configured; skipping create")
			return nil
		}
		return fmt.Errorf("get todoist settings for create: %w", err)
	}
	deadlineStr := deadline.Format(todoist.DateFormat)
	contactLink := fmt.Sprintf("%s/contacts/%s", h.frontendURL, p.ContactID.String())
	content := fmt.Sprintf("Follow up: [%s](%s) (awaiting reply)", contact.FullName, contactLink)
	markerJSON, err := contacttask.EncodeMarker(contacttask.CRMMarker{
		ContactID: p.ContactID.String(),
		Kind:      contacttask.KindReachOut,
		Lifecycle: contacttask.LifecycleFollowUpLoop,
		Instance:  settings.IntegrationInstanceID,
	})
	if err != nil {
		return fmt.Errorf("marshal marker: %w", err)
	}

	metadata := map[string]any{
		metadataKeyAwaitedOutboundAt: p.OccurredAt.UTC().Format(time.RFC3339Nano),
		"due_date":                   deadlineStr,
		"content":                    content,
		"marker_json":                string(markerJSON),
		"project_id":                 settings.ProjectID,
		"label_name":                 settings.LabelName,
		"integration_instance_id":    settings.IntegrationInstanceID,
	}

	// Wrap the insert in a savepoint so a concurrent-writer collision on
	// idx_contact_task_followup_unique_live can be recovered without
	// aborting the outer interaction tx. Two outbound events for the
	// same contact can both pass guard 3 (FindPendingFollowUpTx) and
	// then race the insert — the loser's 23505 must be treated as "the
	// other writer created the pending follow-up" and re-dispatched as a
	// refresh, not bubbled up as an error.
	sp, spErr := tx.Begin(ctx)
	if spErr != nil {
		return fmt.Errorf("open savepoint for follow-up insert: %w", spErr)
	}
	newTask, err := h.taskWriter.CreateContactTaskTx(ctx, sp, repository.CreateContactTaskRequest{
		ContactID:      p.ContactID,
		Provider:       todoist.SourceName,
		Kind:           contacttask.KindReachOut,
		Lifecycle:      contacttask.LifecycleFollowUpLoop,
		ExternalTaskID: "",
		State:          string(repository.ContactTaskStatePendingRemoteCreate),
		Metadata:       metadata,
	}, &idemKey)
	if err != nil {
		if rbErr := sp.Rollback(ctx); rbErr != nil {
			return fmt.Errorf("rollback follow-up savepoint: %w", rbErr)
		}
		if isFollowUpLiveUniqueViolation(err) {
			// Another tx inserted the pending follow-up for this contact
			// between our guard-3 read and our insert. Re-read the winner's
			// row inside the outer tx and route to the refresh branch so
			// the deadline advances to this event's occurred_at.
			existing, findErr := h.taskRepo.FindPendingFollowUpTx(ctx, tx, p.ContactID)
			if findErr != nil && !errors.Is(findErr, db.ErrNotFound) {
				return fmt.Errorf("re-read pending follow-up after unique-violation: %w", findErr)
			}
			if existing == nil {
				// Winner's row no longer live (e.g. already completed). Nothing
				// to refresh; skip silently without failing the outer tx.
				logger.Debug().
					Str("event_id", envIDString(env)).
					Str("contact_id", p.ContactID.String()).
					Msg("followup_manager: unique-violation but no live row on re-read; skipping")
				return nil
			}
			logger.Debug().
				Str("event_id", envIDString(env)).
				Str("contact_id", p.ContactID.String()).
				Str("contact_task_id", existing.ID.String()).
				Msg("followup_manager: concurrent insert detected; routing to refresh")
			return h.applyRefresh(ctx, tx, existing, p, days)
		}
		return fmt.Errorf("insert pending_remote_create row: %w", err)
	}
	if commitErr := sp.Commit(ctx); commitErr != nil {
		return fmt.Errorf("commit follow-up savepoint: %w", commitErr)
	}

	if _, err := h.riverInserter.InsertTx(ctx, tx,
		consumerjobs.TodoistTaskOpArgs{ContactTaskID: newTask.ID, Op: consumerjobs.TaskOpCreate},
		&river.InsertOpts{MaxAttempts: 10}); err != nil {
		return fmt.Errorf("enqueue todoist create op: %w", err)
	}

	taskID := newTask.ID
	h.emit(Decision{
		Action:              repository.FollowUpActionCreate,
		WouldDeadline:       &deadline,
		WouldIdempotencyKey: &idemKey,
		ContactTaskID:       &taskID,
	})
	return nil
}

// applyRefresh updates the local metadata deadline in tx and enqueues an
// update_deadline op in the SAME tx. The op is a convergence instruction:
// the executor re-reads the row's current due_date at execution time and
// pushes it (snoozing while the row is still pending_remote_create), so no
// carried deadline and no post-commit Todoist call are needed.
func (h *FollowUpManager) applyRefresh(
	ctx context.Context, tx pgx.Tx,
	pending *repository.ContactTask, p events.InteractionRecordedPayload, days int,
) error {
	deadline := cadence.AwaitingReplyUntil(p.OccurredAt, days)

	// Update local metadata in tx.
	deadlineStr := deadline.Format(todoist.DateFormat)
	metadata := pending.Metadata
	if metadata == nil {
		metadata = make(map[string]any)
	} else {
		copied := make(map[string]any, len(metadata))
		for k, v := range metadata {
			copied[k] = v
		}
		metadata = copied
	}
	metadata["due_date"] = deadlineStr
	metadata[metadataKeyAwaitedOutboundAt] = p.OccurredAt.UTC().Format(time.RFC3339Nano)
	if _, err := h.taskWriter.UpdateContactTaskMetadataTx(ctx, tx, pending.ID, metadata); err != nil {
		return fmt.Errorf("refresh local metadata: %w", err)
	}

	// Enqueue the update_deadline op in the same tx (no UniqueOpts —
	// at-least-once by design; duplicate ops converge). If the row is
	// still pending_remote_create the op snoozes until finalize lands and
	// then pushes the current due_date.
	if _, err := h.riverInserter.InsertTx(ctx, tx,
		consumerjobs.TodoistTaskOpArgs{ContactTaskID: pending.ID, Op: consumerjobs.TaskOpUpdateDeadline},
		&river.InsertOpts{MaxAttempts: 10}); err != nil {
		return fmt.Errorf("enqueue todoist update_deadline op: %w", err)
	}

	taskID := pending.ID
	h.emit(Decision{
		Action:        repository.FollowUpActionRefresh,
		WouldDeadline: &deadline,
		ContactTaskID: &taskID,
	})
	return nil
}

// metadataKeyAwaitedOutboundAt names the follow-up metadata key that holds
// the time of the outbound the follow-up awaits a reply to (RFC 3339, UTC).
// applyCreate and applyRefresh write it; handleInboundMutual reads it.
const metadataKeyAwaitedOutboundAt = "awaited_outbound_at"

// awaitedOutboundAt returns the time of the outbound the follow-up awaits a
// reply to, and false for a follow-up created before the key was written or
// one whose value does not parse, which is read as absent.
func awaitedOutboundAt(task *repository.ContactTask) (time.Time, bool) {
	raw, ok := task.Metadata[metadataKeyAwaitedOutboundAt].(string)
	if !ok {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		logger.Warn().Err(err).
			Str("contact_task_id", task.ID.String()).
			Str("value", raw).
			Msg("followup_manager: unparseable awaited_outbound_at; reading it as absent")
		return time.Time{}, false
	}
	return at, true
}

// handleInboundMutual is the event-driven entry to the inbound/mutual
// branch. An inbound or mutual completes the live follow-up only when it is
// later than the outbound the follow-up awaits (CAD-015): an earlier one
// answers nothing that follow-up waits for, so it stays open. A follow-up
// created before awaited_outbound_at was written is completed by any
// inbound or mutual.
func (h *FollowUpManager) handleInboundMutual(
	ctx context.Context, tx pgx.Tx, p events.InteractionRecordedPayload,
) error {
	pending, err := h.findPendingForComplete(ctx, tx, p.ContactID)
	if err != nil {
		return err
	}
	if pending == nil {
		h.emit(Decision{Action: repository.FollowUpActionSkip})
		return nil
	}
	if at, ok := awaitedOutboundAt(pending); ok && !p.OccurredAt.After(at) {
		h.emit(Decision{Action: repository.FollowUpActionSkip, SkipReason: repository.FollowUpSkipReasonOutOfOrder})
		return nil
	}
	return h.completePending(ctx, tx, pending)
}

// applyInboundMutual is ApplyInteraction's inbound/mutual branch, for a
// promotion to mutual or an extension: it completes any live follow-up.
// Completion transitions the row to 'completed' (in tx) and — under
// single-owner semantics — enqueues TodoistFollowUpCloseJob only when the
// row was fully finalized (state='managed' AND external_task_id != ”).
// When the row is still pending_remote_create the create worker handles
// the close-while-pending race itself (create-then-close).
func (h *FollowUpManager) applyInboundMutual(
	ctx context.Context, tx pgx.Tx, p events.InteractionRecordedPayload,
) error {
	pending, err := h.findPendingForComplete(ctx, tx, p.ContactID)
	if err != nil {
		return err
	}
	if pending == nil {
		h.emit(Decision{Action: repository.FollowUpActionSkip})
		return nil
	}
	return h.completePending(ctx, tx, pending)
}

// findPendingForComplete reads the contact's live follow-up, nil when none.
func (h *FollowUpManager) findPendingForComplete(ctx context.Context, tx pgx.Tx, contactID uuid.UUID) (*repository.ContactTask, error) {
	pending, err := h.taskRepo.FindPendingFollowUpTx(ctx, tx, contactID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return nil, fmt.Errorf("find pending follow-up for complete: %w", err)
	}
	return pending, nil
}

// completePending completes the live follow-up pending in tx and enqueues its
// remote close.
func (h *FollowUpManager) completePending(ctx context.Context, tx pgx.Tx, pending *repository.ContactTask) error {
	// Transition to completed in tx. Use the RETURNING row so the
	// close-enqueue decision reads post-update state. The create op
	// executor can finalize (pending_remote_create → managed + external
	// task id) between our guard-3 read and this update; reading the
	// pre-update snapshot strands the close when that race fires.
	updated, err := h.taskWriter.UpdateContactTaskStateTx(ctx, tx, pending.ID, repository.ContactTaskStateCompleted)
	if err != nil {
		return fmt.Errorf("mark follow-up completed: %w", err)
	}

	// Single-owner close-op enqueue: only enqueue when the row carries a
	// Todoist external_task_id (i.e. the create op finished before we
	// completed). An empty external_task_id means the row is still
	// pending_remote_create remotely; the create op's finalize handles the
	// close-while-pending race itself (it enqueues the close op), so
	// enqueuing here would produce a duplicate close.
	if updated.ExternalTaskID != "" {
		if _, err := h.riverInserter.InsertTx(ctx, tx,
			consumerjobs.TodoistTaskOpArgs{ContactTaskID: updated.ID, Op: consumerjobs.TaskOpClose},
			&river.InsertOpts{MaxAttempts: 10}); err != nil {
			return fmt.Errorf("enqueue todoist close op: %w", err)
		}
	}

	taskID := pending.ID
	h.emit(Decision{
		Action:        repository.FollowUpActionComplete,
		ContactTaskID: &taskID,
	})
	return nil
}

// ReconcileAfterCorrection is the direct-invoke entry point for the
// interaction correction routes and the contact merge (CAD-048). after is the
// contact's awaited outbound after the correction: its latest effective
// outbound participation with no later effective response, nil when none.
// before is the outbound the contact's live follow-up tracked before the
// correction; it is read only when a follow-up is live. act is the
// correction act's id. The follow-up rules run against the corrected state:
//
//   - a live follow-up that after does not warrant (after is nil) is completed
//     and its remote close enqueued, as a reply does (CAD-015);
//   - a live follow-up after still warrants stays open; when the correction
//     made after the awaited outbound (it differs from before), its deadline
//     is refreshed to after's, locally and through the durable update op, as
//     the outbound's recording does (CAD-012);
//   - when no follow-up is live and after is not nil, the creation guards and
//     create run for after (CAD-011, CAD-012), whatever ended the earlier
//     follow-up (a skip, a reply the correction removed, the user). Its
//     idempotency key names the act, so a task the same outbound opened
//     earlier, now completed or dismissed, is never reopened and does not
//     block the new one.
//
// before and after are awaited outbounds as the follow-up rules take them: an
// outbound whose recording suppressed its follow-up (a send's completion) is
// never one.
func (h *FollowUpManager) ReconcileAfterCorrection(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, before, after *repository.ApplyInteractionRequest, act uuid.UUID) error {
	if tx == nil {
		return errors.New("followup_manager: nil tx")
	}
	if h.mode == FollowUpModeOff {
		return nil
	}
	if err := h.validateCutoverDeps(); err != nil {
		return err
	}
	pending, err := h.taskRepo.FindPendingFollowUpTx(ctx, tx, contactID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return fmt.Errorf("find pending follow-up for correction: %w", err)
	}
	if after == nil {
		if pending != nil {
			return h.completePending(ctx, tx, pending)
		}
		return nil
	}
	if pending != nil && before != nil && before.Direction == after.Direction &&
		before.Source == after.Source && before.OccurredAt.Equal(after.OccurredAt) {
		return nil
	}

	contact, err := h.contacts.GetContactTx(ctx, tx, contactID)
	if err != nil {
		return fmt.Errorf("get contact for correction follow-up: %w", err)
	}
	var cadenceStr string
	if contact.Cadence != nil {
		cadenceStr = *contact.Cadence
	}
	days := h.watchdog.DaysForCadence(cadenceStr)
	if days == 0 {
		h.emit(Decision{Action: repository.FollowUpActionSkip})
		return nil
	}
	payload := events.InteractionRecordedPayload{
		Version:          2,
		ContactID:        contactID,
		Direction:        repository.InteractionDirectionOutbound,
		Source:           after.Source,
		OccurredAt:       after.OccurredAt,
		PrevCadenceValue: &cadenceStr,
	}
	if pending != nil {
		return h.applyRefresh(ctx, tx, pending, payload, days)
	}
	if after.Source != repository.InteractionSourceManual &&
		accelerated.GetCurrentTime().Sub(after.OccurredAt) > time.Duration(days)*24*time.Hour {
		h.emit(Decision{Action: repository.FollowUpActionSkip, SkipReason: repository.FollowUpSkipReasonBackdated})
		return nil
	}
	return h.applyCreate(ctx, tx, nil, contact, payload, days, buildCorrectionFollowUpIdempotencyKey(contactID, after.OccurredAt, act))
}

// buildCorrectionFollowUpIdempotencyKey is the idempotency key of a follow-up
// a correction act opens: the outbound's key plus the act, so it never
// collides with the key the outbound's own recording used.
func buildCorrectionFollowUpIdempotencyKey(contactID uuid.UUID, occurredAt time.Time, act uuid.UUID) string {
	h := sha256.New()
	h.Write([]byte(buildFollowUpIdempotencyKey(contactID, occurredAt)))
	h.Write([]byte{'|'})
	h.Write([]byte(act.String()))
	return hex.EncodeToString(h.Sum(nil))
}

// buildFollowUpIdempotencyKey derives the deterministic local idempotency
// key the cutover consumer uses for step-1 follow-up inserts. Format:
// sha256(contact_id || "|" || occurred_at.RFC3339Nano || "|" || "follow_up")
// → hex. Stable across runs: same inputs → same key.
func buildFollowUpIdempotencyKey(contactID uuid.UUID, occurredAt time.Time) string {
	h := sha256.New()
	h.Write([]byte(contactID.String()))
	h.Write([]byte{'|'})
	h.Write([]byte(occurredAt.UTC().Format(time.RFC3339Nano)))
	h.Write([]byte{'|'})
	h.Write([]byte("follow_up"))
	return hex.EncodeToString(h.Sum(nil))
}

// --------------------------------------------------------------------------
// River worker wrapper.
// --------------------------------------------------------------------------

// FollowUpManagerWorker is the river worker that dispatches queued
// FollowUpManagerJobArgs to FollowUpManager.HandleEvent.
type FollowUpManagerWorker struct {
	river.WorkerDefaults[consumerjobs.FollowUpManagerJobArgs]
	bus     eventBusTx
	pool    *pgxpool.Pool
	handler *FollowUpManager
}

// NewFollowUpManagerWorker constructs the river worker.
func NewFollowUpManagerWorker(bus eventBusTx, pool *pgxpool.Pool, handler *FollowUpManager) *FollowUpManagerWorker {
	return &FollowUpManagerWorker{
		bus:     bus,
		pool:    pool,
		handler: handler,
	}
}

// Work fetches the event and dispatches HandleEvent inside a fresh tx.
// All remote effects leave via op jobs enqueued in that tx, so there is
// no post-commit closure to run.
func (w *FollowUpManagerWorker) Work(ctx context.Context, j *river.Job[consumerjobs.FollowUpManagerJobArgs]) error {
	env, err := w.bus.GetEvent(ctx, j.Args.EventID)
	if err != nil {
		return fmt.Errorf("fetch event %s: %w", j.Args.EventID, err)
	}
	return pgx.BeginTxFunc(ctx, w.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return w.handler.HandleEvent(ctx, tx, env)
	})
}

// Timeout bounds the per-job runtime.
func (*FollowUpManagerWorker) Timeout(*river.Job[consumerjobs.FollowUpManagerJobArgs]) time.Duration {
	return 30 * time.Second
}

// FollowUpModeFromConfig narrows the config string to one of the two
// valid mode names. Unknown values fall back to off with an ERROR log.
func FollowUpModeFromConfig(mode string) string {
	switch mode {
	case config.EventBusFollowUpModeOff:
		return FollowUpModeOff
	case config.EventBusFollowUpModeCutover:
		return FollowUpModeCutover
	default:
		logger.Error().
			Str("mode", mode).
			Msg("followup_manager: unknown mode; defaulting to off")
		return FollowUpModeOff
	}
}
