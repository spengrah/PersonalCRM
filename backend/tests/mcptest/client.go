package mcptest

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// Client calls tools as one agent, through a go-sdk client session. LastCall
// and Malformed read the call log through list_calls and get_call, so they
// need an agent holding calls:read on a server serving the agent tools.
type Client struct {
	AgentID uuid.UUID
	session *sdkmcp.ClientSession
}

// Client returns a Client acting as the agent.
func (a *Agent) Client(t *testing.T) *Client {
	t.Helper()
	return &Client{AgentID: a.ID, session: a.Session(t)}
}

// Do calls a tool with raw JSON arguments and returns what the server
// answered. It checks nothing, so a goroutine other than the test's may call
// it; the test checks the answer with Result.
func (c *Client) Do(ctx context.Context, name, args string) (*sdkmcp.CallToolResult, error) {
	return c.session.CallTool(ctx, &sdkmcp.CallToolParams{Name: name, Arguments: json.RawMessage(args)})
}

// Result requires a call's answer to be a tool result holding one text, and
// returns the text and whether it is a tool error.
func Result(t *testing.T, res *sdkmcp.CallToolResult, err error) (string, bool) {
	t.Helper()
	require.NoError(t, err)
	require.Len(t, res.Content, 1)
	text, ok := res.Content[0].(*sdkmcp.TextContent)
	require.True(t, ok)
	return text.Text, res.IsError
}

// Call calls a tool with raw JSON arguments. It fails the test on a JSON-RPC
// error and returns the result's text and whether it is a tool error.
func (c *Client) Call(t *testing.T, name, args string) (string, bool) {
	t.Helper()
	res, err := c.Do(t.Context(), name, args)
	return Result(t, res, err)
}

// OK calls a tool, requires a result that is not an error, and decodes it
// into out.
func (c *Client) OK(t *testing.T, name, args string, out any) {
	t.Helper()
	text, isError := c.Call(t, name, args)
	require.False(t, isError, text)
	require.NoError(t, json.Unmarshal([]byte(text), out))
}

// Refused calls a tool and requires a tool error, whose text it returns.
func (c *Client) Refused(t *testing.T, name, args string) string {
	t.Helper()
	text, isError := c.Call(t, name, args)
	require.True(t, isError, text)
	return text
}

// Malformed calls a tool and requires that the input failed its schema: a
// JSON-RPC invalid-params error, and the call recorded malformed.
func (c *Client) Malformed(t *testing.T, name, args string) {
	t.Helper()
	_, err := c.Do(t.Context(), name, args)
	var rpcErr *jsonrpc.Error
	require.ErrorAs(t, err, &rpcErr)
	require.EqualValues(t, jsonrpc.CodeInvalidParams, rpcErr.Code)
	call := c.LastCall(t)
	require.Equal(t, name, call.Tool)
	require.Equal(t, "malformed", call.Outcome)
}

// Call is get_call's result as the agent receives it.
type Call struct {
	ID         uuid.UUID `json:"id"`
	Tool       string    `json:"tool"`
	Outcome    string    `json:"outcome"`
	ErrorCode  string    `json:"error_code"`
	Changes    []Change  `json:"changes"`
	Operations []Call    `json:"operations"`
}

// Change is one change row of get_call's result, its values decoded.
type Change struct {
	Entity   string    `json:"entity"`
	EntityID uuid.UUID `json:"entity_id"`
	Field    string    `json:"field"`
	Previous any       `json:"previous"`
	Current  any       `json:"current"`
}

// LastCall reads the agent's newest call whole, through list_calls and
// get_call.
func (c *Client) LastCall(t *testing.T) Call {
	t.Helper()
	var page struct {
		Items []struct {
			ID uuid.UUID `json:"id"`
		} `json:"items"`
	}
	c.OK(t, "list_calls", `{"intent":"audit","limit":1,"agent_id":"`+c.AgentID.String()+`"}`, &page)
	require.Len(t, page.Items, 1)
	var got Call
	c.OK(t, "get_call", `{"intent":"audit","call_id":"`+page.Items[0].ID.String()+`"}`, &got)
	return got
}

// JSONString quotes s as a JSON string.
func JSONString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}
