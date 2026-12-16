package consumer

import (
	"context"
	"fmt"
	"testing"
	"time"

	"personal-crm/backend/internal/cadence"
	"personal-crm/backend/internal/config"
	"personal-crm/backend/internal/events"
	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------
// Cadence_updater unit tests. Exercises applyTx, buildInteractionWrite,
// the branch matrix, mode gates, and claim dedupe without a live DB.
// The writes-to-contact side effects are covered by integration tests
// in backend/tests/.
// -----------------------------------------------------------------------------

// stubClaimer is the in-memory eventClaimer used by unit tests. Records
// calls and lets the test decide whether the claim succeeds.
type stubClaimer struct {
	calls         int
	lastEventID   uuid.UUID
	lastConsumer  string
	claimedResult bool
	returnErr     error
}

func (s *stubClaimer) TryClaimTx(_ context.Context, _ pgx.Tx, eventID uuid.UUID, consumer string) (bool, error) {
	s.calls++
	s.lastEventID = eventID
	s.lastConsumer = consumer
	if s.returnErr != nil {
		return false, s.returnErr
	}
	return s.claimedResult, nil
}

// stubContactReader returns a stored contact on GetContactTx; tests set
// the contact field directly to simulate the live row.
type stubContactReader struct {
	contact *repository.Contact
	err     error
}

func (s *stubContactReader) GetContactTx(_ context.Context, _ pgx.Tx, _ uuid.UUID) (*repository.Contact, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.contact, nil
}

// newUnitUpdater builds a CadenceUpdater with stub dependencies. queries
// is nil — applyTx would panic if actually called. Tests that exercise
// applyTx end-to-end live in the integration suite; these tests verify
// the pre-applyTx branching (mode gates, claim dedupe, build-request
// math) which never reaches the SQL layer.
// unitContact returns c with an ID, a creation time and the given cadence
// ("" for none), as buildInteractionWrite reads a contact row.
func unitContact(cadenceStr string, c repository.Contact) *repository.Contact {
	c.ID = uuid.New()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	}
	if cadenceStr != "" {
		c.Cadence = &cadenceStr
	}
	return &c
}

func newUnitUpdater(mode string) (*CadenceUpdater, *stubClaimer, *stubContactReader) {
	claims := &stubClaimer{claimedResult: true}
	contacts := &stubContactReader{}
	h := NewCadenceUpdater(claims, contacts, nil, mode, false, config.TestConfig().Watchdog)
	return h, claims, contacts
}

// -----------------------------------------------------------------------------
// buildInteractionWrite — direction matrix and the forward gate.
// Asserts apply flags, values, and branch selection without touching
// the DB. buildInteractionWrite takes no source, so every source,
// a manual entry included, gets the request these tests pin (CAD-063).
// -----------------------------------------------------------------------------

func TestBuildInteractionWrite_Outbound_WritesOnlyLastOutreachAt(t *testing.T) {
	h, _, _ := newUnitUpdater(CadenceModeCutover)
	occ := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)

	req := h.buildInteractionWrite(unitContact("weekly", repository.Contact{}), repository.InteractionDirectionOutbound, occ)

	require.Equal(t, repository.CadenceBranchForward, req.Branch)
	require.False(t, req.ApplyLastContacted)
	require.False(t, req.ApplyLastInteractionAt, "outbound never touches last_interaction_at")
	require.True(t, req.ApplyLastOutreachAt)
	require.False(t, req.ApplyLastResponseAt)
	require.False(t, req.ApplyContactBy, "outbound never touches contact_by")
	require.NotNil(t, req.LastOutreachAt)
	require.True(t, req.LastOutreachAt.Equal(occ))
}

func TestBuildInteractionWrite_Inbound_WritesThreeFields(t *testing.T) {
	h, _, _ := newUnitUpdater(CadenceModeCutover)
	occ := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)

	req := h.buildInteractionWrite(unitContact("weekly", repository.Contact{}), repository.InteractionDirectionInbound, occ)

	require.Equal(t, repository.CadenceBranchForward, req.Branch)
	require.True(t, req.ApplyLastContacted)
	require.True(t, req.ApplyLastInteractionAt, "inbound bumps last_interaction_at alongside last_contacted")
	require.False(t, req.ApplyLastOutreachAt, "inbound does NOT bump last_outreach_at")
	require.True(t, req.ApplyLastResponseAt)
	require.True(t, req.ApplyContactBy)
	require.NotNil(t, req.ContactBy)
	require.NotNil(t, req.LastInteractionAt)
	require.True(t, req.LastInteractionAt.Equal(occ))
}

func TestBuildInteractionWrite_Mutual_WritesAllFour(t *testing.T) {
	h, _, _ := newUnitUpdater(CadenceModeCutover)
	occ := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)

	req := h.buildInteractionWrite(unitContact("weekly", repository.Contact{}), repository.InteractionDirectionMutual, occ)

	require.Equal(t, repository.CadenceBranchForward, req.Branch)
	require.True(t, req.ApplyLastContacted)
	require.True(t, req.ApplyLastInteractionAt, "mutual bumps last_interaction_at alongside last_contacted")
	require.True(t, req.ApplyLastOutreachAt)
	require.True(t, req.ApplyLastResponseAt)
	require.True(t, req.ApplyContactBy)
}

func TestBuildInteractionWrite_NoCadence_SkipsContactBy(t *testing.T) {
	h, _, _ := newUnitUpdater(CadenceModeCutover)
	occ := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)

	req := h.buildInteractionWrite(unitContact("", repository.Contact{}), repository.InteractionDirectionMutual, occ)

	require.True(t, req.ApplyLastContacted)
	require.False(t, req.ApplyContactBy, "contact_by gate requires cadence to be set")
	require.Nil(t, req.ContactBy)
}

func TestBuildInteractionWrite_ForwardGate_OlderIncoming(t *testing.T) {
	h, _, _ := newUnitUpdater(CadenceModeCutover)
	tPrev := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	tOlder := tPrev.Add(-7 * 24 * time.Hour)

	req := h.buildInteractionWrite(unitContact("weekly", repository.Contact{LastContacted: &tPrev}), repository.InteractionDirectionMutual, tOlder)

	require.Equal(t, repository.CadenceBranchForward, req.Branch)
	// Apply flags stay true — the SQL's forward guard is what refuses the
	// regression. ApplyContactBy specifically falls to false because the
	// time-gate is violated.
	require.True(t, req.ApplyLastContacted)
	require.False(t, req.ApplyContactBy,
		"older incoming against existing prev must not recompute contact_by")
	require.False(t, req.ClearSkipState,
		"older incoming moves no clock, so a skip in effect stays")
}

// TestBuildInteractionWrite_NilPrev_BackdatedApplies pins the nil-prev row
// CON-001 depends on: creation leaves last_contacted NULL, so a backdated
// interaction re-derives contact_by from its past instant.
func TestBuildInteractionWrite_NilPrev_BackdatedApplies(t *testing.T) {
	t.Parallel()
	h, _, _ := newUnitUpdater(CadenceModeCutover)
	past := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC).Add(-60 * 24 * time.Hour)

	req := h.buildInteractionWrite(unitContact("weekly", repository.Contact{}), repository.InteractionDirectionInbound, past)

	require.True(t, req.ApplyContactBy)
	require.True(t, req.ClearSkipState)
}

// TestBuildInteractionWrite_ContactByReplacedOnlyWhenDerived pins CAD-008's
// rule for the stored contact_by when an interaction advances last_contacted:
// a contact_by derived from the previous base is replaced, even by an earlier
// date, and one the user set moves only forward.
func TestBuildInteractionWrite_ContactByReplacedOnlyWhenDerived(t *testing.T) {
	t.Parallel()
	h, _, _ := newUnitUpdater(CadenceModeCutover)
	created := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	past := created.Add(-20 * 24 * time.Hour)
	derived := cadence.CalculateContactBy(created, cadence.CadenceMonthly)
	directSet := created.AddDate(0, 0, 3)

	for _, tc := range []struct {
		name        string
		contact     repository.Contact
		wantReplace bool
	}{
		{name: "creation-derived", contact: repository.Contact{CreatedAt: created, ContactBy: &derived}, wantReplace: true},
		{name: "empty", contact: repository.Contact{CreatedAt: created}, wantReplace: true},
		{name: "direct set", contact: repository.Contact{CreatedAt: created, ContactBy: &directSet, ContactByDirectSetValue: &directSet}, wantReplace: false},
		{name: "skip in effect", contact: repository.Contact{CreatedAt: created, ContactBy: &directSet, LastSkippedAt: &created}, wantReplace: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := h.buildInteractionWrite(unitContact("monthly", tc.contact), repository.InteractionDirectionMutual, past)
			require.True(t, req.ApplyContactBy)
			require.Equal(t, tc.wantReplace, req.ReplaceContactBy)
		})
	}
}

// TestBuildInteractionWrite_AwaitingReplyOnlyFromAdvancingOutbound pins
// CAD-063's awaiting-reply rule: an outbound sets awaiting_reply_until only
// when it advances last_outreach_at.
func TestBuildInteractionWrite_AwaitingReplyOnlyFromAdvancingOutbound(t *testing.T) {
	t.Parallel()
	h, _, _ := newUnitUpdater(CadenceModeCutover)
	latest := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)

	older := h.buildInteractionWrite(unitContact("monthly", repository.Contact{LastOutreachAt: &latest}), repository.InteractionDirectionOutbound, latest.Add(-24*time.Hour))
	require.False(t, older.ApplyAwaitingReplyUntil, "an older outbound must not set the wait")

	later := h.buildInteractionWrite(unitContact("monthly", repository.Contact{LastOutreachAt: &latest}), repository.InteractionDirectionOutbound, latest.Add(time.Hour))
	require.True(t, later.ApplyAwaitingReplyUntil)
}

// -----------------------------------------------------------------------------
// HandleEvent — mode gate, payload validation, claim dedupe.
// -----------------------------------------------------------------------------

func TestHandleEvent_ModeOff_NoClaimNoWrite(t *testing.T) {
	h, claims, _ := newUnitUpdater(CadenceModeOff)
	env := mustRecordedEnv(t, events.InteractionRecordedPayload{
		Version:    2,
		ContactID:  uuid.New(),
		Direction:  repository.InteractionDirectionMutual,
		OccurredAt: time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC),
		Source:     repository.InteractionSourceTelegram,
	})
	require.NoError(t, h.HandleEvent(t.Context(), nonNilTx(), env))
	require.Zero(t, claims.calls, "off-mode must not attempt a claim")
}

func TestHandleEvent_V1Payload_Rejected(t *testing.T) {
	h, claims, _ := newUnitUpdater(CadenceModeCutover)
	env := mustRecordedEnv(t, events.InteractionRecordedPayload{
		Version:   1,
		ContactID: uuid.New(),
		Direction: repository.InteractionDirectionMutual,
	})
	require.NoError(t, h.HandleEvent(t.Context(), nonNilTx(), env),
		"V1 payload must be rejected cleanly without error (no river retry)")
	require.Zero(t, claims.calls, "V1 rejection fires before claim attempt")
}

// TestHandleEvent_AcceptsV2AndV3 confirms both the existing V2 payload
// and the V3 payload (which carries SuppressFollowUp) are accepted by
// the cadence dispatcher. CadenceUpdater ignores SuppressFollowUp
// itself — it only matters to FollowUpManager — but the version check
// must pass for V3 so cadence math still fires.
//
// Uses claimedResult=false to short-circuit the no-op branch (we only
// need to confirm dispatch reaches the claim attempt; the actual write
// path is exercised by integration tests).
func TestHandleEvent_AcceptsV2AndV3(t *testing.T) {
	for _, version := range []int{2, 3} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			h, claims, _ := newUnitUpdater(CadenceModeCutover)
			claims.claimedResult = false // short-circuit: no write attempt
			env := mustRecordedEnv(t, events.InteractionRecordedPayload{
				Version:    version,
				ContactID:  uuid.New(),
				Direction:  repository.InteractionDirectionMutual,
				OccurredAt: time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC),
				Source:     repository.InteractionSourceTelegram,
			})
			require.NoError(t, h.HandleEvent(t.Context(), nonNilTx(), env))
			require.Equal(t, 1, claims.calls,
				"V%d payload must reach the claim attempt", version)
		})
	}
}

func TestHandleEvent_AlreadyClaimed_NoOp(t *testing.T) {
	h, claims, _ := newUnitUpdater(CadenceModeCutover)
	claims.claimedResult = false

	env := mustRecordedEnv(t, events.InteractionRecordedPayload{
		Version:    2,
		ContactID:  uuid.New(),
		Direction:  repository.InteractionDirectionMutual,
		OccurredAt: time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC),
		Source:     repository.InteractionSourceTelegram,
	})
	require.NoError(t, h.HandleEvent(t.Context(), nonNilTx(), env))
	require.Equal(t, 1, claims.calls)
	require.Equal(t, env.ID, claims.lastEventID)
	require.Equal(t, repository.EventConsumerCadenceUpdater, claims.lastConsumer)
}

// -----------------------------------------------------------------------------
// Mode=off guards on the direct-invoke APIs.
// -----------------------------------------------------------------------------

func TestBulkApply_ModeOff_NoOp(t *testing.T) {
	h, _, _ := newUnitUpdater(CadenceModeOff)
	require.NoError(t, h.BulkApply(t.Context(), nonNilTx(), uuid.New(), repository.ContactCadenceFields{}))
}

func TestApplyContactByOverride_ModeOff_NoOp(t *testing.T) {
	h, _, _ := newUnitUpdater(CadenceModeOff)
	require.NoError(t, h.ApplyContactByOverride(t.Context(), nonNilTx(), uuid.New(), nil))
}

// -----------------------------------------------------------------------------
// Helpers.
// -----------------------------------------------------------------------------

func mustRecordedEnv(t *testing.T, payload events.InteractionRecordedPayload) *events.Envelope {
	t.Helper()
	if payload.OccurredAt.IsZero() {
		payload.OccurredAt = time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	}
	if payload.Source == "" {
		payload.Source = repository.InteractionSourceTelegram
	}
	if payload.InteractionID == uuid.Nil {
		payload.InteractionID = uuid.New()
	}
	raw, err := events.Marshal(events.KindInteractionRecorded, payload)
	require.NoError(t, err)
	return &events.Envelope{
		ID:         uuid.New(),
		Source:     payload.Source,
		SourceID:   payload.InteractionID.String(),
		Kind:       events.KindInteractionRecorded,
		Payload:    raw,
		ObservedAt: payload.OccurredAt,
	}
}
