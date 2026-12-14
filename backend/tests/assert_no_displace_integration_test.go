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

// assertTx runs AssertTx in its own committed transaction and registers
// cleanup of the events it published.
func (h *assertHarness) assertTx(t *testing.T, ctx context.Context, req service.AssertRequest) service.AssertOutcome {
	t.Helper()
	var out service.AssertOutcome
	h.inTx(t, ctx, func(tx pgx.Tx) error {
		var err error
		out, err = h.svc.AssertTx(ctx, tx, req)
		return err
	})
	h.cleanupAssertionEvents(t, ctx, out.Assertion.ID)
	return out
}

// inTx runs fn in a transaction and commits it.
func (h *assertHarness) inTx(t *testing.T, ctx context.Context, fn func(tx pgx.Tx) error) {
	t.Helper()
	tx, err := h.database.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	require.NoError(t, fn(tx))
	require.NoError(t, tx.Commit(ctx))
}

// row reads an assertion back.
func (h *assertHarness) row(t *testing.T, ctx context.Context, id uuid.UUID) *repository.Assertion {
	t.Helper()
	a, err := h.assertionRepo.GetAssertion(ctx, id)
	require.NoError(t, err)
	return a
}

// noDisplace returns req with NoDisplace set.
func noDisplace(req service.AssertRequest) service.AssertRequest {
	req.NoDisplace = true
	return req
}

// requireUnchanged fails unless the stored row still equals before.
func (h *assertHarness) requireUnchanged(t *testing.T, ctx context.Context, before *repository.Assertion) {
	t.Helper()
	after := h.row(t, ctx, before.ID)
	assert.Equal(t, before.Status, after.Status, "status")
	assert.Equal(t, before.Confidence, after.Confidence, "confidence")
	assert.Equal(t, before.TrustTier, after.TrustTier, "trust tier")
	assert.Equal(t, before.ValidFrom, after.ValidFrom, "valid_from")
	assert.Equal(t, before.ValidTo, after.ValidTo, "valid_to")
	assert.Equal(t, before.KnowledgeTo, after.KnowledgeTo, "knowledge_to")
	assert.Equal(t, before.SupersededBy, after.SupersededBy, "superseded_by")
}

// TestAssertTx_NoDisplaceLanding observes where a NoDisplace write lands on a
// single-cardinality slot, case by case (KNW-093).
func TestAssertTx_NoDisplaceLanding(t *testing.T) {
	testsupport.RequireDatabase(t)
	t.Parallel()
	h, ctx := newAssertHarness(t, ctx0())

	t.Run("different value over a current accepted assertion lands proposed", func(t *testing.T) {
		// spec: KNW-093.supersede-or-bound-proposed
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		current := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")).Assertion
		require.Equal(t, repository.AssertionStatusAccepted, current.Status)

		out := h.assertTx(t, ctx, noDisplace(textFactReq(subject, "job_title", "Manager", gen.Prefix(), "b")))

		assert.Equal(t, repository.AssertionStatusProposed, out.Assertion.Status)
		assert.Empty(t, out.Changed)
		h.requireUnchanged(t, ctx, current)
	})

	t.Run("a write that would promote a proposed assertion leaves it proposed", func(t *testing.T) {
		// spec: KNW-093.corroboration-provenance-only
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		proposedReq := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")
		proposedReq.ForceConfirm = true
		proposed := h.assertTx(t, ctx, proposedReq).Assertion
		require.Equal(t, repository.AssertionStatusProposed, proposed.Status)

		out := h.assertTx(t, ctx, noDisplace(textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "b")))

		assert.Equal(t, proposed.ID, out.Assertion.ID, "the write corroborates the proposed row")
		assert.Empty(t, out.Changed)
		h.requireUnchanged(t, ctx, proposed)
		h.requireProvenanceCount(t, ctx, proposed.ID, 2)
	})

	t.Run("empty slot lands accepted", func(t *testing.T) {
		// spec: KNW-093.otherwise-unchanged
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")

		out := h.assertTx(t, ctx, noDisplace(textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")))

		assert.Equal(t, repository.AssertionStatusAccepted, out.Assertion.Status)
		assert.Empty(t, out.Changed)
	})

	t.Run("equal value corroborates the accepted assertion", func(t *testing.T) {
		// spec: KNW-093.corroboration-provenance-only
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		current := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")).Assertion

		out := h.assertTx(t, ctx, noDisplace(textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "b")))

		assert.Equal(t, current.ID, out.Assertion.ID)
		assert.Empty(t, out.Changed)
		h.requireUnchanged(t, ctx, current)
		h.requireProvenanceCount(t, ctx, current.ID, 2)
	})

	t.Run("equal value within the accepted assertion's validity corroborates it", func(t *testing.T) {
		// spec: KNW-093.corroboration-provenance-only
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		currentReq := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")
		currentReq.ValidFrom = day(2020, 3, 1)
		current := h.assertTx(t, ctx, currentReq).Assertion

		within := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "b")
		within.ValidFrom = day(2021, 6, 1)
		within.Confidence = 95
		out := h.assertTx(t, ctx, noDisplace(within))

		assert.Equal(t, current.ID, out.Assertion.ID)
		assert.Empty(t, out.Changed)
		h.requireUnchanged(t, ctx, current)
		h.requireProvenanceCount(t, ctx, current.ID, 2)
	})

	t.Run("existing assertion bounded in the past is not displaced", func(t *testing.T) {
		// spec: KNW-093.otherwise-unchanged
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		now := accelerated.GetCurrentTime().UTC().Truncate(time.Microsecond)
		pastReq := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")
		pastReq.ValidFrom = ptrTime(now.Add(-200 * 24 * time.Hour))
		pastReq.ValidTo = ptrTime(now.Add(-100 * 24 * time.Hour))
		past := h.assertTx(t, ctx, pastReq).Assertion

		out := h.assertTx(t, ctx, noDisplace(textFactReq(subject, "job_title", "Manager", gen.Prefix(), "b")))

		assert.Equal(t, repository.AssertionStatusAccepted, out.Assertion.Status)
		assert.Empty(t, out.Changed)
		h.requireUnchanged(t, ctx, past)
	})

	t.Run("past-bounded write of another value coexists with the current one", func(t *testing.T) {
		// spec: KNW-093.otherwise-unchanged
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		current := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")).Assertion
		now := accelerated.GetCurrentTime().UTC().Truncate(time.Microsecond)

		pastReq := textFactReq(subject, "job_title", "Intern", gen.Prefix(), "b")
		pastReq.ValidFrom = ptrTime(now.Add(-200 * 24 * time.Hour))
		pastReq.ValidTo = ptrTime(now.Add(-100 * 24 * time.Hour))
		out := h.assertTx(t, ctx, noDisplace(pastReq))

		assert.Equal(t, repository.AssertionStatusAccepted, out.Assertion.Status)
		assert.Empty(t, out.Changed)
		h.requireUnchanged(t, ctx, current)
	})

	t.Run("future successor lands proposed instead of bounding the current assertion", func(t *testing.T) {
		// spec: KNW-093.supersede-or-bound-proposed
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		current := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")).Assertion

		successor := textFactReq(subject, "job_title", "Manager", gen.Prefix(), "b")
		successor.ValidFrom = ptrTime(accelerated.GetCurrentTime().UTC().Truncate(time.Microsecond).Add(72 * time.Hour))
		out := h.assertTx(t, ctx, noDisplace(successor))

		assert.Equal(t, repository.AssertionStatusProposed, out.Assertion.Status)
		assert.Empty(t, out.Changed)
		h.requireUnchanged(t, ctx, current)
	})

	t.Run("reaffirmation capped at a future successor's bound corroborates the assertion", func(t *testing.T) {
		// spec: KNW-093.otherwise-unchanged
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		currentReq := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")
		currentReq.ValidFrom = day(2020, 1, 1)
		currentID := h.assertTx(t, ctx, currentReq).Assertion.ID
		successor := textFactReq(subject, "job_title", "Manager", gen.Prefix(), "b")
		successor.ValidFrom = ptrTime(accelerated.GetCurrentTime().UTC().Truncate(time.Microsecond).Add(72 * time.Hour))
		require.Equal(t, repository.AssertionStatusAccepted, h.assertTx(t, ctx, successor).Assertion.Status)
		current := h.row(t, ctx, currentID)
		require.NotNil(t, current.SupersededBy, "the successor bounds the current assertion")

		// Accepting this write would widen the assertion past the successor's
		// bound, which the store caps back to the assertion's own window.
		reaffirm := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "c")
		reaffirm.ValidFrom = day(2021, 1, 1)
		out := h.assertTx(t, ctx, noDisplace(reaffirm))

		assert.Equal(t, current.ID, out.Assertion.ID, "the write corroborates the bounded assertion")
		assert.Equal(t, repository.AssertionStatusAccepted, out.Assertion.Status)
		assert.Empty(t, out.Changed)
		h.requireUnchanged(t, ctx, current)
	})

	t.Run("widening write lands proposed", func(t *testing.T) {
		// spec: KNW-093.widen-or-merge-proposed
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		currentReq := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")
		currentReq.ValidFrom = day(2020, 3, 1)
		current := h.assertTx(t, ctx, currentReq).Assertion

		earlier := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "b")
		earlier.ValidFrom = day(2018, 3, 1)
		out := h.assertTx(t, ctx, noDisplace(earlier))

		assert.NotEqual(t, current.ID, out.Assertion.ID)
		assert.Equal(t, repository.AssertionStatusProposed, out.Assertion.Status)
		assert.Empty(t, out.Changed)
		h.requireUnchanged(t, ctx, current)
	})

	t.Run("write bridging two accepted stints lands proposed", func(t *testing.T) {
		// spec: KNW-093.widen-or-merge-proposed
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		firstReq := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")
		firstReq.ValidFrom, firstReq.ValidTo = day(2010, 1, 1), day(2012, 1, 1)
		first := h.assertTx(t, ctx, firstReq).Assertion
		secondReq := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "b")
		secondReq.ValidFrom = day(2014, 1, 1)
		second := h.assertTx(t, ctx, secondReq).Assertion
		require.NotEqual(t, first.ID, second.ID)

		bridge := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "c")
		bridge.ValidFrom, bridge.ValidTo = day(2011, 1, 1), day(2015, 1, 1)
		out := h.assertTx(t, ctx, noDisplace(bridge))

		assert.Equal(t, repository.AssertionStatusProposed, out.Assertion.Status)
		assert.Empty(t, out.Changed)
		h.requireUnchanged(t, ctx, first)
		h.requireUnchanged(t, ctx, second)
	})

	t.Run("multi-valued predicate never displaces", func(t *testing.T) {
		// spec: KNW-093.otherwise-unchanged
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		coffee := h.assertTx(t, ctx, textFactReq(subject, "preference", "coffee", gen.Prefix(), "a")).Assertion

		out := h.assertTx(t, ctx, noDisplace(textFactReq(subject, "preference", "tea", gen.Prefix(), "b")))

		assert.Equal(t, repository.AssertionStatusAccepted, out.Assertion.Status)
		assert.Empty(t, out.Changed)
		h.requireUnchanged(t, ctx, coffee)
	})
}

// requireProvenanceCount fails unless the assertion carries n provenance rows.
func (h *assertHarness) requireProvenanceCount(t *testing.T, ctx context.Context, id uuid.UUID, n int) {
	t.Helper()
	provs, err := h.assertionRepo.ListProvenance(ctx, id)
	require.NoError(t, err)
	assert.Len(t, provs, n, "provenance rows")
}

// day returns the UTC midnight of a calendar day.
func day(y int, m time.Month, d int) *time.Time {
	t := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	return &t
}

// agentLocator builds an agent provenance locator, whose trust tier ranks
// below a user locator's.
func agentLocator(prefix, srcSuffix string) service.ProvenanceLocator {
	return service.ProvenanceLocator{
		SourceKind:   repository.SourceKindAgentSession,
		SourceID:     prefix + "agent:" + srcSuffix,
		ProducerKind: repository.ProducerKindAgent,
	}
}

// TestAssertTx_NoDisplaceCorroboration observes that a NoDisplace write that
// corroborates an existing assertion appends its provenance and changes no
// status, confidence, trust tier or validity (KNW-093).
func TestAssertTx_NoDisplaceCorroboration(t *testing.T) {
	testsupport.RequireDatabase(t)
	t.Parallel()
	h, ctx := newAssertHarness(t, ctx0())

	// existingThenCorroborate asserts the existing row with an agent locator,
	// then the same proposition with NoDisplace and a user locator, which
	// outranks it.
	existingThenCorroborate := func(t *testing.T, existingConfidence, writeConfidence int16, forceConfirm bool) (existing *repository.Assertion, out service.AssertOutcome) {
		t.Helper()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		existingReq := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")
		existingReq.Locators = []service.ProvenanceLocator{agentLocator(gen.Prefix(), "a")}
		existingReq.Confidence = existingConfidence
		existingReq.ForceConfirm = forceConfirm
		existing = h.assertTx(t, ctx, existingReq).Assertion

		write := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "b")
		write.Confidence = writeConfidence
		out = h.assertTx(t, ctx, noDisplace(write))
		require.Equal(t, existing.ID, out.Assertion.ID, "the write corroborates the existing row")
		return existing, out
	}

	t.Run("accepted row at lower confidence", func(t *testing.T) {
		// spec: KNW-093.corroboration-provenance-only
		t.Parallel()
		existing, out := existingThenCorroborate(t, 60, 90, false)
		require.Equal(t, repository.AssertionStatusAccepted, existing.Status)

		assert.Empty(t, out.Changed)
		h.requireUnchanged(t, ctx, existing)
		h.requireProvenanceCount(t, ctx, existing.ID, 2)
	})

	t.Run("proposed row at lower confidence", func(t *testing.T) {
		// spec: KNW-093.corroboration-provenance-only
		t.Parallel()
		existing, out := existingThenCorroborate(t, 60, 90, true)
		require.Equal(t, repository.AssertionStatusProposed, existing.Status)

		assert.Empty(t, out.Changed)
		h.requireUnchanged(t, ctx, existing)
		h.requireProvenanceCount(t, ctx, existing.ID, 2)
	})

	t.Run("proposed row at higher confidence stays proposed", func(t *testing.T) {
		// spec: KNW-093.corroboration-provenance-only
		t.Parallel()
		existing, out := existingThenCorroborate(t, 90, 60, true)
		require.Equal(t, repository.AssertionStatusProposed, existing.Status)

		assert.Empty(t, out.Changed)
		h.requireUnchanged(t, ctx, existing)
		h.requireProvenanceCount(t, ctx, existing.ID, 2)
	})

	t.Run("concurrent insert falls back to corroboration", func(t *testing.T) {
		// spec: KNW-093.corroboration-provenance-only
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")

		// The first writer inserts and holds its transaction open. preference is
		// multi-valued, so no slot lock orders the two writers: the second finds
		// no committed row, inserts, and waits on the first's uncommitted row.
		first, err := h.database.Pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = first.Rollback(ctx) }()
		firstReq := textFactReq(subject, "preference", "tea", gen.Prefix(), "a")
		firstReq.Locators = []service.ProvenanceLocator{agentLocator(gen.Prefix(), "a")}
		firstReq.Confidence = 60
		inserted, err := h.svc.AssertTx(ctx, first, firstReq)
		require.NoError(t, err)
		h.cleanupAssertionEvents(t, ctx, inserted.Assertion.ID)
		firstPID, err := h.database.Queries.WithTx(first).TestBackendPID(ctx)
		require.NoError(t, err)

		second, err := h.database.Pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = second.Rollback(ctx) }()
		secondReq := textFactReq(subject, "preference", "tea", gen.Prefix(), "b")
		secondReq.Confidence = 90
		type result struct {
			out service.AssertOutcome
			err error
		}
		done := make(chan result, 1)
		go func() {
			out, err := h.svc.AssertTx(ctx, second, noDisplace(secondReq))
			done <- result{out, err}
		}()
		h.waitUntilBlocking(t, ctx, firstPID)
		require.NoError(t, first.Commit(ctx))

		var got result
		select {
		case got = <-done:
		case <-time.After(10 * time.Second):
			require.FailNow(t, "the second insert did not finish after the first committed")
		}
		require.NoError(t, got.err)
		require.NoError(t, second.Commit(ctx))

		assert.Equal(t, inserted.Assertion.ID, got.out.Assertion.ID, "the second writer corroborates the first's row")
		assert.Empty(t, got.out.Changed)
		h.requireUnchanged(t, ctx, inserted.Assertion)
		h.requireProvenanceCount(t, ctx, inserted.Assertion.ID, 2)
	})
}

// waitUntilBlocking blocks until another backend waits on a lock the backend
// blockerPID holds.
func (h *assertHarness) waitUntilBlocking(t *testing.T, ctx context.Context, blockerPID int32) {
	t.Helper()
	require.Eventually(t, func() bool {
		n, err := h.database.Queries.TestCountBackendsBlockedBy(ctx, blockerPID)
		return err == nil && n > 0
	}, 10*time.Second, 10*time.Millisecond, "no backend waited on backend %d", blockerPID)
}
