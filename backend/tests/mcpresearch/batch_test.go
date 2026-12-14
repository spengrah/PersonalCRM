//go:build integration_testdb

package mcpresearch

import (
	"encoding/json"
	"testing"

	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResearchAgent observes an agent holding only research:submit listing
// submit_research, batch and send_feedback and nothing else; its batch of
// submissions answering each operation as the submission alone would be
// answered; and its batch naming a crm:write tool denied.
func TestResearchAgent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("lists only its tools", func(t *testing.T) {
		// spec: MCP-004.research-alone
		t.Parallel()
		g := f.own(t)
		tools, err := g.researcher.ListTools(t.Context(), nil)
		require.NoError(t, err)
		var names []string
		for _, tool := range tools.Tools {
			names = append(names, tool.Name)
		}
		assert.ElementsMatch(t, []string{"submit_research", "batch", "send_feedback"}, names)
	})

	t.Run("a batch mixing a match, a creation and a dropped", func(t *testing.T) {
		// spec: MCP-035.research-per-operation, MCP-025.received-uniform
		t.Parallel()
		g := f.own(t)
		matchName, matchEmail := newName(), newEmail()
		matched := g.seed(t, matchName, method(repository.ContactMethodEmail, matchEmail))
		createEmail := newEmail()
		conflictEmail := newEmail()
		conflicting := g.seed(t, newName(), method(repository.ContactMethodEmail, conflictEmail))

		operation := func(person string) string {
			return `{"tool":"submit_research","arguments":{` + person + `,"note":"From a press release."}}`
		}
		operations := `"operations":[` +
			operation(personWithEmail(matchName, matchEmail)) + `,` +
			operation(personWithEmail(newName(), createEmail)) + `,` +
			operation(personWithEmail(newName(), conflictEmail)) + `]`
		text, isError := call(t, g.researcher, "batch", args(uuid.NewString(), operations))
		require.False(t, isError, text)
		var out struct {
			Results []json.RawMessage `json:"results"`
		}
		require.NoError(t, json.Unmarshal([]byte(text), &out))
		require.Len(t, out.Results, 3)
		assert.Equal(t, receivedResult, string(out.Results[0]), "the match")
		assert.Equal(t, receivedResult, string(out.Results[1]), "the creation")
		assert.Equal(t, droppedResult, string(out.Results[2]), "the ambiguity")

		assert.Len(t, g.notes(t, matched), 1, "the match is applied")
		assert.Len(t, g.holders(t, repository.ContactMethodEmail, createEmail), 1, "the creation is applied")
		assert.Empty(t, g.notes(t, conflicting), "the dropped operation applies nothing")
	})

	t.Run("a batch naming a crm:write tool", func(t *testing.T) {
		// spec: MCP-004.research-alone, MCP-035.same-rules-as-single
		t.Parallel()
		g := f.own(t)
		email := newEmail()
		operations := `"operations":[` +
			`{"tool":"submit_research","arguments":{` + personWithEmail(newName(), email) + `}},` +
			`{"tool":"create_contact","arguments":{"full_name":"Someone"}}]`
		message := g.rejected(t, "batch", args(uuid.NewString(), operations))
		assert.Contains(t, message, "operations[1]")
		assert.Equal(t, "denied", g.lastCall(t).Outcome)
		assert.Empty(t, g.holders(t, repository.ContactMethodEmail, email), "nothing ran")
	})
}
