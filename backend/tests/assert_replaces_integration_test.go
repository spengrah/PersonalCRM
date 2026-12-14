//go:build integration_testdb

package tests

import (
	"context"
	"testing"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/tests/testsupport"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// replacesTx runs ReplacesTx in its own committed transaction and returns the
// ids it lists.
func (h *assertHarness) replacesTx(t *testing.T, ctx context.Context, proposalID uuid.UUID) []uuid.UUID {
	t.Helper()
	var rows []repository.Assertion
	h.inTx(t, ctx, func(tx pgx.Tx) error {
		var err error
		rows, err = h.svc.ReplacesTx(ctx, tx, proposalID)
		return err
	})
	ids := make([]uuid.UUID, 0, len(rows))
	for i := range rows {
		ids = append(ids, rows[i].ID)
	}
	return ids
}

// acceptExpectingRefusal runs AcceptTx expecting ErrReplacesChanged, then
// commits the transaction, so the rows read afterwards show what AcceptTx
// itself wrote.
func (h *assertHarness) acceptExpectingRefusal(t *testing.T, ctx context.Context, id uuid.UUID, expect []uuid.UUID) {
	t.Helper()
	h.inTx(t, ctx, func(tx pgx.Tx) error {
		_, err := h.svc.AcceptTx(ctx, tx, id, service.AcceptRequest{ExpectReplaces: &expect})
		require.ErrorIs(t, err, service.ErrReplacesChanged)
		return nil
	})
}

// TestAssertService_AcceptChecksReplaces observes that ReplacesTx lists the
// accepted assertions an acceptance would supersede or bound, and that an
// acceptance naming that set applies only while the set still holds.
//
// spec: MCP-020.list-evidence, MCP-020.accept-checks-seen-current
func TestAssertService_AcceptChecksReplaces(t *testing.T) {
	testsupport.RequireDatabase(t)
	t.Parallel()
	h, ctx := newAssertHarness(t, ctx0())

	t.Run("single-cardinality proposal over a current value", func(t *testing.T) {
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		current := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")).Assertion
		proposal := h.propose(t, ctx, textFactReq(subject, "job_title", "Manager", gen.Prefix(), "b"))

		assert.Equal(t, []uuid.UUID{current.ID}, h.replacesTx(t, ctx, proposal.ID))
	})

	t.Run("multi-valued proposal replaces nothing", func(t *testing.T) {
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		h.assertTx(t, ctx, textFactReq(subject, "preference", "coffee", gen.Prefix(), "a"))
		proposal := h.propose(t, ctx, textFactReq(subject, "preference", "tea", gen.Prefix(), "b"))

		assert.Empty(t, h.replacesTx(t, ctx, proposal.ID))
	})

	t.Run("expected set that still holds applies", func(t *testing.T) {
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		current := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")).Assertion
		proposal := h.propose(t, ctx, textFactReq(subject, "job_title", "Manager", gen.Prefix(), "b"))
		expect := h.replacesTx(t, ctx, proposal.ID)

		out := h.acceptTx(t, ctx, proposal.ID, service.AcceptRequest{ExpectReplaces: &expect})

		assert.Equal(t, repository.AssertionStatusAccepted, out.Assertion.Status)
		assert.Equal(t, repository.AssertionStatusSuperseded, h.row(t, ctx, current.ID).Status)
	})

	t.Run("new accepted assertion in the slot since the set was read is refused", func(t *testing.T) {
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		proposal := h.propose(t, ctx, textFactReq(subject, "job_title", "Manager", gen.Prefix(), "a"))
		expect := h.replacesTx(t, ctx, proposal.ID)
		require.Empty(t, expect)
		arrived := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "b")).Assertion

		h.acceptExpectingRefusal(t, ctx, proposal.ID, expect)

		h.requireUnchanged(t, ctx, proposal)
		h.requireUnchanged(t, ctx, arrived)
	})

	t.Run("expected assertion superseded by another since is refused", func(t *testing.T) {
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		h.assertTx(t, ctx, textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a"))
		proposal := h.propose(t, ctx, textFactReq(subject, "job_title", "Manager", gen.Prefix(), "b"))
		expect := h.replacesTx(t, ctx, proposal.ID)
		require.Len(t, expect, 1)
		successor := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Director", gen.Prefix(), "c")).Assertion

		h.acceptExpectingRefusal(t, ctx, proposal.ID, expect)

		h.requireUnchanged(t, ctx, proposal)
		h.requireUnchanged(t, ctx, successor)
	})

	t.Run("same-value stint added since the set was read is refused", func(t *testing.T) {
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		// The first stint holds today and ends before the later stint starts,
		// whatever year the test runs in.
		year := accelerated.GetCurrentTime().UTC().Year()
		stintReq := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "a")
		stintReq.ValidFrom, stintReq.ValidTo = day(year-5, 1, 1), day(year+10, 1, 1)
		stint := h.assertTx(t, ctx, stintReq).Assertion
		// Undated, the write would widen the stint's validity, so it lands proposed.
		proposal := h.assertTx(t, ctx, noDisplace(textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "b"))).Assertion
		require.Equal(t, repository.AssertionStatusProposed, proposal.Status)
		expect := h.replacesTx(t, ctx, proposal.ID)
		require.Empty(t, expect, "accepting it would only widen the stint")
		laterReq := textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "c")
		laterReq.ValidFrom = day(year+11, 1, 1)
		later := h.assertTx(t, ctx, laterReq).Assertion
		require.Equal(t, repository.AssertionStatusAccepted, later.Status)
		require.Equal(t, []uuid.UUID{later.ID}, h.replacesTx(t, ctx, proposal.ID), "accepting it would now merge the later stint")

		h.acceptExpectingRefusal(t, ctx, proposal.ID, expect)

		h.requireUnchanged(t, ctx, proposal)
		h.requireUnchanged(t, ctx, stint)
		h.requireUnchanged(t, ctx, later)
	})

	t.Run("no expectation given accepts as before", func(t *testing.T) {
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		proposal := h.propose(t, ctx, textFactReq(subject, "job_title", "Manager", gen.Prefix(), "a"))
		arrived := h.assertTx(t, ctx, textFactReq(subject, "job_title", "Engineer", gen.Prefix(), "b")).Assertion

		out := h.acceptTx(t, ctx, proposal.ID, service.AcceptRequest{})

		assert.Equal(t, repository.AssertionStatusAccepted, out.Assertion.Status)
		assert.Equal(t, repository.AssertionStatusSuperseded, h.row(t, ctx, arrived.ID).Status)
	})
}
