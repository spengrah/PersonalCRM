//go:build integration_testdb

package mcpknowledge

import (
	"bytes"
	"fmt"
	"slices"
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
// oldest first, optionally about some contacts, each with the current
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

	t.Run("proposals about a contact and their partner, in one call", func(t *testing.T) {
		// spec: MCP-020.filter-by-contacts
		t.Parallel()
		a, b, other := f.seed(t), f.seed(t), f.seed(t)
		aTitle := f.propose(t, text(a, "job_title", "Manager", userLocator()))
		bTitle := f.propose(t, text(b, "job_title", "Director", userLocator()))
		f.propose(t, text(other, "job_title", "Engineer", userLocator()))
		partners := f.proposeEdge(t, a, "partner_of", b)
		// The store keeps a partner_of edge with its ends in UUID order.
		subject := min(a.String(), b.String())

		about := func(items []listedProposal) map[uuid.UUID]string {
			out := map[uuid.UUID]string{}
			for _, p := range items {
				_, seen := out[p.ID]
				assert.False(t, seen, "proposal %s listed twice", p.ID)
				out[p.ID] = p.ContactID.String()
			}
			return out
		}
		want := map[uuid.UUID]string{aTitle.ID: a.String(), bTitle.ID: b.String(), partners: subject}
		both := about(f.proposals(t, `"limit":25,"contact_ids":["`+a.String()+`","`+b.String()+`"]`).Items)
		assert.Equal(t, want, both, "each proposal about either contact, once, the edge about its subject")
		mixed := about(f.proposals(t, `"limit":25,"contact_ids":["`+b.String()+`"],"contact_id":"`+a.String()+`"`).Items)
		assert.Equal(t, want, mixed, "contact_id is one more of contact_ids")

		object := a
		if subject == a.String() {
			object = b
		}
		onlyObject := f.proposals(t, `"limit":25,"contact_ids":["`+object.String()+`"]`).Items
		edge := slices.IndexFunc(onlyObject, func(p listedProposal) bool { return p.ID == partners })
		require.GreaterOrEqual(t, edge, 0, "the edge is listed for its object")
		assert.Equal(t, object, onlyObject[edge].ContactID)
		require.NotNil(t, onlyObject[edge].Object)
		require.NotNil(t, onlyObject[edge].Object.ContactID)
		assert.Equal(t, subject, onlyObject[edge].Object.ContactID.String(), "presented from the object's side, with the other end as its object")
	})

	t.Run("several contacts, one deleted", func(t *testing.T) {
		// spec: MCP-020.filter-by-contacts
		t.Parallel()
		message := f.refused(t, "list_proposals", `{"intent":"review what is pending","contact_ids":["`+f.seed(t).String()+`","`+f.deleted(t).String()+`"]}`)
		assert.Contains(t, message, "search_contacts")
	})

	t.Run("a single-cardinality proposal over a current accepted value", func(t *testing.T) {
		// spec: MCP-020.list-evidence
		t.Parallel()
		c := f.seed(t)
		// The current title holds from 2024 to a day five years ahead, so an
		// agent sees the interval it would replace.
		until := fmt.Sprintf("%d-01-01", accelerated.GetCurrentTime().UTC().Year()+5)
		current := f.assertFact(t, c, `"predicate":"job_title","value":"Engineer","valid_from":"2024-01-01","valid_to":"`+until+`"`)
		proposal := f.propose(t, text(c, "job_title", "Manager", userLocator()))

		got := f.proposalAbout(t, c, proposal.ID)
		assert.Equal(t, "Manager", got.textValue(t))
		require.Len(t, got.Replaces, 1)
		replaced := got.Replaces[0]
		assert.Equal(t, current.ID, replaced.ID)
		assert.Equal(t, "job_title", replaced.Predicate)
		assert.Equal(t, "Engineer", replaced.textValue(t))
		require.NotNil(t, replaced.ValidFrom)
		require.NotNil(t, replaced.ValidTo)
		assert.Equal(t, "2024-01-01", *replaced.ValidFrom)
		assert.Equal(t, until, *replaced.ValidTo)
	})

	t.Run("a partner_of proposal over a current partner since deleted: the replaced edge listed without the deleted contact, and accepted", func(t *testing.T) {
		// spec: MCP-020.list-evidence, MCP-020.accept-checks-seen-current
		t.Parallel()
		a, deleted, c := f.seed(t), f.seed(t), f.seed(t)
		current := f.assertFact(t, a, `"predicate":"partner_of","object_contact_id":"`+deleted.String()+`"`)
		require.Equal(t, repository.AssertionStatusAccepted, current.Status)
		gone, err := f.h.ContactService().GetContact(f.ctx, deleted)
		require.NoError(t, err)
		require.NoError(t, f.h.ContactService().DeleteContact(f.ctx, deleted))
		proposal := f.proposeEdge(t, a, "partner_of", c)

		result, isError := f.call(t, "list_proposals", `{"intent":"review what is pending","limit":25,"contact_id":"`+a.String()+`"}`)
		require.False(t, isError, result)
		assertNotNamed(t, result, deleted, gone.FullName)
		got := f.proposalAbout(t, a, proposal)
		require.Len(t, got.Replaces, 1, "the edge an acceptance supersedes is listed")
		assert.Equal(t, current.ID, got.Replaces[0].ID)
		assert.Nil(t, got.Replaces[0].Object)

		var accepted asserted
		f.ok(t, "review_proposal", reviewArgs(proposal, `"accept":true,`+replaces(current.ID)), &accepted)
		assert.Equal(t, repository.AssertionStatusAccepted, accepted.Status)
		assert.Equal(t, repository.AssertionStatusSuperseded, f.status(t, current.ID))
	})

	t.Run("a deleted contact is not found; a live contact with no proposals lists none", func(t *testing.T) {
		// spec: MCP-007.is-error-result, MCP-020.list-evidence
		t.Parallel()
		message := f.refused(t, "list_proposals", `{"intent":"review what is pending","contact_id":"`+f.deleted(t).String()+`"}`)
		assert.Contains(t, message, "search_contacts")
		assert.Empty(t, f.proposals(t, `"contact_id":"`+f.seed(t).String()+`"`).Items)
	})

	t.Run("a partner_of proposal over the proposed partner's current partner", func(t *testing.T) {
		// spec: MCP-020.list-evidence
		t.Parallel()
		c, partner, partnersPartner := f.seed(t), f.seed(t), f.seed(t)
		current := f.assertFact(t, partner, `"predicate":"partner_of","object_contact_id":"`+partnersPartner.String()+`"`)
		require.Equal(t, repository.AssertionStatusAccepted, current.Status)
		proposal := f.proposeEdge(t, c, "partner_of", partner)

		got := f.proposalAbout(t, c, proposal)
		assert.Equal(t, c, got.ContactID)
		assert.Equal(t, "partner_of", got.Predicate)
		assert.Equal(t, &partner, got.Object.ContactID, "the proposal names the other end as its object")
		require.Len(t, got.Replaces, 1)
		replaced := got.Replaces[0]
		assert.Equal(t, current.ID, replaced.ID)
		require.NotNil(t, replaced.Subject, "a replaced edge of two other contacts names both")
		assert.ElementsMatch(t, []uuid.UUID{partner, partnersPartner}, []uuid.UUID{*replaced.Subject.ContactID, *replaced.Object.ContactID})
	})

	// The store keeps a partner_of edge with its ends in UUID order, so the
	// deleted end is its subject in one case and its object in the other.
	for _, order := range []struct {
		name         string
		deletedFirst bool
	}{{"first", true}, {"last", false}} {
		t.Run("a partner_of proposal over the proposed partner's partner since deleted, stored "+order.name+": the replaced edge names the proposed partner as its subject", func(t *testing.T) {
			// spec: MCP-020.list-evidence
			t.Parallel()
			c, partner, deleted := f.seed(t), f.seed(t), f.seed(t)
			if (bytes.Compare(deleted[:], partner[:]) < 0) != order.deletedFirst {
				partner, deleted = deleted, partner
			}
			current := f.assertFact(t, partner, `"predicate":"partner_of","object_contact_id":"`+deleted.String()+`"`)
			require.Equal(t, repository.AssertionStatusAccepted, current.Status)
			gone, err := f.h.ContactService().GetContact(f.ctx, deleted)
			require.NoError(t, err)
			require.NoError(t, f.h.ContactService().DeleteContact(f.ctx, deleted))
			proposal := f.proposeEdge(t, c, "partner_of", partner)

			result, isError := f.call(t, "list_proposals", `{"intent":"review what is pending","limit":25,"contact_id":"`+c.String()+`"}`)
			require.False(t, isError, result)
			assertNotNamed(t, result, deleted, gone.FullName)
			got := f.proposalAbout(t, c, proposal)
			assert.Equal(t, &partner, got.Object.ContactID, "the proposal names the proposed partner as its object")
			require.Len(t, got.Replaces, 1)
			replaced := got.Replaces[0]
			assert.Equal(t, current.ID, replaced.ID)
			require.NotNil(t, replaced.Subject, "an omitted subject would read as the contact, making the replaced edge the proposed one")
			assert.Equal(t, &partner, replaced.Subject.ContactID)
			assert.Nil(t, replaced.Object)
		})
	}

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
		c := f.seed(t)
		// A research call's fact that awaits review names its call (MCP-024).
		// Only the call's id joins the proposal to the notes, so the call
		// itself is not stored.
		call := uuid.New()
		proposal := f.propose(t, text(c, "health_condition", "asthma", agentLocator(call)))

		// The call wrote four notes, a minute apart; the newest three are
		// listed, newest first.
		start := accelerated.GetCurrentTime().UTC().Add(-time.Hour)
		notes := make([]uuid.UUID, 4)
		for i := range notes {
			// A note an MCP call writes names it as mcp:<call id> (MCP-016).
			id, err := f.reads.TestInsertCallNote(f.ctx, c, fmt.Sprintf("evidence %d", i), mcp.SourceRef(call), start.Add(time.Duration(i)*time.Minute))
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
		assert.Equal(t, "asthma", got.textValue(t))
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
