//go:build integration_testdb

package mcpknowledge

import (
	"encoding/json"
	"fmt"
	"maps"
	"testing"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAssertionChanges observes each existing assertion assert_fact or
// review_proposal changed recorded as an assertion change row of the call,
// with its whole state before and after, read back through get_call and
// compared with the stored assertion before and after the call.
func TestAssertionChanges(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// stored reads an assertion's state as a change row records it.
	stored := func(t *testing.T, id uuid.UUID) service.AssertionState {
		t.Helper()
		a, err := repository.NewAssertionRepository(f.h.Database().Queries).GetAssertion(f.ctx, id)
		require.NoError(t, err)
		utc := func(v *time.Time) *time.Time {
			if v == nil {
				return nil
			}
			u := v.UTC()
			return &u
		}
		return service.AssertionState{Status: a.Status, Confidence: a.Confidence, TrustTier: a.TrustTier, ValidFrom: utc(a.ValidFrom), ValidTo: utc(a.ValidTo)}
	}
	// requireStates requires the call's change rows to be exactly one per
	// assertion in want, each holding that assertion's state before and after.
	// Each row consumes its assertion, so a second row of one assertion fails
	// even when the count matches.
	// A row recording an assertion the call created, or the proposal a
	// review accepted, is not a state change, and is left out.
	requireStates := func(t *testing.T, call gotCall, want map[uuid.UUID][2]service.AssertionState) {
		t.Helper()
		var changes []gotChange
		for _, c := range call.Changes {
			if c.Field == mcp.FieldAssertionState {
				changes = append(changes, c)
			}
		}
		require.Len(t, changes, len(want))
		unmatched := maps.Clone(want)
		for _, c := range changes {
			assert.Equal(t, string(mcp.EntityAssertion), c.Entity)
			assert.Equal(t, mcp.FieldAssertionState, c.Field)
			states, ok := unmatched[c.EntityID]
			require.True(t, ok, "one change row of assertion %s", c.EntityID)
			delete(unmatched, c.EntityID)
			assert.JSONEq(t, stateJSON(t, states[0]), stateJSON(t, c.Previous), "previous state of %s", c.EntityID)
			assert.JSONEq(t, stateJSON(t, states[1]), stateJSON(t, c.Current), "current state of %s", c.EntityID)
		}
	}
	// A current job title holds from 2024 to a day five years ahead, so the
	// state before the call has both dates and the agent's trust tier.
	dated := `"predicate":"job_title","value":"Engineer","valid_from":"2024-01-01","valid_to":"` + fmt.Sprintf("%d-01-01", accelerated.GetCurrentTime().UTC().Year()+5) + `"`

	t.Run("an assertion superseding another", func(t *testing.T) {
		// spec: MCP-027.kinds
		t.Parallel()
		f := f.own(t)
		c := f.seed(t)
		old := f.assertFact(t, c, dated)
		before := stored(t, old.ID)
		require.NotNil(t, before.TrustTier)
		successor := f.assertFact(t, c, `"predicate":"job_title","value":"Manager"`)

		call := f.lastCall(t)
		require.Equal(t, "assert_fact", call.Tool)
		after := stored(t, old.ID)
		assert.Equal(t, repository.AssertionStatusSuperseded, after.Status)
		requireStates(t, call, map[uuid.UUID][2]service.AssertionState{old.ID: {before, after}})
		// spec: MCP-027.creations
		require.Equal(t, mcp.FieldRow, call.Changes[0].Field, "the assertion the call created is recorded first")
		assert.Equal(t, successor.ID, call.Changes[0].EntityID)
		assert.JSONEq(t, stateJSON(t, stored(t, successor.ID)), stateJSON(t, call.Changes[0].Current))
	})

	t.Run("an acceptance that supersedes", func(t *testing.T) {
		// spec: MCP-027.kinds
		t.Parallel()
		f := f.own(t)
		c := f.seed(t)
		current := f.assertFact(t, c, dated)
		proposal := f.propose(t, text(c, "job_title", "Manager", userLocator()))
		currentBefore, proposalBefore := stored(t, current.ID), stored(t, proposal.ID)
		f.ok(t, "review_proposal", reviewArgs(proposal.ID, `"accept":true,`+replaces(current.ID)), &asserted{})

		call := f.lastCall(t)
		require.Equal(t, "review_proposal", call.Tool)
		currentAfter, proposalAfter := stored(t, current.ID), stored(t, proposal.ID)
		assert.Equal(t, repository.AssertionStatusSuperseded, currentAfter.Status)
		assert.Equal(t, repository.AssertionStatusAccepted, proposalAfter.Status)
		requireStates(t, call, map[uuid.UUID][2]service.AssertionState{
			current.ID:  {currentBefore, currentAfter},
			proposal.ID: {proposalBefore, proposalAfter},
		})
	})

	t.Run("a rejection", func(t *testing.T) {
		// spec: MCP-027.kinds
		t.Parallel()
		f := f.own(t)
		req := text(f.seed(t), "job_title", "Manager", userLocator())
		from := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		req.ValidFrom = &from
		proposal := f.propose(t, req)
		before := stored(t, proposal.ID)
		f.ok(t, "review_proposal", reviewArgs(proposal.ID, `"accept":false`), &asserted{})

		call := f.lastCall(t)
		require.Equal(t, "review_proposal", call.Tool)
		after := stored(t, proposal.ID)
		assert.Equal(t, repository.AssertionStatusRejected, after.Status)
		requireStates(t, call, map[uuid.UUID][2]service.AssertionState{proposal.ID: {before, after}})
	})

	t.Run("an always-confirm fact that accepts a pending proposal", func(t *testing.T) {
		// spec: MCP-040.pending-proposal-accepted, MCP-027.kinds
		t.Parallel()
		f := f.own(t)
		c := f.seed(t)
		proposal := f.direct(t, text(c, "health_condition", "asthma", extractorLocator("they mentioned their asthma")))
		require.Equal(t, repository.AssertionStatusProposed, proposal.Status, "the extractor's always-confirm fact awaits review")
		before := stored(t, proposal.ID)
		got := f.assertFact(t, c, `"predicate":"health_condition","value":"asthma"`)
		require.Equal(t, proposal.ID, got.ID, "the agent's fact corroborates the proposal")
		assert.Equal(t, repository.AssertionStatusAccepted, got.Status)

		call := f.lastCall(t)
		require.Equal(t, "assert_fact", call.Tool)
		after := stored(t, proposal.ID)
		assert.Equal(t, repository.AssertionStatusAccepted, after.Status)
		requireStates(t, call, map[uuid.UUID][2]service.AssertionState{proposal.ID: {before, after}})
	})

	t.Run("a fact that absorbs a pending proposal into the accepted value", func(t *testing.T) {
		// spec: MCP-040.pending-proposal-accepted, MCP-027.kinds
		t.Parallel()
		f := f.own(t)
		c := f.seed(t)
		// The accepted title holds from 2024; the proposal, as research
		// leaves one, holds the same title with no dates.
		current := f.assertFact(t, c, `"predicate":"job_title","value":"Engineer","valid_from":"2024-01-01"`)
		proposal := f.propose(t, text(c, "job_title", "Engineer", agentLocator(uuid.New())))
		currentBefore, proposalBefore := stored(t, current.ID), stored(t, proposal.ID)
		got := f.assertFact(t, c, `"predicate":"job_title","value":"Engineer"`)
		assert.Equal(t, current.ID, got.ID, "the accepted title absorbs the proposal")
		assert.Equal(t, repository.AssertionStatusAccepted, got.Status)

		call := f.lastCall(t)
		require.Equal(t, "assert_fact", call.Tool)
		currentAfter, proposalAfter := stored(t, current.ID), stored(t, proposal.ID)
		assert.Equal(t, repository.AssertionStatusAccepted, currentAfter.Status)
		assert.NotEqual(t, repository.AssertionStatusProposed, proposalAfter.Status)
		requireStates(t, call, map[uuid.UUID][2]service.AssertionState{
			current.ID:  {currentBefore, currentAfter},
			proposal.ID: {proposalBefore, proposalAfter},
		})
	})

	t.Run("a partner_of superseding the current partner", func(t *testing.T) {
		// spec: MCP-040.lands-accepted, MCP-027.kinds
		t.Parallel()
		f := f.own(t)
		c := f.seed(t)
		old := f.assertFact(t, c, `"predicate":"partner_of","object_contact_id":"`+f.seed(t).String()+`"`)
		require.Equal(t, repository.AssertionStatusAccepted, old.Status)
		before := stored(t, old.ID)
		got := f.assertFact(t, c, `"predicate":"partner_of","object_contact_id":"`+f.seed(t).String()+`"`)
		assert.Equal(t, repository.AssertionStatusAccepted, got.Status)

		call := f.lastCall(t)
		require.Equal(t, "assert_fact", call.Tool)
		after := stored(t, old.ID)
		assert.Equal(t, repository.AssertionStatusSuperseded, after.Status)
		requireStates(t, call, map[uuid.UUID][2]service.AssertionState{old.ID: {before, after}})
	})

	t.Run("a corroboration that changes nothing records no row", func(t *testing.T) {
		// spec: MCP-027.kinds
		t.Parallel()
		f := f.own(t)
		c := f.seed(t)
		first := f.assertFact(t, c, `"predicate":"job_title","value":"Engineer"`)
		again := f.assertFact(t, c, `"predicate":"job_title","value":"Engineer"`)
		require.Equal(t, first.ID, again.ID, "the second write corroborates the first")

		call := f.lastCall(t)
		require.Equal(t, "assert_fact", call.Tool)
		assert.Equal(t, "ok", call.Outcome)
		assert.Empty(t, call.Changes)
	})
}

// stateJSON is an assertion state as JSON, so states compare by value
// whatever their times' locations.
func stateJSON(t *testing.T, s service.AssertionState) string {
	t.Helper()
	b, err := json.Marshal(s)
	require.NoError(t, err)
	return string(b)
}
