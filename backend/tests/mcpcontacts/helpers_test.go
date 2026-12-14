//go:build integration_testdb

package mcpcontacts

import (
	"context"
	"encoding/json"
	"testing"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/mcpagent"
	"personal-crm/backend/internal/mcpcontacts"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// fixture serves ContactTools and AgentTools on a synthetic harness opened on
// the test's own database clone, with an agent that may read, write and read
// the call log.
type fixture struct {
	ctx        context.Context
	h          *synthetic.Harness
	srv        *mcptest.Server
	methods    *service.ContactMethodService
	households *service.HouseholdService
	agent      *mcptest.Agent
	session    *sdkmcp.ClientSession
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	h := synthetic.NewHarnessForNamespace(t, ctx, "c"+uuid.NewString()[:8], factory.DefaultSeed)
	f := &fixture{
		ctx:        ctx,
		h:          h,
		methods:    mcptest.ContactMethodService(t, h),
		households: service.NewHouseholdService(h.Database(), h.ContactService(), accelerated.GetCurrentTime),
	}
	tools := mcpcontacts.ContactTools(mcpcontacts.ContactToolDeps{
		Contacts: h.ContactService(), Methods: f.methods, Households: f.households,
	})
	tools = append(tools, mcpagent.AgentTools(repository.NewMCPRepository(h.Database()))...)
	f.srv = mcptest.New(t, h, tools)
	f.agent = f.srv.Agent(t, "crm:read", "crm:write", "calls:read")
	f.session = f.agent.Session(t)
	return f
}

// seed stores a contact built by the harness's generator.
func (f *fixture) seed(t *testing.T, opts ...factory.ContactOption) *repository.Contact {
	t.Helper()
	c, err := f.h.SeedContact(f.ctx, f.h.Generator().Contact(opts...))
	require.NoError(t, err)
	return c
}

// stored reads a contact as the GUI reads it, methods included.
func (f *fixture) stored(t *testing.T, id uuid.UUID) *repository.Contact {
	t.Helper()
	c, err := f.h.ContactService().GetContact(f.ctx, id)
	require.NoError(t, err)
	return c
}

// call calls a tool with raw JSON arguments. It fails the test on a JSON-RPC
// error and returns the result's text and whether it is a tool error.
func (f *fixture) call(t *testing.T, name, args string) (string, bool) {
	t.Helper()
	res, err := f.session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: json.RawMessage(args)})
	require.NoError(t, err)
	require.Len(t, res.Content, 1)
	text, ok := res.Content[0].(*sdkmcp.TextContent)
	require.True(t, ok)
	return text.Text, res.IsError
}

// ok calls a tool, requires a result that is not an error and decodes it into
// out.
func (f *fixture) ok(t *testing.T, name, args string, out any) {
	t.Helper()
	text, isError := f.call(t, name, args)
	require.False(t, isError, text)
	require.NoError(t, json.Unmarshal([]byte(text), out))
}

// refused calls a tool and requires a tool error, whose text it returns.
func (f *fixture) refused(t *testing.T, name, args string) string {
	t.Helper()
	text, isError := f.call(t, name, args)
	require.True(t, isError, text)
	return text
}

// malformed calls a tool and requires that the input failed its schema: a
// JSON-RPC invalid-params error, and the call recorded malformed.
func (f *fixture) malformed(t *testing.T, name, args string) {
	t.Helper()
	_, err := f.session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: json.RawMessage(args)})
	var rpcErr *jsonrpc.Error
	require.ErrorAs(t, err, &rpcErr)
	require.EqualValues(t, jsonrpc.CodeInvalidParams, rpcErr.Code)
	call := f.lastCall(t)
	require.Equal(t, name, call.Tool)
	require.Equal(t, "malformed", call.Outcome)
}

// gotCall is get_call's result as the agent receives it.
type gotCall struct {
	ID         uuid.UUID   `json:"id"`
	Tool       string      `json:"tool"`
	Outcome    string      `json:"outcome"`
	ErrorCode  string      `json:"error_code"`
	Changes    []gotChange `json:"changes"`
	Operations []gotCall   `json:"operations"`
}

// gotChange is one change row of get_call's result, its values decoded.
type gotChange struct {
	Entity   string    `json:"entity"`
	EntityID uuid.UUID `json:"entity_id"`
	Field    string    `json:"field"`
	Previous any       `json:"previous"`
	Current  any       `json:"current"`
}

// lastCall reads the agent's newest call whole, through list_calls and
// get_call.
func (f *fixture) lastCall(t *testing.T) gotCall {
	t.Helper()
	var page struct {
		Items []struct {
			ID uuid.UUID `json:"id"`
		} `json:"items"`
	}
	f.ok(t, "list_calls", `{"intent":"audit","limit":1,"agent_id":"`+f.agent.ID.String()+`"}`, &page)
	require.Len(t, page.Items, 1)
	var got gotCall
	f.ok(t, "get_call", `{"intent":"audit","call_id":"`+page.Items[0].ID.String()+`"}`, &got)
	return got
}

// requestID returns a request id no other call of the test uses.
func requestID() string { return uuid.NewString() }

// jsonString quotes s as a JSON string.
func jsonString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// marker returns a word no other contact's name or method holds, so a search
// for it finds only the contacts a test gives it.
func marker() string { return "mk" + uuid.NewString()[:8] }
