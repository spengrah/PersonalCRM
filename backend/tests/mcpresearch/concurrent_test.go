//go:build integration_testdb

package mcpresearch

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConcurrentSubmissionsCreateOneContact observes two submissions with
// different request ids about one new person, sent at once, creating one
// contact, the later resolving against it: both answer received, and the one
// contact holds both notes. Several people are submitted, so an overlap that
// the research lock does not serialize shows on at least one of them.
func TestConcurrentSubmissionsCreateOneContact(t *testing.T) {
	// spec: MCP-026.one-contact
	t.Parallel()
	f := newFixture(t)
	const people = 8

	type sent struct {
		email   string
		answers [2]string
		errs    [2]error
	}
	submissions := make([]*sent, people)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range submissions {
		name, email := newName(), newEmail()
		s := &sent{email: email}
		submissions[i] = s
		for j := range 2 {
			arguments := args(uuid.NewString(), personWithEmail(name, email)+`,"note":"source `+string(rune('A'+j))+`"`)
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				res, err := f.researcher.CallTool(context.WithoutCancel(t.Context()), &sdkmcp.CallToolParams{Name: "submit_research", Arguments: json.RawMessage(arguments)})
				if err == nil {
					s.answers[j] = res.Content[0].(*sdkmcp.TextContent).Text
				}
				s.errs[j] = err
			}()
		}
	}
	close(start)
	wg.Wait()

	for _, s := range submissions {
		for j := range 2 {
			require.NoError(t, s.errs[j])
			assert.Equal(t, receivedResult, s.answers[j])
		}
		holders := f.holders(t, repository.ContactMethodEmail, s.email)
		require.Len(t, holders, 1, "one contact is created for the person")
		assert.Len(t, f.methods(t, holders[0]), 1, "the later submission added no second method")
		assert.Len(t, f.notes(t, holders[0]), 2, "the later submission resolved against the created contact")
	}
}
