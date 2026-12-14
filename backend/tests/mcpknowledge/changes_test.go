//go:build integration_testdb

package mcpknowledge

import (
	"testing"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAssertionChanges observes each existing assertion assert_fact or
// review_proposal changed recorded as an assertion change row of the call,
// with its state before and after, read back through get_call.
func TestAssertionChanges(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// transition is a change row's entity and its status before and after.
	type transition struct {
		id            uuid.UUID
		before, after string
	}
	transitions := func(t *testing.T, call gotCall) []transition {
		t.Helper()
		var out []transition
		for _, c := range call.Changes {
			assert.Equal(t, string(mcp.EntityAssertion), c.Entity)
			assert.Equal(t, mcp.FieldAssertionState, c.Field)
			out = append(out, transition{c.EntityID, c.Previous.Status, c.Current.Status})
		}
		return out
	}

	t.Run("an assertion superseding another", func(t *testing.T) {
		// TODO: cite MCP-027.kinds, MCP-027.same-transaction in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		t.Parallel()
		f := f.own(t)
		c := f.seed(t)
		old := f.assertFact(t, c, `"predicate":"job_title","value":"Engineer"`)
		f.assertFact(t, c, `"predicate":"job_title","value":"Manager"`)

		call := f.lastCall(t)
		require.Equal(t, "assert_fact", call.Tool)
		assert.Equal(t, []transition{{old.ID, repository.AssertionStatusAccepted, repository.AssertionStatusSuperseded}}, transitions(t, call))
		require.Len(t, call.Changes, 1)
		change := call.Changes[0]
		assert.EqualValues(t, 80, change.Previous.Confidence)
		assert.Nil(t, change.Previous.ValidTo)
		assert.NotNil(t, change.Current.ValidTo, "the superseded assertion's validity is closed")
	})

	t.Run("an acceptance that supersedes", func(t *testing.T) {
		// TODO: cite MCP-027.kinds, MCP-027.same-transaction in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		t.Parallel()
		f := f.own(t)
		c := f.seed(t)
		current := f.assertFact(t, c, `"predicate":"job_title","value":"Engineer"`)
		proposal := f.propose(t, text(c, "job_title", "Manager", userLocator()))
		f.ok(t, "review_proposal", reviewArgs(proposal.ID, `"accept":true,`+replaces(current.ID)), &asserted{})

		call := f.lastCall(t)
		require.Equal(t, "review_proposal", call.Tool)
		assert.ElementsMatch(t, []transition{
			{current.ID, repository.AssertionStatusAccepted, repository.AssertionStatusSuperseded},
			{proposal.ID, repository.AssertionStatusProposed, repository.AssertionStatusAccepted},
		}, transitions(t, call))
	})

	t.Run("a rejection", func(t *testing.T) {
		// TODO: cite MCP-027.kinds in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		t.Parallel()
		f := f.own(t)
		proposal := f.propose(t, text(f.seed(t), "job_title", "Manager", userLocator()))
		f.ok(t, "review_proposal", reviewArgs(proposal.ID, `"accept":false`), &asserted{})

		call := f.lastCall(t)
		require.Equal(t, "review_proposal", call.Tool)
		assert.Equal(t, []transition{{proposal.ID, repository.AssertionStatusProposed, repository.AssertionStatusRejected}}, transitions(t, call))
	})

	t.Run("a corroboration that changes nothing records no row", func(t *testing.T) {
		// TODO: cite MCP-027.kinds in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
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
