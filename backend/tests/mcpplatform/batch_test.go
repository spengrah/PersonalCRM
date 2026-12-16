//go:build integration_testdb

package mcpplatform

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// batchArgs is batch's arguments holding operations, each already JSON.
func batchArgs(requestID string, operations ...string) string {
	return `{"intent":"batch it","request_id":"` + requestID + `","operations":[` + strings.Join(operations, ",") + `]}`
}

// renameOp is an update_contact operation renaming contact to name.
func renameOp(contact uuid.UUID, name string) string {
	return `{"tool":"update_contact","arguments":{"contact_id":"` + contact.String() + `","full_name":"` + name + `"}}`
}

// noteOp is a note operation.
func noteOp(text string) string {
	return `{"tool":"note","arguments":{"text":"` + text + `"}}`
}

// TestBatch observes batch: every operation passes its tool's permission
// check and schema before any runs, the operations run in order in one
// transaction, a failing operation applies nothing and claims no request
// id, and a successful batch answers each operation's result in order, records
// a child row per operation and replays by its request id.
//
// spec: MCP-028.batch-children
// spec: MCP-035.same-rules-as-single, MCP-035.no-reads-no-nesting, MCP-035.checked-before-running, MCP-035.denial-names-batchable, MCP-035.all-or-nothing
// spec: MCP-035.failure-claims-nothing, MCP-035.results-in-order
func TestBatch(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	type fixture struct {
		srv      *mcptest.Server
		contacts *contactTools
		contact  uuid.UUID
		name     string
	}
	setup := func(t *testing.T) fixture {
		t.Helper()
		contacts := &contactTools{}
		srv := mcptest.New(t, h, []mcp.Tool{
			contacts.update("update_contact"),
			writeTool("note", mcp.RequiresPermission(mcp.PermissionCRMWrite)),
			writeTool("research", mcp.RequiresPermission(mcp.PermissionResearchSubmit)),
			readTool("read_crm", mcp.RequiresPermission(mcp.PermissionCRMRead)),
			writeTool("feedback", mcp.AnyAgent()),
		})
		contact := seedContact(t, h)
		name, _ := contactName(t, h, contact)
		return fixture{srv, contacts, contact, name}
	}

	// refusedBeforeRunning asserts the batch ran nothing: no handler ran, the
	// contact is as seeded, and the batch's one row has the outcome and no
	// children.
	refusedBeforeRunning := func(t *testing.T, f fixture, agent *mcptest.Agent, outcome mcp.Outcome) {
		t.Helper()
		assert.Zero(t, f.contacts.runs.Load())
		name, _ := contactName(t, h, f.contact)
		assert.Equal(t, f.name, name)
		row := onlyCall(t, f.srv, agent)
		assert.Equal(t, string(outcome), row.Outcome)
		detail, err := f.srv.Calls().GetCall(t.Context(), row.ID)
		require.NoError(t, err)
		assert.Empty(t, detail.Children)
	}

	deniedOps := []struct{ name, op string }{
		{"an unknown tool", `{"tool":"no_such_tool","arguments":{}}`},
		{"a forbidden tool", `{"tool":"research","arguments":{"text":"x"}}`},
		{"a read tool", `{"tool":"read_crm","arguments":{"text":"x"}}`},
		{"a nested batch", `{"tool":"batch","arguments":{"operations":[{"tool":"note","arguments":{}}]}}`},
		{"an AnyAgent write tool", `{"tool":"feedback","arguments":{"text":"x"}}`},
	}
	var unknownMessage string
	for i, tc := range deniedOps {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			agent := f.srv.Agent(t, "crm:read", "crm:write")
			// The refused operation sits at index 1, after one that would
			// run.
			_, err := callTool(t, agent.Session(t), "batch", batchArgs("r", renameOp(f.contact, "Renamed"), tc.op))
			rpcErr := rpcError(t, err)
			assert.Equal(t, int64(jsonrpc.CodeInvalidParams), rpcErr.Code)
			assert.Contains(t, rpcErr.Message, "operations[1]")
			var tool struct {
				Tool string `json:"tool"`
			}
			require.NoError(t, json.Unmarshal([]byte(tc.op), &tool))
			// Every refused tool answers one error form.
			if i == 0 {
				unknownMessage = rpcErr.Message
				// The denial lists what this agent may batch instead,
				// never a tool its grants forbid.
				assert.Contains(t, rpcErr.Message, "You can batch note, update_contact.")
			} else {
				assert.Equal(t, strings.ReplaceAll(unknownMessage, "no_such_tool", tool.Tool), rpcErr.Message)
			}
			refusedBeforeRunning(t, f, agent, mcp.OutcomeDenied)
		})
	}

	// Every operation's tool is checked before any operation's arguments, so
	// arguments that are not an object at one index do not hide a refused
	// tool at a later one.
	for _, arguments := range []string{`"{\"text\":\"x\"}"`, `null`} {
		t.Run("a read tool after an operation whose arguments are "+arguments, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			agent := f.srv.Agent(t, "crm:read", "crm:write")
			_, err := callTool(t, agent.Session(t), "batch", batchArgs("r",
				`{"tool":"update_contact","arguments":`+arguments+`}`,
				`{"tool":"read_crm","arguments":{"text":"x"}}`))
			rpcErr := rpcError(t, err)
			assert.Equal(t, int64(jsonrpc.CodeInvalidParams), rpcErr.Code)
			assert.Contains(t, rpcErr.Message, "operations[1]")
			refusedBeforeRunning(t, f, agent, mcp.OutcomeDenied)
		})
	}

	malformedBatches := []struct{ name, args, index string }{
		{"an operation whose arguments are a JSON string", batchArgs("r", renameOp(uuid.Nil, "A"),
			`{"tool":"note","arguments":"{\"text\":\"x\"}"}`), "operations[1]"},
		{"an operation whose arguments are null", batchArgs("r", renameOp(uuid.Nil, "A"),
			`{"tool":"note","arguments":null}`), "operations[1]"},
		{"a schema failure at index 3", batchArgs("r", renameOp(uuid.Nil, "A"), noteOp("b"), noteOp("c"),
			`{"tool":"note","arguments":{"text":5}}`), "operations[3]"},
		{"an operation whose arguments supply intent", batchArgs("r", renameOp(uuid.Nil, "A"),
			`{"tool":"note","arguments":{"intent":"mine"}}`), "operations[1]"},
		{"an operation whose arguments supply request_id", batchArgs("r", renameOp(uuid.Nil, "A"),
			`{"tool":"note","arguments":{"request_id":"mine"}}`), "operations[1]"},
		{"an operation with a field beside tool and arguments", batchArgs("r", renameOp(uuid.Nil, "A"),
			`{"tool":"note","arguments":{},"when":"now"}`), ""},
		{"zero operations", batchArgs("r"), ""},
	}
	for _, tc := range malformedBatches {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			agent := f.srv.Agent(t, "crm:read", "crm:write")
			_, err := callTool(t, agent.Session(t), "batch", strings.ReplaceAll(tc.args, uuid.Nil.String(), f.contact.String()))
			rpcErr := rpcError(t, err)
			assert.Equal(t, int64(jsonrpc.CodeInvalidParams), rpcErr.Code)
			if tc.index != "" {
				assert.Contains(t, rpcErr.Message, tc.index)
			}
			refusedBeforeRunning(t, f, agent, mcp.OutcomeMalformed)
		})
	}

	t.Run("null operations", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		agent := f.srv.Agent(t, "crm:read", "crm:write")
		session := agent.Session(t)
		_, err := callTool(t, session, "batch", `{"intent":"batch it","request_id":"r","operations":null}`)
		assert.Equal(t, int64(jsonrpc.CodeInvalidParams), rpcError(t, err).Code)
		refusedBeforeRunning(t, f, agent, mcp.OutcomeMalformed)

		res, err := callTool(t, session, "batch", batchArgs("r", renameOp(f.contact, "Renamed")))
		require.NoError(t, err)
		require.False(t, res.IsError, resultText(t, res))
		assert.Equal(t, string(mcp.OutcomeOK), calls(t, f.srv, agent)[0].Outcome, "the null batch claimed no request id")
	})

	t.Run("one operation", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		agent := f.srv.Agent(t, "crm:read", "crm:write")
		res, err := callTool(t, agent.Session(t), "batch", batchArgs("r", renameOp(f.contact, "Renamed")))
		require.NoError(t, err)
		require.False(t, res.IsError)
		var out struct {
			Results []contactOutput `json:"results"`
		}
		require.NoError(t, json.Unmarshal([]byte(resultText(t, res)), &out))
		require.Len(t, out.Results, 1)
		assert.Equal(t, "Renamed", out.Results[0].FullName)

		row := onlyCall(t, f.srv, agent)
		assert.Equal(t, string(mcp.OutcomeOK), row.Outcome)
		detail, err := f.srv.Calls().GetCall(t.Context(), row.ID)
		require.NoError(t, err)
		require.Len(t, detail.Children, 1)
		child := detail.Children[0].Call
		assert.Equal(t, "update_contact", child.Tool)
		assert.Equal(t, string(mcp.OutcomeOK), child.Outcome)
		assert.Equal(t, row.ID, *child.ParentCallID)
		assert.JSONEq(t, `{"contact_id":"`+f.contact.String()+`","full_name":"Renamed"}`, string(child.Arguments))
		assert.Len(t, detail.Children[0].Changes, 1)
	})

	t.Run("a later operation sees an earlier operation's write", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		agent := f.srv.Agent(t, "crm:read", "crm:write")
		res, err := callTool(t, agent.Session(t), "batch", batchArgs("r",
			renameOp(f.contact, "Renamed"),
			`{"tool":"update_contact","arguments":{"contact_id":"`+f.contact.String()+`","want_name":"Renamed","cadence":"weekly"}}`))
		require.NoError(t, err)
		assert.False(t, res.IsError, resultText(t, res))
	})

	t.Run("a domain failure at the last index after earlier operations recorded changes", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		agent := f.srv.Agent(t, "crm:read", "crm:write")
		res, err := callTool(t, agent.Session(t), "batch", batchArgs("r",
			renameOp(f.contact, "Renamed"),
			`{"tool":"update_contact","arguments":{"contact_id":"`+f.contact.String()+`","cadence":"weekly"}}`,
			`{"tool":"update_contact","arguments":{"contact_id":"`+uuid.NewString()+`","full_name":"Nobody"}}`))
		require.NoError(t, err)
		require.True(t, res.IsError)
		assert.Contains(t, resultText(t, res), "operations[2]")
		assert.Contains(t, resultText(t, res), "No contact has that contact_id.")

		name, cadence := contactName(t, h, f.contact)
		assert.Equal(t, f.name, name)
		assert.Nil(t, cadence)
		assert.Empty(t, changeRows(t, f.srv, agent))
		row := onlyCall(t, f.srv, agent)
		assert.Equal(t, string(mcp.OutcomeToolError), row.Outcome)
		assert.Contains(t, string(row.Result), "operations[2]")
		detail, err := f.srv.Calls().GetCall(t.Context(), row.ID)
		require.NoError(t, err)
		assert.Empty(t, detail.Children)
	})

	t.Run("50 operations", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		agent := f.srv.Agent(t, "crm:read", "crm:write")
		ops := make([]string, 50)
		for i := range ops {
			ops[i] = noteOp(fmt.Sprint(i))
		}
		res, err := callTool(t, agent.Session(t), "batch", batchArgs("r", ops...))
		require.NoError(t, err)
		require.False(t, res.IsError)
		var out struct {
			Results []echoOutput `json:"results"`
		}
		require.NoError(t, json.Unmarshal([]byte(resultText(t, res)), &out))
		require.Len(t, out.Results, 50)
		for i, r := range out.Results {
			assert.Equal(t, fmt.Sprint(i), r.Text, "results in operation order")
		}
		detail, err := f.srv.Calls().GetCall(t.Context(), onlyCall(t, f.srv, agent).ID)
		require.NoError(t, err)
		require.Len(t, detail.Children, 50)
		for i, child := range detail.Children {
			assert.JSONEq(t, `{"text":"`+fmt.Sprint(i)+`"}`, string(child.Call.Arguments), "children in operation order")
		}
	})

	t.Run("51 operations", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		agent := f.srv.Agent(t, "crm:read", "crm:write")
		ops := make([]string, 51)
		for i := range ops {
			ops[i] = noteOp(fmt.Sprint(i))
		}
		_, err := callTool(t, agent.Session(t), "batch", batchArgs("r", ops...))
		assert.Equal(t, int64(jsonrpc.CodeInvalidParams), rpcError(t, err).Code)
		assert.Equal(t, string(mcp.OutcomeMalformed), onlyCall(t, f.srv, agent).Outcome)
	})

	t.Run("a replay", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		agent := f.srv.Agent(t, "crm:read", "crm:write")
		session := agent.Session(t)
		args := batchArgs("r", renameOp(f.contact, "Renamed"), noteOp("x"))
		first, err := callTool(t, session, "batch", args)
		require.NoError(t, err)
		retry, err := callTool(t, session, "batch", args)
		require.NoError(t, err)
		assert.Equal(t, resultText(t, first), resultText(t, retry))
		assert.Equal(t, int32(1), f.contacts.runs.Load())
		rows := calls(t, f.srv, agent)
		require.Len(t, rows, 2)
		assert.Equal(t, string(mcp.OutcomeReplayed), rows[0].Outcome)
		detail, err := f.srv.Calls().GetCall(t.Context(), rows[0].ID)
		require.NoError(t, err)
		assert.Empty(t, detail.Children, "a replay runs no operation")
	})

	t.Run("a corrected batch reusing a failed batch's request id", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		agent := f.srv.Agent(t, "crm:read", "crm:write")
		session := agent.Session(t)
		res, err := callTool(t, session, "batch", batchArgs("r", renameOp(f.contact, "Renamed"), renameOp(uuid.New(), "Nobody")))
		require.NoError(t, err)
		require.True(t, res.IsError)
		res, err = callTool(t, session, "batch", batchArgs("r", renameOp(f.contact, "Renamed")))
		require.NoError(t, err)
		require.False(t, res.IsError)
		name, _ := contactName(t, h, f.contact)
		assert.Equal(t, "Renamed", name)
		assert.Equal(t, string(mcp.OutcomeOK), calls(t, f.srv, agent)[0].Outcome)
	})
}
