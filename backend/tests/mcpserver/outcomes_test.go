//go:build integration_testdb

package mcpserver

import (
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// generating serializes contact generation: parallel subtests share a
// harness, and its generator is not safe for concurrent use.
var generating sync.Mutex

// seed stores a contact built by the harness's generator.
func (f *fixture) seed(t *testing.T) *repository.Contact {
	t.Helper()
	generating.Lock()
	spec := f.h.Generator().Contact()
	generating.Unlock()
	c, err := f.h.SeedContact(t.Context(), spec)
	require.NoError(t, err)
	return c
}

// fullName reads a contact's stored full name.
func (f *fixture) fullName(t *testing.T, id uuid.UUID) string {
	t.Helper()
	c, err := f.h.ContactService().GetContact(t.Context(), id)
	require.NoError(t, err)
	return c.FullName
}

// onlyCall returns the agent's one top-level call row, after checking that
// it holds the agent and the credential the bearer token named.
func (f *fixture) onlyCall(t *testing.T, a *agent) repository.MCPCall {
	t.Helper()
	rows := f.calls(t, a)
	require.Len(t, rows, 1)
	assert.Equal(t, a.id, rows[0].AgentID)
	assert.Equal(t, a.credentialID, rows[0].CredentialID)
	return rows[0]
}

// gotCall is get_call's result as the agent receives it.
type gotCall struct {
	ID        uuid.UUID       `json:"id"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Result    json.RawMessage `json:"result"`
	Outcome   string          `json:"outcome"`
	Changes   []struct {
		Entity   string          `json:"entity"`
		EntityID uuid.UUID       `json:"entity_id"`
		Field    string          `json:"field"`
		Previous json.RawMessage `json:"previous"`
		Current  json.RawMessage `json:"current"`
	} `json:"changes"`
}

// TestCallOutcomesThroughTheRoute observes that each kind of call outcome
// reaches the agent and the call log through POST /mcp, each row holding the
// agent and the credential the bearer token named.
//
// spec: MCP-028.one-row-per-attempt, MCP-028.outcomes, MCP-028.denied-and-malformed-recorded
func TestCallOutcomesThroughTheRoute(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("a get_contact with intent missing", func(t *testing.T) {
		// spec: MCP-006.intent-required, MCP-007.protocol-errors-json-rpc
		t.Parallel()
		a := f.agent(t, "crm:read")
		contact := f.seed(t)
		res, err := callTool(t, f.session(t, a.token), "get_contact", `{"contact_id":"`+contact.ID.String()+`"}`)
		assert.Nil(t, res)
		assert.Equal(t, int64(jsonrpc.CodeInvalidParams), rpcError(t, err).Code)
		row := f.onlyCall(t, a)
		assert.Equal(t, string(mcp.OutcomeMalformed), row.Outcome)
		assert.Equal(t, "get_contact", row.Tool)
		assert.Nil(t, row.Intent)
	})

	t.Run("a get_contact of an unknown id", func(t *testing.T) {
		// spec: MCP-007.is-error-result
		t.Parallel()
		a := f.agent(t, "crm:read")
		res, err := callTool(t, f.session(t, a.token), "get_contact", `{"intent":"read","contact_id":"`+uuid.NewString()+`"}`)
		require.NoError(t, err)
		assert.True(t, res.IsError)
		assert.Contains(t, resultText(t, res), "search_contacts", "the message says what to change")
		row := f.onlyCall(t, a)
		assert.Equal(t, string(mcp.OutcomeToolError), row.Outcome)
		require.NotNil(t, row.ErrorCode)
	})

	t.Run("a list_calls by an agent without calls:read", func(t *testing.T) {
		t.Parallel()
		a := f.agent(t, "crm:read", "crm:write")
		_, err := callTool(t, f.session(t, a.token), "list_calls", `{"intent":"audit"}`)
		requireRPCError(t, err)
		row := f.onlyCall(t, a)
		assert.Equal(t, string(mcp.OutcomeDenied), row.Outcome)
		assert.Equal(t, "list_calls", row.Tool)
	})

	t.Run("a search_contacts and a get_contact that succeed", func(t *testing.T) {
		t.Parallel()
		a := f.agent(t, "crm:read")
		contact := f.seed(t)
		session := f.session(t, a.token)

		res, err := callTool(t, session, "search_contacts", `{"intent":"find","query":`+string(mustJSON(t, contact.FullName))+`}`)
		require.NoError(t, err)
		require.False(t, res.IsError, resultText(t, res))
		var page struct {
			Items []struct {
				ID uuid.UUID `json:"id"`
			} `json:"items"`
		}
		require.NoError(t, json.Unmarshal([]byte(resultText(t, res)), &page))
		require.NotEmpty(t, page.Items)
		assert.Equal(t, contact.ID, page.Items[0].ID)

		res, err = callTool(t, session, "get_contact", `{"intent":"read","contact_id":"`+contact.ID.String()+`"}`)
		require.NoError(t, err)
		require.False(t, res.IsError, resultText(t, res))
		var profile struct {
			ID       uuid.UUID `json:"id"`
			FullName string    `json:"full_name"`
		}
		require.NoError(t, json.Unmarshal([]byte(resultText(t, res)), &profile))
		assert.Equal(t, contact.ID, profile.ID)
		assert.Equal(t, contact.FullName, profile.FullName)

		rows := f.calls(t, a)
		require.Len(t, rows, 2)
		for _, row := range rows {
			assert.Equal(t, a.id, row.AgentID)
			assert.Equal(t, a.credentialID, row.CredentialID)
			assert.Equal(t, string(mcp.OutcomeOK), row.Outcome, row.Tool)
		}
	})

	t.Run("a body that cannot be read", func(t *testing.T) {
		t.Parallel()
		a := f.agent(t, "crm:read")
		resp := f.post(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_contact"`, withBearer(a.token))
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		assert.GreaterOrEqual(t, resp.StatusCode, http.StatusBadRequest)
		assert.Empty(t, f.calls(t, a))
	})

	t.Run("a read whose call row cannot be written", func(t *testing.T) {
		// spec: MCP-028.unlogged-fails
		t.Parallel()
		a := f.agent(t, "crm:read")
		contact := f.seed(t)
		// PostgreSQL text holds no NUL character, so the call row's intent
		// cannot be stored; the intent passes the input schema.
		res, err := callTool(t, f.session(t, a.token), "get_contact", `{"intent":"read\u0000","contact_id":"`+contact.ID.String()+`"}`)
		assert.Nil(t, res, "no result leaves the server unrecorded")
		assert.Equal(t, int64(jsonrpc.CodeInternalError), rpcError(t, err).Code)
		assert.Empty(t, f.calls(t, a))
	})

	t.Run("an update_contact retried with its request id, then with changed arguments", func(t *testing.T) {
		// spec: MCP-029.same-arguments-replay, MCP-029.different-arguments-refused
		t.Parallel()
		a := f.agent(t, "crm:read", "crm:write")
		contact := f.seed(t)
		session := f.session(t, a.token)
		args := func(name string) string {
			return `{"intent":"rename","request_id":"u-1","contact_id":"` + contact.ID.String() + `","full_name":"` + name + `"}`
		}

		first, err := callTool(t, session, "update_contact", args("Renamed Once"))
		require.NoError(t, err)
		require.False(t, first.IsError, resultText(t, first))
		again, err := callTool(t, session, "update_contact", args("Renamed Once"))
		require.NoError(t, err)
		assert.Equal(t, resultText(t, first), resultText(t, again))
		changed, err := callTool(t, session, "update_contact", args("Renamed Twice"))
		require.NoError(t, err)
		assert.True(t, changed.IsError)
		assert.Equal(t, "Renamed Once", f.fullName(t, contact.ID))

		rows := f.calls(t, a)
		require.Len(t, rows, 3)
		byOutcome := map[string]repository.MCPCall{}
		for _, row := range rows {
			assert.Equal(t, a.id, row.AgentID)
			assert.Equal(t, a.credentialID, row.CredentialID)
			byOutcome[row.Outcome] = row
		}
		require.Contains(t, byOutcome, string(mcp.OutcomeOK))
		require.Contains(t, byOutcome, string(mcp.OutcomeReplayed))
		require.Contains(t, byOutcome, string(mcp.OutcomeRefused))
		assert.Equal(t, byOutcome[string(mcp.OutcomeOK)].ID, *byOutcome[string(mcp.OutcomeReplayed)].ReplayOf)
	})

	t.Run("an update_contact read back through get_call", func(t *testing.T) {
		// spec: MCP-030.get-whole
		t.Parallel()
		a := f.agent(t, "crm:read", "crm:write", "calls:read")
		contact := f.seed(t)
		session := f.session(t, a.token)
		res, err := callTool(t, session, "update_contact", `{"intent":"rename","request_id":"u-1","contact_id":"`+contact.ID.String()+`","full_name":"Read Back Name"}`)
		require.NoError(t, err)
		require.False(t, res.IsError, resultText(t, res))
		result := resultText(t, res)
		update := f.onlyCall(t, a)

		res, err = callTool(t, session, "get_call", `{"intent":"audit","call_id":"`+update.ID.String()+`"}`)
		require.NoError(t, err)
		require.False(t, res.IsError, resultText(t, res))
		var got gotCall
		require.NoError(t, json.Unmarshal([]byte(resultText(t, res)), &got))
		assert.Equal(t, update.ID, got.ID)
		assert.Equal(t, "update_contact", got.Tool)
		assert.Equal(t, string(mcp.OutcomeOK), got.Outcome)
		assert.JSONEq(t, `{"intent":"rename","request_id":"u-1","contact_id":"`+contact.ID.String()+`","full_name":"Read Back Name"}`, string(got.Arguments))
		assert.JSONEq(t, result, string(got.Result))
		require.Len(t, got.Changes, 1)
		ch := got.Changes[0]
		assert.Equal(t, string(mcp.EntityContact), ch.Entity)
		assert.Equal(t, contact.ID, ch.EntityID)
		assert.Equal(t, mcp.FieldContactFullName, ch.Field)
		assert.JSONEq(t, string(mustJSON(t, contact.FullName)), string(ch.Previous))
		assert.JSONEq(t, `"Read Back Name"`, string(ch.Current))
	})

	t.Run("a batch of two contact writes", func(t *testing.T) {
		// spec: MCP-028.batch-children
		t.Parallel()
		a := f.agent(t, "crm:read", "crm:write")
		one, two := f.seed(t), f.seed(t)
		res, err := callTool(t, f.session(t, a.token), "batch", `{"intent":"set cadence","request_id":"b-1","operations":[`+
			`{"tool":"update_contact","arguments":{"contact_id":"`+one.ID.String()+`","full_name":"Batch One"}},`+
			`{"tool":"update_contact","arguments":{"contact_id":"`+two.ID.String()+`","full_name":"Batch Two"}}]}`)
		require.NoError(t, err)
		require.False(t, res.IsError, resultText(t, res))
		var out struct {
			Results []struct {
				ID       uuid.UUID `json:"id"`
				FullName string    `json:"full_name"`
			} `json:"results"`
		}
		require.NoError(t, json.Unmarshal([]byte(resultText(t, res)), &out))
		require.Len(t, out.Results, 2)
		assert.Equal(t, one.ID, out.Results[0].ID)
		assert.Equal(t, two.ID, out.Results[1].ID)
		assert.Equal(t, "Batch One", f.fullName(t, one.ID))
		assert.Equal(t, "Batch Two", f.fullName(t, two.ID))

		row := f.onlyCall(t, a)
		assert.Equal(t, string(mcp.OutcomeOK), row.Outcome)
		detail, err := f.repo.GetCall(t.Context(), row.ID)
		require.NoError(t, err)
		require.Len(t, detail.Children, 2)
		for i, child := range detail.Children {
			assert.Equal(t, a.id, child.Call.AgentID)
			assert.Equal(t, a.credentialID, child.Call.CredentialID)
			assert.Equal(t, row.ID, *child.Call.ParentCallID)
			assert.Equal(t, "update_contact", child.Call.Tool)
			require.Len(t, child.Changes, 1)
			assert.Equal(t, []uuid.UUID{one.ID, two.ID}[i], child.Changes[0].EntityID)
		}
	})

	t.Run("a batch whose last operation fails", func(t *testing.T) {
		t.Parallel()
		a := f.agent(t, "crm:read", "crm:write")
		one := f.seed(t)
		res, err := callTool(t, f.session(t, a.token), "batch", `{"intent":"rename","request_id":"b-1","operations":[`+
			`{"tool":"update_contact","arguments":{"contact_id":"`+one.ID.String()+`","full_name":"Never Applied"}},`+
			`{"tool":"update_contact","arguments":{"contact_id":"`+uuid.NewString()+`","full_name":"Nobody"}}]}`)
		require.NoError(t, err)
		assert.True(t, res.IsError)
		assert.Contains(t, resultText(t, res), "operations[1]")
		assert.Equal(t, one.FullName, f.fullName(t, one.ID), "nothing applied")

		row := f.onlyCall(t, a)
		assert.Equal(t, string(mcp.OutcomeToolError), row.Outcome)
		detail, err := f.repo.GetCall(t.Context(), row.ID)
		require.NoError(t, err)
		assert.Empty(t, detail.Children)
		assert.Empty(t, detail.Changes)
	})

	t.Run("a send_feedback call", func(t *testing.T) {
		// spec: MCP-028.feedback-is-a-call
		t.Parallel()
		a := f.agent(t)
		res, err := callTool(t, f.session(t, a.token), "send_feedback", `{"intent":"report","request_id":"f-1","text":"No tool sets a birthday.","tool":"update_contact"}`)
		require.NoError(t, err)
		require.False(t, res.IsError, resultText(t, res))
		row := f.onlyCall(t, a)
		assert.Equal(t, string(mcp.OutcomeOK), row.Outcome)
		assert.Equal(t, "send_feedback", row.Tool)
		assert.JSONEq(t, `{"intent":"report","request_id":"f-1","text":"No tool sets a birthday.","tool":"update_contact"}`, string(row.Arguments))
	})
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}
