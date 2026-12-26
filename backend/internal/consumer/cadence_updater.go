package consumer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"personal-crm/backend/internal/cadence"
	"personal-crm/backend/internal/config"
	"personal-crm/backend/internal/consumer/consumerjobs"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/events"
	"personal-crm/backend/internal/logger"
	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

// CadenceMode values must mirror config.EventBusCadenceMode*. Kept
// duplicated here so non-config callers don't import config just to
// name a mode. Cross-reference: see config.EventBusCadenceMode* for
// the startup-gate + unsafe-override semantics.
//
// ModeOff is the emergency-override for disabling the consumer
// entirely; it is gated behind EVENT_BUS_CADENCE_UNSAFE_ALLOW_OFF in
// config.Validate and is retained so rollback from the cutover series
// can silence the consumer without a code change.
const (
	CadenceModeOff     = "off"
	CadenceModeCutover = "cutover"
)

// eventClaimer is the subset of *repository.EventConsumerClaimRepository
// the consumer depends on. Keeping it as an interface lets unit tests
// stub the claim path without a DB.
type eventClaimer interface {
	TryClaimTx(ctx context.Context, tx pgx.Tx, eventID uuid.UUID, consumer string) (bool, error)
}

// contactCadenceReader reads the single cadence string off a contact row
// inside the caller's tx. Used by BulkApply (to compute contact_by from
// the chosen cadence string after merge) and ApplyInteraction (to
// honor the same rule that CadenceUpdater.HandleEvent uses for
// payload-less invocations). Narrow interface so tests can stub.
type contactCadenceReader interface {
	GetContactTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*repository.Contact, error)
}

// CadenceUpdater is the cutover consumer — the sole writer of
// contact.last_contacted, contact.last_outreach_at,
// contact.last_response_at, contact.contact_by, and
// contact.awaiting_reply_until. It is also the sole setter of
// contact.last_skipped_at, contact.last_skipped_contact_by, and
// contact.last_skip_reason; every other clock writer clears those columns.
// It is the sole writer of contact.contact_by_direct_set_at/value (the
// Todoist deadline edit), which only the correction recompute reads.
//
// Entry points (all funnel into applyTx):
//   - HandleEvent:       envelope-driven (from InteractionRecorder inline
//     call + queued river worker). Dedupes on
//     event_consumer_claim (event_id, consumer='cadence_updater').
//   - ApplyInteraction:  direct-invoke for ExtendInteraction,
//     PromoteInteractionToMutual and recordings that publish no event
//     (no event, no claim), with the effective-participation entry.
//   - RecomputeAfterCorrection: direct-invoke for the interaction
//     correction routes; replays effective participation (CAD-047).
//   - BulkApply:         direct-invoke for MergeContacts. Forward-max
//     semantics across individual fields.
//   - ApplyContactByOverride: direct-invoke for user cadence edits
//     (can clear or backdate contact_by unconditionally).
//   - ApplyContactByDirectSet: direct-invoke for a Todoist deadline edit,
//     which also records the due date the user set directly.
//   - ApplySkip / ApplyUndoSkip: direct-invoke CRM skip state setter and undo.
//   - EndAwaitingReplyTx: direct-invoke for a confirmed "nobody owes" claim,
//     which ends the awaiting-reply wait.
//
// HandleEvent and ApplyInteraction, which every recording of an interaction
// reaches, also run the obligation closer (SetObligationCloser).
type CadenceUpdater struct {
	claims      eventClaimer
	contacts    contactCadenceReader
	queries     db.Querier
	mode        string // config.EventBusCadenceMode*
	unsafeOff   bool   // mirrors config.EventBus.UnsafeAllowOffMode for self-reported diagnostics
	watchdog    config.WatchdogConfig
	obligations ObligationCloser
}

// ObligationCloser closes the reply obligations a newly recorded message
// answers. *judgment.Store satisfies it; package judgment imports this one, so
// the interface lives here. It runs inside the recording's transaction.
type ObligationCloser interface {
	CloseAnsweredObligationsTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID) error
}

// SetObligationCloser wires the closer every recording of an interaction runs
// through (HandleEvent and ApplyInteraction). While none is set, recording
// closes no obligation.
func (h *CadenceUpdater) SetObligationCloser(c ObligationCloser) {
	h.obligations = c
}

// closeAnsweredTx runs the obligation closer for a recorded interaction of
// contactID, when one is set.
func (h *CadenceUpdater) closeAnsweredTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID) error {
	if h.obligations == nil {
		return nil
	}
	if err := h.obligations.CloseAnsweredObligationsTx(ctx, tx, contactID); err != nil {
		return fmt.Errorf("close answered obligations: %w", err)
	}
	return nil
}

// NewCadenceUpdater constructs the consumer. `queries` must be a
// generic *db.Queries backed by the application's primary pool; the
// tx-scoped path (applyTx) uses `db.New(tx)` directly. `mode` must be
// one of CadenceMode*; unknown values are treated as off so callers
// never accidentally write through a misconfigured consumer.
func NewCadenceUpdater(
	claims eventClaimer,
	contacts contactCadenceReader,
	queries db.Querier,
	mode string,
	unsafeOff bool,
	watchdog config.WatchdogConfig,
) *CadenceUpdater {
	return &CadenceUpdater{
		claims:    claims,
		contacts:  contacts,
		queries:   queries,
		mode:      mode,
		unsafeOff: unsafeOff,
		watchdog:  watchdog,
	}
}

// cadenceWriteRequest is the internal shape passed to applyTx. Each
// cadence column has an explicit apply flag + the value to write when
// the flag is true. Branch selects forward-only vs unconditional SQL.
//
// ApplyLastInteractionAt is separate from ApplyLastContacted even though
// they typically co-fire for interaction-driven paths: merge
// (BulkApply) must advance last_contacted forward-max but MUST NOT bump
// last_interaction_at (a merge is a bookkeeping operation, not an
// interaction). Keeping the flags independent encodes that rule in the
// type system rather than relying on implicit SQL-side piggybacking.
type cadenceWriteRequest struct {
	ContactID uuid.UUID
	Branch    string // CadenceBranchForward or CadenceBranchUnconditional

	ApplyLastContacted      bool
	LastContacted           *time.Time
	ApplyLastInteractionAt  bool
	LastInteractionAt       *time.Time
	ApplyLastOutreachAt     bool
	LastOutreachAt          *time.Time
	ApplyLastResponseAt     bool
	LastResponseAt          *time.Time
	ApplyContactBy          bool
	ContactBy               *time.Time // nil means "clear contact_by" on the unconditional branch
	ReplaceContactBy        bool       // forward branch: write ContactBy even when it is earlier
	ApplyAwaitingReplyUntil bool
	AwaitingReplyUntil      *time.Time
	ClearSkipState          bool
}

// --------------------------------------------------------------------------
// Public entry points.
// --------------------------------------------------------------------------

// HandleEvent processes an interaction.recorded envelope. It first claims
// the event (durable dedupe across inline + queued delivery), then
// applies the direction-conditional cadence write. Mode=off short-
// circuits before the claim; the job completes successfully so river
// doesn't retry.
func (h *CadenceUpdater) HandleEvent(ctx context.Context, tx pgx.Tx, env *events.Envelope) error {
	if env == nil {
		return errors.New("cadence_updater: nil envelope")
	}
	if tx == nil {
		return errors.New("cadence_updater: nil tx")
	}

	if h.mode == CadenceModeOff {
		logger.Debug().
			Str("event_id", env.ID.String()).
			Bool("unsafe_allow_off", h.unsafeOff).
			Msg("cadence_updater: mode=off; skipping cadence write")
		return nil
	}

	var p events.InteractionRecordedPayload
	if err := events.Unmarshal(env, &p); err != nil {
		return fmt.Errorf("unmarshal interaction.recorded payload: %w", err)
	}
	if p.Version != 2 && p.Version != 3 {
		logger.Error().
			Str("event_id", env.ID.String()).
			Int("version", p.Version).
			Msg("cadence_updater: rejecting interaction.recorded payload with Version not in {2, 3}")
		return nil
	}
	// Durable dedupe. Whoever wins the claim (inline recorder call or
	// queued worker) runs the write; the loser returns nil. Claim +
	// write commit atomically in the caller's tx — a pre-commit crash
	// rolls back both together, so a post-commit re-delivery is safe.
	claimed, err := h.claims.TryClaimTx(ctx, tx, env.ID, repository.EventConsumerCadenceUpdater)
	if err != nil {
		return fmt.Errorf("claim event for cadence_updater: %w", err)
	}
	if !claimed {
		logger.Debug().
			Str("event_id", env.ID.String()).
			Msg("cadence_updater: event already claimed by another path; no-op")
		return nil
	}

	return h.recordTx(ctx, tx, p.ContactID, p.Direction, p.OccurredAt)
}

// ApplyInteraction is the direct-invoke entry point for
// ExtendInteraction + PromoteInteractionToMutual and recordings that publish
// no event. No claim is taken because these paths do NOT emit
// interaction.recorded and therefore cannot collide with a queued worker.
// The request type is defined in repository (alongside
// RecordInteractionRequest) so ContactService can reference it without
// importing this package.
func (h *CadenceUpdater) ApplyInteraction(ctx context.Context, tx pgx.Tx, req repository.ApplyInteractionRequest) error {
	if tx == nil {
		return errors.New("cadence_updater: nil tx")
	}
	if h.mode == CadenceModeOff {
		return nil
	}
	return h.recordTx(ctx, tx, req.ContactID, req.Direction, req.OccurredAt)
}

// recordTx applies the recording of an interaction, the write HandleEvent and
// ApplyInteraction share. It reads the contact's current state under its
// cadence row lock (lockedContactTx), so the decisions buildInteractionWrite
// makes from that state (whether the interaction advances a column, whether
// contact_by is derived) hold for the write, then runs the obligation closer.
func (h *CadenceUpdater) recordTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, direction string, occurredAt time.Time) error {
	contact, err := h.lockedContactTx(ctx, tx, contactID)
	if err != nil {
		return fmt.Errorf("get contact for interaction: %w", err)
	}
	if err := h.applyTx(ctx, tx, h.buildInteractionWrite(contact, direction, occurredAt)); err != nil {
		return err
	}
	return h.closeAnsweredTx(ctx, tx, contactID)
}

// BulkApply is the direct-invoke entry point for MergeContacts. The
// caller computes per-field merged cadence values (typically forward-
// max of source + target pre-merge snapshots) and hands them in. This
// method dispatches them through applyTx on the forward-only branch so
// MergeContacts NEVER moves cadence state backward.
//
// MergeContacts must update the target contact's chosen cadence string
// BEFORE calling BulkApply so contact_by recomputation picks up the
// correct cadence value (a merge that elects the source's cadence
// string must get a freshly-computed contact_by, not the target's
// stale one).
func (h *CadenceUpdater) BulkApply(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, fields repository.ContactCadenceFields) error {
	if tx == nil {
		return errors.New("cadence_updater: nil tx")
	}
	if h.mode == CadenceModeOff {
		return nil
	}
	req := cadenceWriteRequest{
		ContactID:               contactID,
		Branch:                  repository.CadenceBranchForward,
		ApplyLastContacted:      fields.LastContacted != nil,
		LastContacted:           fields.LastContacted,
		ApplyLastOutreachAt:     fields.LastOutreachAt != nil,
		LastOutreachAt:          fields.LastOutreachAt,
		ApplyLastResponseAt:     fields.LastResponseAt != nil,
		LastResponseAt:          fields.LastResponseAt,
		ApplyContactBy:          fields.ContactBy != nil,
		ContactBy:               fields.ContactBy,
		ApplyAwaitingReplyUntil: fields.AwaitingReplyUntil != nil,
		AwaitingReplyUntil:      fields.AwaitingReplyUntil,
		ClearSkipState:          true,
		// BulkApply is the merge path and MUST NOT bump last_interaction_at;
		// merge is not an interaction. Leave ApplyLastInteractionAt false.
	}
	return h.applyTx(ctx, tx, req)
}

// ApplyContactByOverride is the direct-invoke entry point for user-driven
// cadence preference edits (cadence-set, cadence-change, cadence-clear).
// Takes the unconditional branch so operators and users can legitimately
// move contact_by backward or clear it when cadence is removed. Never
// touches last_contacted, last_outreach_at, or last_response_at.
func (h *CadenceUpdater) ApplyContactByOverride(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, contactBy *time.Time) error {
	if tx == nil {
		return errors.New("cadence_updater: nil tx")
	}
	if h.mode == CadenceModeOff {
		return nil
	}
	req := cadenceWriteRequest{
		ContactID:      contactID,
		Branch:         repository.CadenceBranchUnconditional,
		ApplyContactBy: true,
		ContactBy:      contactBy,
		ClearSkipState: true,
	}
	return h.applyTx(ctx, tx, req)
}

// ApplyAwaitingReplyUntilOverride writes awaiting_reply_until unconditionally
// without disturbing contact_by or skip state. revert_call uses it to restore
// an awaiting-reply window that a reverted skip_cycle cleared.
func (h *CadenceUpdater) ApplyAwaitingReplyUntilOverride(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, until *time.Time) error {
	if tx == nil {
		return errors.New("cadence_updater: nil tx")
	}
	if h.mode == CadenceModeOff {
		return nil
	}
	req := cadenceWriteRequest{
		ContactID:               contactID,
		Branch:                  repository.CadenceBranchUnconditional,
		ApplyAwaitingReplyUntil: true,
		AwaitingReplyUntil:      until,
	}
	return h.applyTx(ctx, tx, req)
}

// ApplySkip is the one setter of skip state (CAD-044, CAD-045). nextContactBy
// is computed by the caller with cadence.NextAfterSkip; the query records the
// pre-skip contact_by itself.
func (h *CadenceUpdater) ApplySkip(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, nextContactBy, skippedAt time.Time, reason string) error {
	if tx == nil {
		return errors.New("cadence_updater: nil tx")
	}
	if h.mode == CadenceModeOff {
		return nil
	}
	if err := repository.SetDerivedWriterTx(ctx, tx, repository.DerivedWriterCadence); err != nil {
		return err
	}
	return db.New(tx).ApplyContactSkip(ctx, db.ApplyContactSkipParams{
		NextContactBy: nextContactBy,
		SkippedAt:     skippedAt,
		Reason:        reason,
		ID:            contactID,
	})
}

// ApplyRestoredSkip writes a skip back exactly as it stood before a cadence
// change cleared it: contact_by and the three skip-state columns. revert_call
// restores the clock of a cadence change it reverts through it. It leaves
// awaiting_reply_until alone, which a cadence change never wrote.
func (h *CadenceUpdater) ApplyRestoredSkip(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, contactBy, skippedAt time.Time, skippedContactBy *time.Time, reason string) error {
	if tx == nil {
		return errors.New("cadence_updater: nil tx")
	}
	if h.mode == CadenceModeOff {
		return nil
	}
	if err := repository.SetDerivedWriterTx(ctx, tx, repository.DerivedWriterCadence); err != nil {
		return err
	}
	return db.New(tx).RestoreContactSkip(ctx, db.RestoreContactSkipParams{
		ContactBy: contactBy, SkippedAt: skippedAt, SkippedContactBy: skippedContactBy, Reason: reason, ID: contactID,
	})
}

// ApplyUndoSkip restores the recorded pre-skip contact_by and clears skip
// state. Returns an error when no row carried skip state (the caller checks
// cadence.UndoSkipAvailable first, so this is a race, not a user error).
func (h *CadenceUpdater) ApplyUndoSkip(ctx context.Context, tx pgx.Tx, contactID uuid.UUID) error {
	if tx == nil {
		return errors.New("cadence_updater: nil tx")
	}
	if h.mode == CadenceModeOff {
		return nil
	}
	if err := repository.SetDerivedWriterTx(ctx, tx, repository.DerivedWriterCadence); err != nil {
		return err
	}
	rows, err := db.New(tx).ApplyContactUndoSkip(ctx, contactID)
	if err != nil {
		return err
	}
	if rows == 0 {
		return errors.New("cadence_updater: undo skip affected no row")
	}
	return nil
}

// ApplyContactByDirectSet is the direct-invoke entry point for a due date the
// user set directly: a Todoist deadline edit on the contact's cadence task. It
// sets contact_by like ApplyContactByOverride and records the date and when it
// was set, which the correction recompute reads (CAD-047). No other path calls
// it.
func (h *CadenceUpdater) ApplyContactByDirectSet(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, contactBy time.Time) error {
	if tx == nil {
		return errors.New("cadence_updater: nil tx")
	}
	if h.mode == CadenceModeOff {
		return nil
	}
	if err := repository.SetDerivedWriterTx(ctx, tx, repository.DerivedWriterCadence); err != nil {
		return err
	}
	return db.New(tx).ApplyContactByDirectSet(ctx, db.ApplyContactByDirectSetParams{ContactBy: contactBy, ID: contactID})
}

// EndAwaitingReplyTx is the direct-invoke entry point for the user's
// confirmation that nobody owes a reply on the thread whose outreach started
// the contact's awaiting-reply wait. It clears awaiting_reply_until and
// nothing else: no skip is recorded, and contact_by and the interaction
// timestamps keep their values, so the deferred cadence task proceeds
// (CAD-042).
func (h *CadenceUpdater) EndAwaitingReplyTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID) error {
	if tx == nil {
		return errors.New("cadence_updater: nil tx")
	}
	if h.mode == CadenceModeOff {
		return nil
	}
	return h.applyTx(ctx, tx, cadenceWriteRequest{
		ContactID:               contactID,
		Branch:                  repository.CadenceBranchUnconditional,
		ApplyAwaitingReplyUntil: true,
		AwaitingReplyUntil:      nil,
	})
}

// RecomputeAfterCorrection is the direct-invoke entry point for the
// interaction correction routes (CAD-047). participation is the contact's
// effective participation after the correction, in the order its effects were
// recorded; judgedRecordedAt is when the contact's observations the correction
// judged were last recorded. The contact's current state is read under its
// cadence row lock (lockedContactTx), which the correction already holds.
//
// last_contacted, last_interaction_at, last_outreach_at, last_response_at and
// awaiting_reply_until become what replaying participation through the normal
// recording rules gives (replayTx). contact_by changes only when that moves
// last_contacted; it then becomes the replayed date, or the latest due date
// the user set directly after judgedRecordedAt when that is later. Skip state
// is withdrawn when last_contacted moves, and kept otherwise.
func (h *CadenceUpdater) RecomputeAfterCorrection(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, participation []repository.RecordedParticipation, judgedRecordedAt time.Time) error {
	if tx == nil {
		return errors.New("cadence_updater: nil tx")
	}
	if h.mode == CadenceModeOff {
		return nil
	}
	current, err := h.lockedContactTx(ctx, tx, contactID)
	if err != nil {
		return fmt.Errorf("get contact for correction recompute: %w", err)
	}
	replayed, err := h.replayTx(ctx, tx, current, participation)
	if err != nil {
		return fmt.Errorf("replay effective participation: %w", err)
	}

	moved := !sameInstant(current.LastContacted, replayed.LastContacted)
	contactBy := current.ContactBy
	if moved {
		contactBy = replayed.ContactBy
		if floor := current.ContactByDirectSetValue; floor != nil && current.ContactByDirectSetAt.After(judgedRecordedAt) &&
			(contactBy == nil || floor.After(*contactBy)) {
			contactBy = floor
		}
	}
	return h.applyTx(ctx, tx, cadenceWriteRequest{
		ContactID:               contactID,
		Branch:                  repository.CadenceBranchUnconditional,
		ApplyLastContacted:      true,
		LastContacted:           replayed.LastContacted,
		ApplyLastInteractionAt:  true,
		LastInteractionAt:       replayed.LastInteractionAt,
		ApplyLastOutreachAt:     true,
		LastOutreachAt:          replayed.LastOutreachAt,
		ApplyLastResponseAt:     true,
		LastResponseAt:          replayed.LastResponseAt,
		ApplyContactBy:          true,
		ContactBy:               contactBy,
		ApplyAwaitingReplyUntil: true,
		AwaitingReplyUntil:      replayed.AwaitingReplyUntil,
		ClearSkipState:          moved,
	})
}

// replayTx returns the cadence fields contact would hold had exactly
// participations been recorded, in order, through the normal recording rules,
// starting from its creation state (no interaction timestamps; contact_by
// derived from created_at when it has a cadence). Skip state takes no part:
// the awaiting-reply window derives from participation alone. The replay
// writes inside a savepoint it rolls back, so the contact row is unchanged on
// return.
func (h *CadenceUpdater) replayTx(ctx context.Context, tx pgx.Tx, contact *repository.Contact, participations []repository.RecordedParticipation) (replayed *repository.Contact, err error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("open replay savepoint: %w", err)
	}
	defer func() {
		if rbErr := sp.Rollback(ctx); rbErr != nil && err == nil {
			err = fmt.Errorf("roll back replay savepoint: %w", rbErr)
		}
	}()

	var cadenceStr string
	if contact.Cadence != nil {
		cadenceStr = *contact.Cadence
	}
	var createdContactBy *time.Time
	if cadenceType, parseErr := cadence.ParseCadence(cadenceStr); cadenceStr != "" && parseErr == nil {
		t := cadence.CalculateContactBy(contact.CreatedAt, cadenceType)
		createdContactBy = &t
	}
	if err := h.applyTx(ctx, sp, cadenceWriteRequest{
		ContactID:               contact.ID,
		Branch:                  repository.CadenceBranchUnconditional,
		ApplyLastContacted:      true,
		ApplyLastInteractionAt:  true,
		ApplyLastOutreachAt:     true,
		ApplyLastResponseAt:     true,
		ApplyContactBy:          true,
		ContactBy:               createdContactBy,
		ApplyAwaitingReplyUntil: true,
	}); err != nil {
		return nil, fmt.Errorf("write creation state: %w", err)
	}
	for _, p := range participations {
		row, err := h.contacts.GetContactTx(ctx, sp, contact.ID)
		if err != nil {
			return nil, fmt.Errorf("read replayed contact: %w", err)
		}
		if err := h.applyTx(ctx, sp, h.buildInteractionWrite(row, p.Direction, p.OccurredAt)); err != nil {
			return nil, fmt.Errorf("replay participation: %w", err)
		}
	}
	return h.contacts.GetContactTx(ctx, sp, contact.ID)
}

// lockedContactTx reads the contact's current cadence state for a write that
// decides its values from it. It takes the contact's cadence row lock first
// (repository.LockContactCadenceTx), so the decision and its write are
// serialized with a correction recompute of the contact.
func (h *CadenceUpdater) lockedContactTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID) (*repository.Contact, error) {
	if err := repository.LockContactCadenceTx(ctx, tx, contactID); err != nil {
		return nil, err
	}
	return h.contacts.GetContactTx(ctx, tx, contactID)
}

// sameInstant reports whether two optional timestamps hold the same value.
func sameInstant(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// --------------------------------------------------------------------------
// Shared write engine.
// --------------------------------------------------------------------------

// buildInteractionWrite builds the cadenceWriteRequest that records an
// interaction of direction at occurredAt on contact, its current state. Every
// source, a manual entry included, takes the forward-only branch (CAD-063):
// an interaction earlier than a column leaves it as it is.
//
// When the interaction advances last_contacted, it clears skip state
// (CAD-045) and, for a contact with a cadence, reschedules contact_by from
// it (CAD-008): a contact_by derived from the previous base (last_contacted,
// else created_at) is replaced, even by an earlier date, and one the user set
// moves only to a later date (repository.ContactByIsDerived decides which).
// An outbound sets awaiting_reply_until only when it advances
// last_outreach_at (CAD-063).
func (h *CadenceUpdater) buildInteractionWrite(contact *repository.Contact, direction string, occurredAt time.Time) cadenceWriteRequest {
	applyLastContacted, applyLastOutreachAt, applyLastResponseAt := repository.CadenceApplyFlagsByDirection(direction)
	advancesLastContacted := applyLastContacted && advances(contact.LastContacted, occurredAt)
	var cadenceStr string
	if contact.Cadence != nil {
		cadenceStr = *contact.Cadence
	}
	days := h.watchdog.DaysForCadence(cadenceStr)

	// Interaction-driven paths bump last_interaction_at whenever they
	// bump last_contacted (inbound + mutual). Outbound-only writes touch
	// neither field.
	req := cadenceWriteRequest{
		ContactID:              contact.ID,
		Branch:                 repository.CadenceBranchForward,
		ApplyLastContacted:     applyLastContacted,
		ApplyLastInteractionAt: applyLastContacted,
		ApplyLastOutreachAt:    applyLastOutreachAt,
		ApplyLastResponseAt:    applyLastResponseAt,
		ClearSkipState:         advancesLastContacted,
	}
	if applyLastContacted {
		t := occurredAt
		req.LastContacted = &t
		req.LastInteractionAt = &t
	}
	if applyLastOutreachAt {
		t := occurredAt
		req.LastOutreachAt = &t
	}
	if applyLastResponseAt {
		t := occurredAt
		req.LastResponseAt = &t
	}
	if cadenceType, err := cadence.ParseCadence(cadenceStr); advancesLastContacted && cadenceStr != "" && err == nil {
		t := cadence.CalculateContactBy(occurredAt, cadenceType)
		req.ApplyContactBy = true
		req.ContactBy = &t
		req.ReplaceContactBy = contactByIsDerived(contact, cadenceType)
	}
	if direction == repository.InteractionDirectionOutbound && days > 0 && advances(contact.LastOutreachAt, occurredAt) {
		deadline := cadence.AwaitingReplyUntil(occurredAt, days)
		req.ApplyAwaitingReplyUntil = true
		req.AwaitingReplyUntil = &deadline
	}
	return req
}

// advances reports whether occurredAt is later than the column's value, or
// the column is empty.
func advances(column *time.Time, occurredAt time.Time) bool {
	return column == nil || occurredAt.After(*column)
}

// contactByIsDerived reports whether contact's contact_by is the date its
// cadence gives for its base, last_contacted or else created_at, so a
// recording that advances last_contacted replaces it. An empty contact_by
// counts as derived.
func contactByIsDerived(contact *repository.Contact, cadenceType cadence.CadenceType) bool {
	if contact.ContactBy == nil {
		return true
	}
	base := contact.CreatedAt
	if contact.LastContacted != nil {
		base = *contact.LastContacted
	}
	return repository.ContactByIsDerived(*contact.ContactBy, base.Add(cadence.GetCadenceDuration(cadenceType)),
		contact.LastSkippedAt != nil, contact.ContactByDirectSetValue)
}

// applyTx is the shared write engine. Routes to UpdateContactCadenceForward
// or UpdateContactCadenceUnconditional based on req.Branch. A no-op
// request (every apply flag false) short-circuits to avoid issuing
// an UPDATE that would bump updated_at for nothing.
func (h *CadenceUpdater) applyTx(ctx context.Context, tx pgx.Tx, req cadenceWriteRequest) error {
	if !req.ApplyLastContacted && !req.ApplyLastInteractionAt && !req.ApplyLastOutreachAt && !req.ApplyLastResponseAt && !req.ApplyContactBy && !req.ApplyAwaitingReplyUntil && !req.ClearSkipState {
		return nil
	}
	if err := repository.SetDerivedWriterTx(ctx, tx, repository.DerivedWriterCadence); err != nil {
		return err
	}
	q := db.New(tx)
	switch req.Branch {
	case repository.CadenceBranchForward:
		return q.UpdateContactCadenceForward(ctx, db.UpdateContactCadenceForwardParams{
			ApplyLastContacted:      req.ApplyLastContacted,
			LastContacted:           req.LastContacted,
			ApplyLastInteractionAt:  req.ApplyLastInteractionAt,
			LastInteractionAt:       req.LastInteractionAt,
			ApplyLastOutreachAt:     req.ApplyLastOutreachAt,
			LastOutreachAt:          req.LastOutreachAt,
			ApplyLastResponseAt:     req.ApplyLastResponseAt,
			LastResponseAt:          req.LastResponseAt,
			ApplyContactBy:          req.ApplyContactBy,
			ContactBy:               req.ContactBy,
			ReplaceContactBy:        req.ReplaceContactBy,
			ApplyAwaitingReplyUntil: req.ApplyAwaitingReplyUntil,
			AwaitingReplyUntil:      req.AwaitingReplyUntil,
			ApplyClearSkipState:     req.ClearSkipState,
			ID:                      req.ContactID,
		})
	case repository.CadenceBranchUnconditional:
		return q.UpdateContactCadenceUnconditional(ctx, db.UpdateContactCadenceUnconditionalParams{
			ApplyLastContacted:      req.ApplyLastContacted,
			LastContacted:           req.LastContacted,
			ApplyLastInteractionAt:  req.ApplyLastInteractionAt,
			LastInteractionAt:       req.LastInteractionAt,
			ApplyLastOutreachAt:     req.ApplyLastOutreachAt,
			LastOutreachAt:          req.LastOutreachAt,
			ApplyLastResponseAt:     req.ApplyLastResponseAt,
			LastResponseAt:          req.LastResponseAt,
			ApplyContactBy:          req.ApplyContactBy,
			ContactBy:               req.ContactBy,
			ApplyAwaitingReplyUntil: req.ApplyAwaitingReplyUntil,
			AwaitingReplyUntil:      req.AwaitingReplyUntil,
			ApplyClearSkipState:     req.ClearSkipState,
			ID:                      req.ContactID,
		})
	default:
		return fmt.Errorf("cadence_updater: unknown branch %q", req.Branch)
	}
}

// --------------------------------------------------------------------------
// River worker wrapper.
// --------------------------------------------------------------------------

// CadenceUpdaterWorker is the river worker that dispatches queued
// CadenceUpdaterJobArgs to CadenceUpdater.HandleEvent. In cutover mode
// the inline recorder path claims the event first, so this worker is
// almost always a durable no-op — the claim already exists.
type CadenceUpdaterWorker struct {
	river.WorkerDefaults[consumerjobs.CadenceUpdaterJobArgs]
	bus     eventBusTx
	pool    *pgxpool.Pool
	handler *CadenceUpdater
}

func NewCadenceUpdaterWorker(bus eventBusTx, pool *pgxpool.Pool, handler *CadenceUpdater) *CadenceUpdaterWorker {
	return &CadenceUpdaterWorker{
		bus:     bus,
		pool:    pool,
		handler: handler,
	}
}

func (w *CadenceUpdaterWorker) Work(ctx context.Context, j *river.Job[consumerjobs.CadenceUpdaterJobArgs]) error {
	env, err := w.bus.GetEvent(ctx, j.Args.EventID)
	if err != nil {
		return fmt.Errorf("fetch event %s: %w", j.Args.EventID, err)
	}
	return pgx.BeginTxFunc(ctx, w.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return w.handler.HandleEvent(ctx, tx, env)
	})
}

func (*CadenceUpdaterWorker) Timeout(*river.Job[consumerjobs.CadenceUpdaterJobArgs]) time.Duration {
	return 30 * time.Second
}

// CadenceModeFromConfig narrows the config string to one of the two
// valid mode names. Unknown values fall back to off with an ERROR log
// — a misconfigured consumer MUST NOT silently write. config.Validate
// rejects unknown values at startup; this fallback defends test-
// constructed configs.
func CadenceModeFromConfig(mode string) string {
	switch mode {
	case config.EventBusCadenceModeOff:
		return CadenceModeOff
	case config.EventBusCadenceModeCutover:
		return CadenceModeCutover
	default:
		logger.Error().
			Str("mode", mode).
			Msg("cadence_updater: unknown mode; defaulting to off to avoid unsafe writes")
		return CadenceModeOff
	}
}
