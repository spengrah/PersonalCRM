//go:build integration_testdb

package mcpagent

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpagent"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// newServer serves AgentTools and extra on a synthetic harness opened on
// the test's own database clone.
func newServer(t *testing.T, extra ...mcp.Tool) (*synthetic.Harness, *mcptest.Server) {
	t.Helper()
	h := synthetic.NewHarnessForNamespace(t, t.Context(), "a"+uuid.NewString()[:8], factory.DefaultSeed)
	tools := mcpagent.AgentTools(repository.NewMCPRepository(h.Database()))
	return h, mcptest.New(t, h, append(tools, extra...))
}

type overwriteInput struct {
	mcp.WriteCall
	ContactID uuid.UUID `json:"contact_id"`
	Previous  string    `json:"previous"`
	Current   string    `json:"current"`
}

type overwriteOutput struct {
	Current string `json:"current"`
}

// overwriteTool is a crm:write tool that records a change of a contact's
// full name from previous to current, returns current and writes nothing
// else, so a batch is served and calls carry results and change rows.
func overwriteTool() mcp.Tool {
	return mcp.Write("overwrite", "Record an overwrite.", mcp.RequiresPermission(mcp.PermissionCRMWrite), true,
		func(_ context.Context, env mcp.WriteEnv, in overwriteInput) (overwriteOutput, error) {
			env.Record(mcp.Change{
				Entity: mcp.EntityContact, EntityID: in.ContactID, Field: mcp.FieldContactFullName,
				Previous: in.Previous, Current: in.Current,
			})
			return overwriteOutput{Current: in.Current}, nil
		})
}

// callTool calls a tool through the session with raw JSON arguments and
// requires a result that is not an error.
func callTool(t *testing.T, s *sdkmcp.ClientSession, name, args string) string {
	t.Helper()
	res, err := s.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: json.RawMessage(args)})
	require.NoError(t, err)
	text := resultText(t, res)
	require.False(t, res.IsError, text)
	return text
}

// resultText returns a tool result's one text content.
func resultText(t *testing.T, res *sdkmcp.CallToolResult) string {
	t.Helper()
	require.Len(t, res.Content, 1)
	text, ok := res.Content[0].(*sdkmcp.TextContent)
	require.True(t, ok)
	return text.Text
}

// listedCall is one item of list_calls as the agent receives it.
type listedCall struct {
	ID        uuid.UUID `json:"id"`
	AgentID   uuid.UUID `json:"agent_id"`
	Tool      mcp.Text  `json:"tool"`
	Intent    *mcp.Text `json:"intent"`
	RequestID *mcp.Text `json:"request_id"`
	Arguments *mcp.Text `json:"arguments"`
	Result    *mcp.Text `json:"result"`
	Outcome   string    `json:"outcome"`
	CreatedAt time.Time `json:"created_at"`
}

// listCalls calls list_calls with args and decodes its page.
func listCalls(t *testing.T, s *sdkmcp.ClientSession, args string) mcp.Page[listedCall] {
	t.Helper()
	var page mcp.Page[listedCall]
	require.NoError(t, json.Unmarshal([]byte(callTool(t, s, "list_calls", args)), &page))
	return page
}

// gotCall is get_call's result as the agent receives it.
type gotCall struct {
	ID         uuid.UUID       `json:"id"`
	Tool       string          `json:"tool"`
	Intent     *string         `json:"intent"`
	RequestID  *string         `json:"request_id"`
	Arguments  json.RawMessage `json:"arguments"`
	Result     json.RawMessage `json:"result"`
	Outcome    string          `json:"outcome"`
	Changes    []gotChange     `json:"changes"`
	Operations []gotCall       `json:"operations"`
}

// gotChange is one change row of get_call's result.
type gotChange struct {
	Entity   string          `json:"entity"`
	EntityID uuid.UUID       `json:"entity_id"`
	Field    string          `json:"field"`
	Previous json.RawMessage `json:"previous"`
	Current  json.RawMessage `json:"current"`
}

// getCall calls get_call for id and decodes its result.
func getCall(t *testing.T, s *sdkmcp.ClientSession, id uuid.UUID) gotCall {
	t.Helper()
	var got gotCall
	require.NoError(t, json.Unmarshal([]byte(callTool(t, s, "get_call", `{"intent":"audit","call_id":"`+id.String()+`"}`)), &got))
	return got
}
