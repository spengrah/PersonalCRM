//go:build integration_testdb

package tests

import (
	"context"
	"testing"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/tests/testsupport"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stateOfRow is the AssertionState a stored row carries.
func stateOfRow(a *repository.Assertion) service.AssertionState {
	return service.AssertionState{
		Status:     a.Status,
		Confidence: a.Confidence,
		TrustTier:  a.TrustTier,
		ValidFrom:  utcOrNil(a.ValidFrom),
		ValidTo:    utcOrNil(a.ValidTo),
	}
}

func utcOrNil(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// requireChange fails unless changed holds exactly one entry for row, of kind,
// whose Before is row's state before the call and whose After is its stored
// state now.
func (h *assertHarness) requireChange(t *testing.T, ctx context.Context, changed []service.AssertionChange, before *repository.Assertion, kind service.AssertionChangeKind) {
	t.Helper()
	var found []service.AssertionChange
	for _, c := range changed {
		if c.AssertionID == before.ID {
			found = append(found, c)
		}
	}
	require.Len(t, found, 1, "one change entry for %s", before.ID)
	assert.Equal(t, kind, found[0].Kind)
	assert.Equal(t, stateOfRow(before), found[0].Before, "state before the call")
	assert.Equal(t, stateOfRow(h.row(t, ctx, before.ID)), found[0].After, "state after the call")
}

// TestAssertService_ReportsChangedAssertions observes that AssertTx, AcceptTx
// and RejectTx each return every existing assertion they changed, with its
// state before and after the call, and no assertion they left unchanged
// (KNW-095).
func TestAssertService_ReportsChangedAssertions(t *testing.T) {
	testsupport.RequireDatabase(t)
	t.Parallel()
	h, ctx := newAssertHarness(t, ctx0())

	t.Run("supersession", func(t *testing.T) {
		// spec: KNW-095.changed-listed, KNW-095.prior-state
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		prior := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")).Assertion

		out := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Manager", gen.Prefix(), "b"))

		require.Len(t, out.Changed, 1)
		h.requireChange(t, ctx, out.Changed, prior, service.AssertionChangeSuperseded)
		assert.Equal(t, repository.AssertionStatusSuperseded, out.Changed[0].After.Status)
	})

	t.Run("bounding", func(t *testing.T) {
		// spec: KNW-095.changed-listed, KNW-095.prior-state
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		prior := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")).Assertion
		future := accelerated.GetCurrentTime().UTC().Truncate(time.Microsecond).Add(72 * time.Hour)
		successor := textFactReq(subject, "job_title", "Manager", gen.Prefix(), "b")
		successor.ValidFrom = &future

		out := h.assertTx(t, ctx, successor)

		require.Len(t, out.Changed, 1)
		h.requireChange(t, ctx, out.Changed, prior, service.AssertionChangeBounded)
		assert.Equal(t, repository.AssertionStatusAccepted, out.Changed[0].After.Status)
		require.NotNil(t, out.Changed[0].After.ValidTo)
		assert.True(t, future.Equal(*out.Changed[0].After.ValidTo))
	})

	t.Run("widening", func(t *testing.T) {
		// spec: KNW-095.changed-listed, KNW-095.prior-state
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		priorReq := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")
		priorReq.ValidFrom = day(2020, 3, 1)
		prior := h.assertTx(t, ctx, priorReq).Assertion
		earlier := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "b")
		earlier.ValidFrom = day(2018, 3, 1)

		out := h.assertTx(t, ctx, earlier)

		assert.Equal(t, prior.ID, out.Assertion.ID)
		require.Len(t, out.Changed, 1)
		h.requireChange(t, ctx, out.Changed, prior, service.AssertionChangeWidened)
		assert.Equal(t, day(2018, 3, 1), out.Changed[0].After.ValidFrom)
	})

	t.Run("merge", func(t *testing.T) {
		// spec: KNW-095.changed-listed, KNW-095.prior-state
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		firstReq := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")
		firstReq.ValidFrom, firstReq.ValidTo = day(2010, 1, 1), day(2012, 1, 1)
		first := h.assertTx(t, ctx, firstReq).Assertion
		secondReq := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "b")
		secondReq.ValidFrom = day(2014, 1, 1)
		second := h.assertTx(t, ctx, secondReq).Assertion
		bridge := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "c")
		bridge.ValidFrom, bridge.ValidTo = day(2011, 1, 1), day(2015, 1, 1)

		out := h.assertTx(t, ctx, bridge)

		require.Len(t, out.Changed, 2)
		h.requireChange(t, ctx, out.Changed, first, service.AssertionChangeWidened)
		h.requireChange(t, ctx, out.Changed, second, service.AssertionChangeMerged)
	})

	t.Run("corroboration that raises confidence", func(t *testing.T) {
		// spec: KNW-095.changed-listed, KNW-095.prior-state
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		lowReq := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")
		lowReq.Confidence = 60
		prior := h.assertTx(t, ctx, lowReq).Assertion
		high := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "b")
		high.Confidence = 90

		out := h.assertTx(t, ctx, high)

		require.Len(t, out.Changed, 1)
		h.requireChange(t, ctx, out.Changed, prior, service.AssertionChangeCorroborated)
		assert.EqualValues(t, 90, out.Changed[0].After.Confidence)
	})

	t.Run("corroboration that raises confidence within the existing validity", func(t *testing.T) {
		// spec: KNW-095.changed-listed, KNW-095.prior-state
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		lowReq := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")
		lowReq.ValidFrom = day(2020, 1, 1)
		lowReq.Confidence = 60
		prior := h.assertTx(t, ctx, lowReq).Assertion
		within := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "b")
		within.ValidFrom = day(2021, 1, 1)
		within.Confidence = 80

		out := h.assertTx(t, ctx, within)

		assert.Equal(t, prior.ID, out.Assertion.ID)
		require.Len(t, out.Changed, 1)
		h.requireChange(t, ctx, out.Changed, prior, service.AssertionChangeCorroborated)
		assert.EqualValues(t, 80, out.Changed[0].After.Confidence)
	})

	t.Run("concurrent corroborations each report only what they replaced", func(t *testing.T) {
		// spec: KNW-095.changed-listed, KNW-095.prior-state
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		// preference is multi-valued, so no slot lock orders the two writers:
		// each reads the row at 60 before either writes it.
		extracted := textFactReq(subject, "preference", "tea", gen.Prefix(), "a")
		extracted.Locators = []service.ProvenanceLocator{{
			SourceKind:   repository.SourceKindAnarlogTranscript,
			SourceID:     gen.Prefix() + "transcript",
			ProducerKind: repository.ProducerKindExtractor,
		}}
		extracted.Confidence = 60
		prior := h.assertTx(t, ctx, extracted).Assertion
		agentWrite := func(suffix string) service.AssertRequest {
			req := textFactReq(subject, "preference", "tea", gen.Prefix(), suffix)
			req.Locators = []service.ProvenanceLocator{agentLocator(gen.Prefix(), suffix)}
			return req
		}

		first, err := h.database.Pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = first.Rollback(ctx) }()
		firstOut, err := h.svc.AssertTx(ctx, first, agentWrite("b"))
		require.NoError(t, err)
		firstPID, err := h.database.Queries.WithTx(first).TestBackendPID(ctx)
		require.NoError(t, err)

		second, err := h.database.Pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = second.Rollback(ctx) }()
		type result struct {
			out service.AssertOutcome
			err error
		}
		done := make(chan result, 1)
		go func() {
			out, err := h.svc.AssertTx(ctx, second, agentWrite("c"))
			done <- result{out, err}
		}()
		h.waitUntilBlocking(t, ctx, firstPID)
		require.NoError(t, first.Commit(ctx))
		var got result
		select {
		case got = <-done:
		case <-time.After(10 * time.Second):
			require.FailNow(t, "the second corroboration did not finish after the first committed")
		}
		require.NoError(t, got.err)
		require.NoError(t, second.Commit(ctx))

		require.Len(t, firstOut.Changed, 1)
		assert.Equal(t, prior.ID, firstOut.Changed[0].AssertionID)
		assert.Equal(t, stateOfRow(prior), firstOut.Changed[0].Before)
		assert.EqualValues(t, 80, firstOut.Changed[0].After.Confidence)
		assert.Equal(t, prior.ID, got.out.Assertion.ID)
		assert.Empty(t, got.out.Changed, "the second write changed only provenance")
		h.requireProvenanceCount(t, ctx, prior.ID, 3)
	})

	t.Run("corroboration that changes nothing", func(t *testing.T) {
		// spec: KNW-095.changed-listed
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		prior := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")).Assertion

		out := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "b"))

		assert.Equal(t, prior.ID, out.Assertion.ID)
		assert.Empty(t, out.Changed)
	})

	t.Run("the inserted row is flagged, and an existing one is not", func(t *testing.T) {
		// spec: KNW-095.inserted-flagged
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		first := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a"))
		assert.True(t, first.Created, "the first write inserted its row")

		again := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "b"))
		assert.Equal(t, first.Assertion.ID, again.Assertion.ID)
		assert.False(t, again.Created, "a corroboration inserts no row")

		successor := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Manager", gen.Prefix(), "c"))
		assert.True(t, successor.Created, "a successor inserts its row")
		for _, c := range successor.Changed {
			assert.NotEqual(t, successor.Assertion.ID, c.AssertionID, "the inserted row is not listed as changed")
		}
	})

	t.Run("acceptance that supersedes an accepted assertion lists both", func(t *testing.T) {
		// spec: KNW-095.changed-listed, KNW-095.prior-state
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		current := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")).Assertion
		proposal := h.propose(t, ctx, textFactReq(subject, "job_title", "Manager", gen.Prefix(), "b"))

		out := h.acceptTx(t, ctx, proposal.ID, service.AcceptRequest{})

		assert.Equal(t, proposal.ID, out.Assertion.ID)
		require.Len(t, out.Changed, 2)
		h.requireChange(t, ctx, out.Changed, proposal, service.AssertionChangeAccepted)
		h.requireChange(t, ctx, out.Changed, current, service.AssertionChangeSuperseded)
	})

	t.Run("rejection", func(t *testing.T) {
		// spec: KNW-095.changed-listed, KNW-095.prior-state
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		proposal := h.propose(t, ctx, textFactReq(subject, "job_title", "Manager", gen.Prefix(), "a"))

		var out service.AssertOutcome
		h.inTx(t, ctx, func(tx pgx.Tx) error {
			var err error
			out, err = h.svc.RejectTx(ctx, tx, proposal.ID)
			return err
		})

		require.Len(t, out.Changed, 1)
		h.requireChange(t, ctx, out.Changed, proposal, service.AssertionChangeRejected)
		assert.Equal(t, repository.AssertionStatusRejected, out.Changed[0].After.Status)
	})
}

// propose asserts req as a forced proposal.
func (h *assertHarness) propose(t *testing.T, ctx context.Context, req service.AssertRequest) *repository.Assertion {
	t.Helper()
	req.ForceConfirm = true
	a := h.assertTx(t, ctx, req).Assertion
	require.Equal(t, repository.AssertionStatusProposed, a.Status)
	return a
}

// acceptTx runs AcceptTx in its own committed transaction.
func (h *assertHarness) acceptTx(t *testing.T, ctx context.Context, id uuid.UUID, req service.AcceptRequest) service.AssertOutcome {
	t.Helper()
	var out service.AssertOutcome
	h.inTx(t, ctx, func(tx pgx.Tx) error {
		var err error
		out, err = h.svc.AcceptTx(ctx, tx, id, req)
		return err
	})
	return out
}
