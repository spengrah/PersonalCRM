//go:build integration_testdb

package mcpserver

import (
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBatchRefusesSendFeedback observes, over the assembled registry, a batch
// whose operation at index 1 is send_feedback, after a contact update at
// index 0: the whole batch is denied with the operation's index, the contact
// keeps its name, and the batch's one call row has no child rows (ruling R1).
func TestBatchRefusesSendFeedback(t *testing.T) {
	// spec: MCP-035.no-reads-no-nesting, MCP-035.checked-before-running
	t.Parallel()
	f := newFixture(t)
	a := f.agent(t, "crm:read", "crm:write")
	contact := f.seed(t)

	operations := `[` +
		`{"tool":"update_contact","arguments":{"contact_id":"` + contact.ID.String() + `","full_name":"Renamed Person"}},` +
		`{"tool":"send_feedback","arguments":{"text":"update_contact needs a nickname field"}}]`
	_, err := callTool(t, f.session(t, a.token), "batch",
		`{"intent":"rename and report","request_id":"`+uuid.NewString()+`","operations":`+operations+`}`)
	rpcErr := rpcError(t, err)
	assert.Equal(t, int64(jsonrpc.CodeInvalidParams), rpcErr.Code)
	assert.Contains(t, rpcErr.Message, "operations[1]")

	assert.Equal(t, contact.FullName, f.fullName(t, contact.ID), "the update at index 0 did not run")
	row := f.onlyCall(t, a)
	assert.Equal(t, "batch", row.Tool)
	assert.Equal(t, "denied", row.Outcome)
	detail, err := f.repo.GetCall(t.Context(), row.ID)
	require.NoError(t, err)
	assert.Empty(t, detail.Children)
}

// TestBatchRefusesMarkAllCardsSent observes that mark_all_cards_sent is
// standalone and cannot run inside batch.
func TestBatchRefusesMarkAllCardsSent(t *testing.T) {
	// spec: MCP-035.no-reads-no-nesting, MCP-035.checked-before-running, MCP-051.standalone
	t.Parallel()
	f := newFixture(t)
	a := f.agent(t, "crm:read", "crm:write")
	contact := f.seed(t)

	operations := `[` +
		`{"tool":"update_contact","arguments":{"contact_id":"` + contact.ID.String() + `","full_name":"Renamed Person"}},` +
		`{"tool":"mark_all_cards_sent","arguments":{}}]`
	_, err := callTool(t, f.session(t, a.token), "batch",
		`{"intent":"rename and bulk mark","request_id":"`+uuid.NewString()+`","operations":`+operations+`}`)
	rpcErr := rpcError(t, err)
	assert.Equal(t, int64(jsonrpc.CodeInvalidParams), rpcErr.Code)
	assert.Contains(t, rpcErr.Message, "operations[1]")
	assert.NotContains(t, rpcErr.Message, "You can batch mark_all_cards_sent")

	assert.Equal(t, contact.FullName, f.fullName(t, contact.ID), "the update at index 0 did not run")
	row := f.onlyCall(t, a)
	assert.Equal(t, "batch", row.Tool)
	assert.Equal(t, "denied", row.Outcome)
	detail, err := f.repo.GetCall(t.Context(), row.ID)
	require.NoError(t, err)
	assert.Empty(t, detail.Children)
}
