//go:build integration_testdb

package mcpknowledge

import (
	"fmt"
	"testing"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestListProposals observes list_proposals returning proposed assertions
// oldest first, optionally about one contact, each with the current
// assertions accepting it would replace, its producer kinds and the newest
// three notes its calls wrote, and no provenance quote.
func TestListProposals(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("two proposals for two contacts, unfiltered and filtered", func(t *testing.T) {
		// spec: MCP-020.list-evidence
		t.Parallel()
		// A fixture of its own, so the unfiltered list holds only these.
		f := newFixture(t)
		a, b := f.seed(t), f.seed(t)
		first := f.propose(t, text(a, "job_title", "Manager", userLocator()))
		second := f.propose(t, text(b, "job_title", "Director", userLocator()))

		var listed []uuid.UUID
		for _, p := range f.proposals(t, `"limit":25`).Items {
			listed = append(listed, p.ID)
		}
		assert.Equal(t, []uuid.UUID{first.ID, second.ID}, listed, "oldest first")

		onlyA := f.proposals(t, `"limit":25,"contact_id":"`+a.String()+`"`).Items
		require.Len(t, onlyA, 1)
		assert.Equal(t, first.ID, onlyA[0].ID)
		assert.Equal(t, a, onlyA[0].ContactID)
		assert.Equal(t, "Manager", onlyA[0].textValue(t))
		onlyB := f.proposals(t, `"limit":25,"contact_id":"`+b.String()+`"`).Items
		require.Len(t, onlyB, 1)
		assert.Equal(t, second.ID, onlyB[0].ID)
	})

	t.Run("a single-cardinality proposal over a current accepted value", func(t *testing.T) {
		// spec: MCP-020.list-evidence
		t.Parallel()
		c := f.seed(t)
		current := f.assertFact(t, c, `"predicate":"job_title","value":"Engineer"`)
		proposal := f.propose(t, text(c, "job_title", "Manager", userLocator()))

		got := f.proposalAbout(t, c, proposal.ID)
		assert.Equal(t, "Manager", got.textValue(t))
		require.Len(t, got.Replaces, 1)
		assert.Equal(t, current.ID, got.Replaces[0].ID)
		assert.Equal(t, "job_title", got.Replaces[0].Predicate)
		assert.Equal(t, "Engineer", got.Replaces[0].textValue(t))
	})

	t.Run("a partner_of proposal over the proposed partner's current partner", func(t *testing.T) {
		// spec: MCP-020.list-evidence
		t.Parallel()
		c, partner, partnersPartner := f.seed(t), f.seed(t), f.seed(t)
		current := f.assertFact(t, partner, `"predicate":"partner_of","object_contact_id":"`+partnersPartner.String()+`"`)
		f.ok(t, "review_proposal", reviewArgs(current.ID, `"accept":true,`+replaces()), &asserted{})
		proposal := f.assertFact(t, c, `"predicate":"partner_of","object_contact_id":"`+partner.String()+`"`)

		got := f.proposalAbout(t, c, proposal.ID)
		assert.Equal(t, c, got.ContactID)
		assert.Equal(t, "partner_of", got.Predicate)
		assert.Equal(t, &partner, got.Object.ContactID, "the proposal names the other end as its object")
		require.Len(t, got.Replaces, 1)
		replaced := got.Replaces[0]
		assert.Equal(t, current.ID, replaced.ID)
		require.NotNil(t, replaced.Subject, "a replaced edge of two other contacts names both")
		assert.ElementsMatch(t, []uuid.UUID{partner, partnersPartner}, []uuid.UUID{*replaced.Subject.ContactID, *replaced.Object.ContactID})
	})

	t.Run("a multi-valued proposal replaces nothing", func(t *testing.T) {
		// spec: MCP-020.list-evidence
		t.Parallel()
		c := f.seed(t)
		f.assertFact(t, c, `"predicate":"preference","value":"tea"`)
		proposal := f.propose(t, text(c, "preference", "coffee", userLocator()))

		got := f.proposalAbout(t, c, proposal.ID)
		assert.NotNil(t, got.Replaces)
		assert.Empty(t, got.Replaces)
	})

	t.Run("a proposal backed by a call that wrote four notes", func(t *testing.T) {
		// spec: MCP-020.list-evidence
		t.Parallel()
		f := f.own(t)
		c, partner := f.seed(t), f.seed(t)
		proposal := f.assertFact(t, c, `"predicate":"partner_of","object_contact_id":"`+partner.String()+`"`)
		require.Equal(t, repository.AssertionStatusProposed, proposal.Status)
		call := f.lastCall(t)
		require.Equal(t, "assert_fact", call.Tool)

		// The call wrote four notes, a minute apart; the newest three are
		// listed, newest first.
		start := accelerated.GetCurrentTime().UTC().Add(-time.Hour)
		notes := make([]uuid.UUID, 4)
		for i := range notes {
			id, err := f.reads.TestInsertCallNote(f.ctx, c, fmt.Sprintf("evidence %d", i), mcp.SourceRef(call.ID), start.Add(time.Duration(i)*time.Minute))
			require.NoError(t, err)
			notes[i] = id
		}

		got := f.proposalAbout(t, c, proposal.ID)
		assert.Equal(t, []string{repository.ProducerKindAgent}, got.Producers)
		require.Len(t, got.Notes, 3)
		for i, want := range []int{3, 2, 1} {
			assert.Equal(t, notes[want], got.Notes[i].ID)
			assert.Equal(t, fmt.Sprintf("evidence %d", want), got.Notes[i].Body.Text)
		}
		assert.Equal(t, &partner, got.Object.ContactID)
	})

	t.Run("a proposal from the extractor", func(t *testing.T) {
		// spec: MCP-020.list-evidence
		t.Parallel()
		c := f.seed(t)
		proposal := f.propose(t, text(c, "job_title", "Manager", extractorLocator("she runs the team now")))

		got := f.proposalAbout(t, c, proposal.ID)
		assert.Equal(t, []string{repository.ProducerKindExtractor}, got.Producers)
		assert.NotNil(t, got.Notes)
		assert.Empty(t, got.Notes)
	})

	t.Run("a quote on the backing provenance is not returned", func(t *testing.T) {
		// spec: MCP-020.no-quotes
		t.Parallel()
		c := f.seed(t)
		quote := "quoted-" + uuid.NewString()
		proposal := f.propose(t, text(c, "job_title", "Manager", extractorLocator(quote)))

		result, isError := f.call(t, "list_proposals", `{"intent":"review what is pending","limit":25,"contact_id":"`+c.String()+`"}`)
		require.False(t, isError, result)
		assert.Contains(t, result, proposal.ID.String())
		assert.NotContains(t, result, quote)
	})
}
