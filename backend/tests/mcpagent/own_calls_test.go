//go:build integration_testdb

package mcpagent

import (
	"encoding/json"
	"strings"
	"testing"

	"personal-crm/backend/internal/mcp"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestOwnCallsAccess observes MCP-030's tiered call-log access:
//   - crm:read without calls:read sees only its own calls in list_calls and
//     get_call (including change rows and batch children), refuses another
//     agent's agent_id in list_calls as a tool error, and answers another
//     agent's call_id in get_call with the same not_found error as a
//     nonexistent id;
//   - calls:read (alone or with crm:read) keeps full operator access across
//     all agents;
//   - empty-grant and research:submit agents neither list nor can call
//     list_calls or get_call, failing identically to a nonexistent tool.
func TestOwnCallsAccess(t *testing.T) {
	t.Parallel()
	_, srv := newServer(t, overwriteTool())
	contact := uuid.New()

	agentA := srv.Agent(t, "crm:read", "crm:write")
	agentB := srv.Agent(t, "crm:read", "crm:write")
	aClient := agentA.Client(t)
	bClient := agentB.Client(t)

	// Agent A makes a single overwrite and a batch write.
	aClient.OK(t, "overwrite", `{"intent":"rename A","request_id":"a-ow-1","contact_id":"`+contact.String()+`","previous":"OldA","current":"NewA"}`, &struct{}{})
	aClient.OK(t, "batch", `{"intent":"batch A","request_id":"a-b-1","operations":[`+
		`{"tool":"overwrite","arguments":{"contact_id":"`+contact.String()+`","previous":"NewA","current":"NewA2"}}]}`, &struct{}{})

	// Agent B makes its own overwrite.
	bClient.OK(t, "overwrite", `{"intent":"rename B","request_id":"b-ow-1","contact_id":"`+contact.String()+`","previous":"OldB","current":"NewB"}`, &struct{}{})

	// Locate B's call ID through an operator reader for cross-agent assertions.
	operator := srv.Agent(t, "calls:read").Client(t)
	bPage := listCalls(t, operator, `{"intent":"locate B","agent_id":"`+agentB.ID.String()+`"}`)
	require.Len(t, bPage.Items, 1)
	bCallID := bPage.Items[0].ID

	t.Run("crm:read without calls:read sees only its own calls", func(t *testing.T) {
		// spec: MCP-030.own-calls-with-crm-read
		// Omitting agent_id returns only A's calls, never B's.
		page := listCalls(t, aClient, `{"intent":"inspect own calls","limit":25}`)
		require.NotEmpty(t, page.Items)
		var ownWriteID, ownBatchID uuid.UUID
		for _, item := range page.Items {
			assert.Equal(t, agentA.ID, item.AgentID, "crm:read agent sees only its own calls")
			if item.Tool.Text == "overwrite" {
				ownWriteID = item.ID
			}
			if item.Tool.Text == "batch" {
				ownBatchID = item.ID
			}
		}
		require.NotEqual(t, uuid.Nil, ownWriteID)
		require.NotEqual(t, uuid.Nil, ownBatchID)

		// Passing its own agent_id works.
		selfPage := listCalls(t, aClient, `{"intent":"inspect own calls explicitly","agent_id":"`+agentA.ID.String()+`","limit":25}`)
		require.NotEmpty(t, selfPage.Items)
		for _, item := range selfPage.Items {
			assert.Equal(t, agentA.ID, item.AgentID)
		}

		// Passing another agent's agent_id is refused with an actionable tool error.
		errMsg := aClient.Refused(t, "list_calls", `{"intent":"snoop B","agent_id":"`+agentB.ID.String()+`"}`)
		assert.Contains(t, errMsg, "calls:read")

		// get_call on A's own write returns the call whole with change rows.
		gotWrite := getCall(t, aClient, ownWriteID)
		assert.Equal(t, "overwrite", gotWrite.Tool)
		assert.Equal(t, []gotChange{{
			Entity: "contact", EntityID: contact, Field: "full_name",
			Previous: json.RawMessage(`"OldA"`), Current: json.RawMessage(`"NewA"`),
		}}, normalized(t, gotWrite.Changes))

		// get_call on A's own batch returns child operations and their change rows.
		gotBatch := getCall(t, aClient, ownBatchID)
		assert.Equal(t, "batch", gotBatch.Tool)
		require.Len(t, gotBatch.Operations, 1)
		assert.Equal(t, "overwrite", gotBatch.Operations[0].Tool)
		assert.Equal(t, []gotChange{{
			Entity: "contact", EntityID: contact, Field: "full_name",
			Previous: json.RawMessage(`"NewA"`), Current: json.RawMessage(`"NewA2"`),
		}}, normalized(t, gotBatch.Operations[0].Changes))

		// get_call on B's call_id returns the exact same not_found error as a
		// nonexistent call_id (does not leak whether B's call exists).
		otherErr := aClient.Refused(t, "get_call", `{"intent":"snoop B call","call_id":"`+bCallID.String()+`"}`)
		missingErr := aClient.Refused(t, "get_call", `{"intent":"missing call","call_id":"`+uuid.NewString()+`"}`)
		assert.Equal(t, missingErr, otherErr)
	})

	t.Run("calls:read sees every agent's calls", func(t *testing.T) {
		// spec: MCP-030.all-agents-with-calls-read
		for _, grants := range [][]string{{"calls:read"}, {"crm:read", "calls:read"}} {
			reader := srv.Agent(t, grants...).Client(t)
			all := listCalls(t, reader, `{"intent":"audit all","limit":25}`)
			seen := map[uuid.UUID]bool{}
			for _, item := range all.Items {
				seen[item.AgentID] = true
			}
			assert.True(t, seen[agentA.ID], "grants %v see agent A", grants)
			assert.True(t, seen[agentB.ID], "grants %v see agent B", grants)

			gotB := getCall(t, reader, bCallID)
			assert.Equal(t, "overwrite", gotB.Tool)
			assert.Equal(t, []gotChange{{
				Entity: "contact", EntityID: contact, Field: "full_name",
				Previous: json.RawMessage(`"OldB"`), Current: json.RawMessage(`"NewB"`),
			}}, normalized(t, gotB.Changes))
		}
	})

	t.Run("agents without crm:read or calls:read are denied", func(t *testing.T) {
		// spec: MCP-030.neither-denied
		for _, tc := range []struct {
			name   string
			grants []string
		}{
			{"empty grants", nil},
			{"research:submit alone", []string{string(mcp.PermissionResearchSubmit)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				agent := srv.Agent(t, tc.grants...)
				session := agent.Session(t)

				listed, err := session.ListTools(t.Context(), nil)
				require.NoError(t, err)
				var names []string
				for _, tool := range listed.Tools {
					names = append(names, tool.Name)
				}
				assert.NotContains(t, names, "list_calls")
				assert.NotContains(t, names, "get_call")

				_, err = session.CallTool(t.Context(), &sdkmcp.CallToolParams{
					Name: "no_such_tool", Arguments: json.RawMessage(`{"intent":"probe"}`),
				})
				var unknown *jsonrpc.Error
				require.ErrorAs(t, err, &unknown)

				for _, tool := range []string{"list_calls", "get_call"} {
					_, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
						Name: tool, Arguments: json.RawMessage(`{"intent":"probe"}`),
					})
					var forbidden *jsonrpc.Error
					require.ErrorAs(t, err, &forbidden, tool)
					assert.Equal(t, unknown.Code, forbidden.Code, tool)
					assert.Equal(t, strings.ReplaceAll(unknown.Message, "no_such_tool", tool), forbidden.Message, tool)
				}
			})
		}
	})
}
