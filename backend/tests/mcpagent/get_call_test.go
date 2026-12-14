//go:build integration_testdb

package mcpagent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGetCall observes get_call returning one call whole: its tool, intent,
// request id, arguments, result and change rows, and a batch's operations
// with theirs.
func TestGetCall(t *testing.T) {
	t.Parallel()
	_, srv := newServer(t, overwriteTool())
	reader := srv.Agent(t, "calls:read").Session(t)
	contact := uuid.New()
	long := strings.Repeat("é", 2500)

	t.Run("a change row's previous value over 2,000 characters", func(t *testing.T) {
		// spec: MCP-030.get-whole
		// The change row read whole is also MCP-027's readable-whole, which
		// stays proposed in spec/mcp.yaml, so it carries no spec marker.
		agent := srv.Agent(t, "crm:read", "crm:write")
		callTool(t, agent.Session(t), "overwrite", `{"intent":"rename","request_id":"ow-1","contact_id":"`+contact.String()+`","previous":"`+long+`","current":"Short"}`)
		page := listCalls(t, reader, `{"intent":"audit","agent_id":"`+agent.ID.String()+`"}`)
		require.Len(t, page.Items, 1)

		got := getCall(t, reader, page.Items[0].ID)
		assert.Equal(t, "overwrite", got.Tool)
		require.NotNil(t, got.Intent)
		assert.Equal(t, "rename", *got.Intent)
		require.NotNil(t, got.RequestID)
		assert.Equal(t, "ow-1", *got.RequestID)
		assert.JSONEq(t, `{"intent":"rename","request_id":"ow-1","contact_id":"`+contact.String()+`","previous":"`+long+`","current":"Short"}`, string(got.Arguments))
		assert.JSONEq(t, `{"current":"Short"}`, string(got.Result))
		assert.Equal(t, []gotChange{{
			Entity: "contact", EntityID: contact, Field: "full_name",
			Previous: json.RawMessage(`"` + long + `"`), Current: json.RawMessage(`"Short"`),
		}}, normalized(t, got.Changes))
	})

	t.Run("a number in a call's arguments beyond float64's precision, returned as sent", func(t *testing.T) {
		// spec: MCP-030.get-whole
		agent := srv.Agent(t, "calls:read")
		_, err := agent.Session(t).CallTool(t.Context(), &sdkmcp.CallToolParams{
			Name: "get_call", Arguments: json.RawMessage(`{"intent":"read a call","call_id":9007199254740993}`),
		})
		require.Error(t, err, "call_id must be a string")
		page := listCalls(t, reader, `{"intent":"audit","agent_id":"`+agent.ID.String()+`"}`)
		require.Len(t, page.Items, 1)

		got := getCall(t, reader, page.Items[0].ID)
		assert.Equal(t, "malformed", got.Outcome)
		var args map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(got.Arguments, &args))
		assert.Equal(t, "9007199254740993", string(args["call_id"]), "compared as JSON text, never decoded to float64")
	})

	t.Run("a batch, with its operations", func(t *testing.T) {
		// spec: MCP-030.get-whole, MCP-028.batch-children
		agent := srv.Agent(t, "crm:read", "crm:write")
		callTool(t, agent.Session(t), "batch", `{"intent":"rename two","request_id":"b-1","operations":[`+
			`{"tool":"overwrite","arguments":{"contact_id":"`+contact.String()+`","previous":"A","current":"B"}},`+
			`{"tool":"overwrite","arguments":{"contact_id":"`+contact.String()+`","previous":"B","current":"C"}}]}`)
		page := listCalls(t, reader, `{"intent":"audit","agent_id":"`+agent.ID.String()+`"}`)
		require.Len(t, page.Items, 1, "list_calls returns the batch, not its operations")

		got := getCall(t, reader, page.Items[0].ID)
		assert.Equal(t, "batch", got.Tool)
		assert.JSONEq(t, `{"results":[{"current":"B"},{"current":"C"}]}`, string(got.Result))
		assert.Empty(t, got.Changes)
		require.Len(t, got.Operations, 2)
		for i, step := range [][2]string{{"A", "B"}, {"B", "C"}} {
			op := got.Operations[i]
			assert.Equal(t, "overwrite", op.Tool)
			assert.Equal(t, "ok", op.Outcome)
			require.NotNil(t, op.Intent)
			assert.Equal(t, "rename two", *op.Intent, "an operation carries its batch's intent")
			require.NotNil(t, op.RequestID)
			assert.Equal(t, "b-1", *op.RequestID, "an operation carries its batch's request_id")
			assert.JSONEq(t, `{"contact_id":"`+contact.String()+`","previous":"`+step[0]+`","current":"`+step[1]+`"}`, string(op.Arguments))
			assert.JSONEq(t, `{"current":"`+step[1]+`"}`, string(op.Result))
			assert.Equal(t, []gotChange{{
				Entity: "contact", EntityID: contact, Field: "full_name",
				Previous: json.RawMessage(`"` + step[0] + `"`), Current: json.RawMessage(`"` + step[1] + `"`),
			}}, normalized(t, op.Changes))
		}
	})
}

// normalized re-encodes each change's values compactly, so they compare as
// JSON values.
func normalized(t *testing.T, changes []gotChange) []gotChange {
	t.Helper()
	compact := func(raw json.RawMessage) json.RawMessage {
		var v any
		require.NoError(t, json.Unmarshal(raw, &v))
		out, err := json.Marshal(v)
		require.NoError(t, err)
		return out
	}
	out := make([]gotChange, len(changes))
	for i, c := range changes {
		c.Previous, c.Current = compact(c.Previous), compact(c.Current)
		out[i] = c
	}
	return out
}
