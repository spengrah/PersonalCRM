//go:build integration_testdb

package mcpknowledge

import (
	"encoding/json"
	"sync"
	"testing"

	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReviewProposal observes review_proposal accepting a proposal only when
// the acceptance names the set of current assertions it would replace and
// that set still holds, rejecting one, and running concurrent identical
// acceptances once.
func TestReviewProposal(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// overCurrent stores a current job title and a proposed one over it.
	overCurrent := func(t *testing.T) (contact, current, proposal uuid.UUID) {
		t.Helper()
		contact = f.seed(t)
		current = f.assertFact(t, contact, `"predicate":"job_title","value":"Engineer"`).ID
		proposal = f.propose(t, text(contact, "job_title", "Manager", userLocator())).ID
		return contact, current, proposal
	}

	t.Run("accept", func(t *testing.T) {
		// spec: MCP-020.accept-or-reject, MCP-020.accept-checks-seen-current
		t.Parallel()
		c, current, proposal := overCurrent(t)
		shown := f.proposalAbout(t, c, proposal)

		var got asserted
		f.ok(t, "review_proposal", reviewArgs(proposal, `"accept":true,`+replaces(ids(shown.Replaces)...)), &got)
		assert.Equal(t, asserted{ID: proposal, Status: repository.AssertionStatusAccepted}, got)
		assert.Equal(t, repository.AssertionStatusSuperseded, f.status(t, current))
		assert.Equal(t, "Manager", byID(t, f.facts(t, c, `"limit":25`).Items, proposal).textValue(t))
	})

	t.Run("accept a multi-valued proposal naming the empty set", func(t *testing.T) {
		// spec: MCP-020.accept-or-reject, MCP-020.accept-checks-seen-current
		t.Parallel()
		c := f.seed(t)
		f.assertFact(t, c, `"predicate":"preference","value":"tea"`)
		proposal := f.propose(t, text(c, "preference", "coffee", userLocator())).ID

		var got asserted
		f.ok(t, "review_proposal", reviewArgs(proposal, `"accept":true,`+replaces()), &got)
		assert.Equal(t, repository.AssertionStatusAccepted, got.Status)
		assert.Equal(t, repository.AssertionStatusAccepted, f.status(t, proposal))
	})

	t.Run("an acceptance that omits the set is refused and changes nothing", func(t *testing.T) {
		// spec: MCP-020.accept-checks-seen-current
		t.Parallel()
		_, current, proposal := overCurrent(t)

		message := f.refused(t, "review_proposal", reviewArgs(proposal, `"accept":true`))
		assert.Contains(t, message, "replaces")
		assert.Equal(t, repository.AssertionStatusProposed, f.status(t, proposal))
		assert.Equal(t, repository.AssertionStatusAccepted, f.status(t, current))
	})

	t.Run("an acceptance naming the empty set where one assertion would be replaced is refused", func(t *testing.T) {
		// spec: MCP-020.accept-checks-seen-current
		t.Parallel()
		_, current, proposal := overCurrent(t)

		message := f.refused(t, "review_proposal", reviewArgs(proposal, `"accept":true,`+replaces()))
		assert.Contains(t, message, "list_proposals")
		assert.Equal(t, repository.AssertionStatusProposed, f.status(t, proposal))
		assert.Equal(t, repository.AssertionStatusAccepted, f.status(t, current))
	})

	t.Run("accept after the slot changed is refused", func(t *testing.T) {
		// spec: MCP-020.accept-checks-seen-current
		t.Parallel()
		c, _, proposal := overCurrent(t)
		shown := f.proposalAbout(t, c, proposal)
		require.Len(t, shown.Replaces, 1)
		arrived := f.assertFact(t, c, `"predicate":"job_title","value":"Director"`).ID

		message := f.refused(t, "review_proposal", reviewArgs(proposal, `"accept":true,`+replaces(ids(shown.Replaces)...)))
		assert.Contains(t, message, "list_proposals")
		assert.Equal(t, repository.AssertionStatusProposed, f.status(t, proposal))
		assert.Equal(t, repository.AssertionStatusAccepted, f.status(t, arrived))
		assert.Equal(t, []uuid.UUID{arrived}, ids(f.proposalAbout(t, c, proposal).Replaces), "a new list shows the new set")
	})

	t.Run("reject", func(t *testing.T) {
		// spec: MCP-020.accept-or-reject
		t.Parallel()
		_, current, proposal := overCurrent(t)

		var got asserted
		f.ok(t, "review_proposal", reviewArgs(proposal, `"accept":false`), &got)
		assert.Equal(t, asserted{ID: proposal, Status: repository.AssertionStatusRejected}, got)
		assert.Equal(t, repository.AssertionStatusRejected, f.status(t, proposal))
		assert.Equal(t, repository.AssertionStatusAccepted, f.status(t, current))
	})

	t.Run("two concurrent identical acceptances", func(t *testing.T) {
		// spec: MCP-029.concurrent-once, MCP-020.accept-or-reject
		t.Parallel()
		f := f.own(t)
		c, current, proposal := overCurrent(t)
		args := json.RawMessage(reviewArgs(proposal, `"accept":true,`+replaces(ids(f.proposalAbout(t, c, proposal).Replaces)...)))
		require.Equal(t, []uuid.UUID{current}, ids(f.proposalAbout(t, c, proposal).Replaces))

		sessions := []*sdkmcp.ClientSession{f.agent.Session(t), f.agent.Session(t)}
		results := make([]string, len(sessions))
		errs := make([]error, len(sessions))
		var wg sync.WaitGroup
		for i, s := range sessions {
			wg.Go(func() {
				res, err := s.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "review_proposal", Arguments: args})
				if errs[i] = err; err == nil && !res.IsError && len(res.Content) == 1 {
					if content, ok := res.Content[0].(*sdkmcp.TextContent); ok {
						results[i] = content.Text
					}
				}
			})
		}
		wg.Wait()
		for i := range sessions {
			require.NoError(t, errs[i])
		}
		require.NotEmpty(t, results[0], "the first acceptance reports success")
		assert.Equal(t, results[0], results[1], "both report the same success")
		assert.Equal(t, repository.AssertionStatusAccepted, f.status(t, proposal))

		var page struct {
			Items []struct {
				Outcome string `json:"outcome"`
			} `json:"items"`
		}
		f.ok(t, "list_calls", `{"intent":"audit","limit":25,"agent_id":"`+f.agent.ID.String()+`","tool":"review_proposal"}`, &page)
		var outcomes []string
		for _, item := range page.Items {
			outcomes = append(outcomes, item.Outcome)
		}
		assert.ElementsMatch(t, []string{"ok", "replayed"}, outcomes, "the acceptance ran once")
	})

	t.Run("review of an assertion that is not proposed", func(t *testing.T) {
		// spec: MCP-020.accept-or-reject
		t.Parallel()
		accepted := f.assertFact(t, f.seed(t), `"predicate":"job_title","value":"Engineer"`).ID

		for _, fields := range []string{`"accept":true,` + replaces(), `"accept":false`} {
			message := f.refused(t, "review_proposal", reviewArgs(accepted, fields))
			assert.Contains(t, message, "list_proposals")
			assert.Equal(t, repository.AssertionStatusAccepted, f.status(t, accepted))
		}
	})
}
