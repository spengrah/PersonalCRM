//go:build integration_testdb

package mcpplatform

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// newHarness opens a synthetic harness on the test's own database clone.
func newHarness(t *testing.T) *synthetic.Harness {
	t.Helper()
	return synthetic.NewHarnessForNamespace(t, t.Context(), "p"+uuid.NewString()[:8], factory.DefaultSeed)
}

// generating serializes contact generation: parallel subtests share a
// harness, and its generator is not safe for concurrent use.
var generating sync.Mutex

// seedContact seeds a contact with no cadence.
func seedContact(t *testing.T, h *synthetic.Harness) uuid.UUID {
	t.Helper()
	generating.Lock()
	spec := h.Generator().Contact()
	generating.Unlock()
	c, err := h.SeedContact(t.Context(), spec)
	require.NoError(t, err)
	return c.ID
}

type echoInput struct {
	mcp.Call
	Text string `json:"text,omitempty"`
}

type echoOutput struct {
	Text string `json:"text"`
}

// readTool is a read tool requiring p that echoes its text.
func readTool(name string, policy mcp.Policy) mcp.Tool {
	return mcp.Read(name, "Echo text.", policy, func(_ context.Context, _ mcp.ReadEnv, in echoInput) (echoOutput, error) {
		return echoOutput{Text: in.Text}, nil
	})
}

type noteInput struct {
	mcp.WriteCall
	Text string `json:"text,omitempty"`
}

// writeTool is a write tool that writes nothing and echoes its text.
func writeTool(name string, policy mcp.Policy) mcp.Tool {
	return mcp.Write(name, "Echo text.", policy, false, func(_ context.Context, _ mcp.WriteEnv, in noteInput) (echoOutput, error) {
		return echoOutput{Text: in.Text}, nil
	})
}

type contactInput struct {
	mcp.WriteCall
	ContactID uuid.UUID `json:"contact_id"`
	FullName  string    `json:"full_name,omitempty"`
	Cadence   string    `json:"cadence,omitempty"`
	// Fail makes the handler return a ToolError after it wrote and recorded.
	Fail bool `json:"fail,omitempty"`
	// WantName makes the handler fail unless the contact's name is already
	// WantName when it runs.
	WantName string `json:"want_name,omitempty"`
}

type contactOutput struct {
	ContactID uuid.UUID `json:"contact_id"`
	FullName  string    `json:"full_name"`
	Cadence   *string   `json:"cadence"`
}

// contactTools counts its handler's runs.
type contactTools struct {
	runs atomic.Int32
	// gate, when set, is received from before the handler writes, after it
	// stores its transaction's backend pid in blocker.
	gate    chan struct{}
	blocker atomic.Int32
}

// update is a crm:write tool that sets a contact's full name and cadence in
// the call's transaction and records each change with the value it
// replaced.
func (c *contactTools) update(name string) mcp.Tool {
	return mcp.Write(name, "Update a contact.", mcp.RequiresPermission(mcp.PermissionCRMWrite), true,
		func(ctx context.Context, env mcp.WriteEnv, in contactInput) (contactOutput, error) {
			c.runs.Add(1)
			q := db.New(env.Tx)
			if c.gate != nil {
				pid, err := q.TestBackendPID(ctx)
				if err != nil {
					return contactOutput{}, err
				}
				c.blocker.Store(pid)
				<-c.gate
			}
			contact, err := q.GetContact(ctx, in.ContactID)
			if errors.Is(err, pgx.ErrNoRows) {
				return contactOutput{}, &mcp.ToolError{Code: "not_found", Message: "No contact has that contact_id."}
			}
			if err != nil {
				return contactOutput{}, err
			}
			if in.WantName != "" && contact.FullName != in.WantName {
				return contactOutput{}, &mcp.ToolError{Code: "unexpected_name", Message: "The contact's name is " + contact.FullName + "."}
			}
			update := db.UpdateContactParams{ID: contact.ID, FullName: contact.FullName, Cadence: contact.Cadence, ProfilePhoto: contact.ProfilePhoto}
			if in.FullName != "" {
				update.FullName = in.FullName
				env.Record(mcp.Change{Entity: mcp.EntityContact, EntityID: contact.ID, Field: mcp.FieldContactFullName, Previous: contact.FullName, Current: in.FullName})
			}
			if in.Cadence != "" {
				update.Cadence = &in.Cadence
				env.Record(mcp.Change{Entity: mcp.EntityContact, EntityID: contact.ID, Field: mcp.FieldContactCadence, Previous: contact.Cadence, Current: in.Cadence})
			}
			updated, err := q.UpdateContact(ctx, update)
			if err != nil {
				return contactOutput{}, err
			}
			out := contactOutput{ContactID: updated.ID, FullName: updated.FullName, Cadence: updated.Cadence}
			if in.Fail {
				return out, &mcp.ToolError{Code: "asked_to_fail", Message: "Failed as asked."}
			}
			return out, nil
		})
}

// contactName reads a contact's full name and cadence outside any call.
func contactName(t *testing.T, h *synthetic.Harness, id uuid.UUID) (string, *string) {
	t.Helper()
	contact, err := h.Database().Queries.GetContact(t.Context(), id)
	require.NoError(t, err)
	return contact.FullName, contact.Cadence
}

// changeRows returns every change row of the agent's calls and their batch
// children.
func changeRows(t *testing.T, srv *mcptest.Server, agent *mcptest.Agent) []repository.MCPChange {
	t.Helper()
	var out []repository.MCPChange
	var collect func(repository.MCPCallDetail)
	collect = func(d repository.MCPCallDetail) {
		out = append(out, d.Changes...)
		for _, child := range d.Children {
			collect(child)
		}
	}
	for _, row := range calls(t, srv, agent) {
		detail, err := srv.Calls().GetCall(t.Context(), row.ID)
		require.NoError(t, err)
		collect(detail)
	}
	return out
}

// callTool calls a tool through the session with raw JSON arguments.
func callTool(t *testing.T, s *sdkmcp.ClientSession, name, args string) (*sdkmcp.CallToolResult, error) {
	t.Helper()
	return s.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: json.RawMessage(args)})
}

// rpcError returns the JSON-RPC error err carries.
func rpcError(t *testing.T, err error) *jsonrpc.Error {
	t.Helper()
	var rpcErr *jsonrpc.Error
	require.ErrorAs(t, err, &rpcErr)
	return rpcErr
}

// resultText returns a tool result's one text content.
func resultText(t *testing.T, res *sdkmcp.CallToolResult) string {
	t.Helper()
	require.Len(t, res.Content, 1)
	text, ok := res.Content[0].(*sdkmcp.TextContent)
	require.True(t, ok)
	return text.Text
}

// calls returns the agent's top-level call rows, newest first.
func calls(t *testing.T, srv *mcptest.Server, agent *mcptest.Agent) []repository.MCPCall {
	t.Helper()
	rows, err := srv.Calls().ListCalls(t.Context(), repository.MCPCallFilter{AgentID: &agent.ID, Limit: 200})
	require.NoError(t, err)
	return rows
}

// onlyCall returns the agent's one top-level call row.
func onlyCall(t *testing.T, srv *mcptest.Server, agent *mcptest.Agent) repository.MCPCall {
	t.Helper()
	rows := calls(t, srv, agent)
	require.Len(t, rows, 1)
	return rows[0]
}

// toolNames lists the tools the session lists.
func toolNames(t *testing.T, s *sdkmcp.ClientSession) []string {
	t.Helper()
	res, err := s.ListTools(t.Context(), nil)
	require.NoError(t, err)
	names := make([]string, 0, len(res.Tools))
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return names
}

// post sends body to url as a JSON-RPC request over streamable HTTP, with
// header beside the content headers. The caller closes the response's body.
func post(t *testing.T, url, body string, header http.Header) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
	require.NoError(t, err)
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

// rpcAnswer is a JSON-RPC response to a tools/call.
type rpcAnswer struct {
	Result *sdkmcp.CallToolResult `json:"result"`
	Error  *jsonrpc.Error         `json:"error"`
}

// readAnswer decodes and closes a JSON-RPC response.
func readAnswer(t *testing.T, resp *http.Response) rpcAnswer {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	var answer rpcAnswer
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&answer))
	return answer
}

// postCall sends a tools/call of tool with args, byte for byte, as the
// agent, and returns its result. The SDK client compacts arguments before
// sending them, so a test of their spacing sends them here.
func postCall(t *testing.T, agent *mcptest.Agent, tool, args string) *sdkmcp.CallToolResult {
	t.Helper()
	answer := readAnswer(t, agent.Post(t, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":`+args+`}}`)))
	require.Nil(t, answer.Error)
	require.NotNil(t, answer.Result)
	return answer.Result
}
