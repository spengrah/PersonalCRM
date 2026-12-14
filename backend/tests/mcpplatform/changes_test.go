//go:build integration_testdb

package mcpplatform

import (
	"testing"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestChangeRows observes that each WriteEnv.Record call of a write that
// succeeds commits one change row in the call's transaction, pointing at the
// call's row, or inside a batch at the operation's child row, and that a
// call failing after it recorded leaves none (MCP-027.same-transaction).
//
// TODO: cite MCP-027.same-transaction in a spec marker once
// spec/mcp.yaml marks MCP-027 current; spec-coverage refuses a citation of a proposed behavior.
func TestChangeRows(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	srv := mcptest.New(t, h, []mcp.Tool{(&contactTools{}).update("update_contact")})

	t.Run("a single call recording two changes, the first with a nil previous value", func(t *testing.T) {
		t.Parallel()
		contact := seedContact(t, h)
		name, cadence := contactName(t, h, contact)
		require.Nil(t, cadence)
		agent := srv.Agent(t, "crm:read", "crm:write")
		_, err := callTool(t, agent.Session(t), "update_contact",
			`{"intent":"i","request_id":"r","contact_id":"`+contact.String()+`","full_name":"New Name","cadence":"weekly"}`)
		require.NoError(t, err)

		row := onlyCall(t, srv, agent)
		detail, err := srv.Calls().GetCall(t.Context(), row.ID)
		require.NoError(t, err)
		require.Len(t, detail.Changes, 2)
		byField := map[string]int{detail.Changes[0].Field: 0, detail.Changes[1].Field: 1}
		fullName := detail.Changes[byField[mcp.FieldContactFullName]]
		assert.Equal(t, row.ID, fullName.CallID)
		assert.Equal(t, string(mcp.EntityContact), fullName.Entity)
		assert.Equal(t, contact, fullName.EntityID)
		assert.JSONEq(t, `"`+name+`"`, string(fullName.Previous))
		assert.JSONEq(t, `"New Name"`, string(fullName.Current))

		cadenceChange := detail.Changes[byField[mcp.FieldContactCadence]]
		assert.Equal(t, row.ID, cadenceChange.CallID)
		assert.JSONEq(t, `null`, string(cadenceChange.Previous))
		assert.JSONEq(t, `"weekly"`, string(cadenceChange.Current))
	})

	t.Run("a call that records a change, then returns a ToolError", func(t *testing.T) {
		t.Parallel()
		contact := seedContact(t, h)
		agent := srv.Agent(t, "crm:read", "crm:write")
		res, err := callTool(t, agent.Session(t), "update_contact",
			`{"intent":"i","request_id":"r","contact_id":"`+contact.String()+`","full_name":"New Name","fail":true}`)
		require.NoError(t, err)
		require.True(t, res.IsError)
		assert.Equal(t, string(mcp.OutcomeToolError), onlyCall(t, srv, agent).Outcome)
		assert.Empty(t, changeRows(t, srv, agent))
	})

	t.Run("a batch whose operations record changes", func(t *testing.T) {
		t.Parallel()
		first, second := seedContact(t, h), seedContact(t, h)
		agent := srv.Agent(t, "crm:read", "crm:write")
		res, err := callTool(t, agent.Session(t), "batch", `{"intent":"i","request_id":"r","operations":[`+
			`{"tool":"update_contact","arguments":{"contact_id":"`+first.String()+`","full_name":"First Renamed"}},`+
			`{"tool":"update_contact","arguments":{"contact_id":"`+second.String()+`","cadence":"monthly"}}]}`)
		require.NoError(t, err)
		require.False(t, res.IsError)

		detail, err := srv.Calls().GetCall(t.Context(), onlyCall(t, srv, agent).ID)
		require.NoError(t, err)
		assert.Empty(t, detail.Changes)
		require.Len(t, detail.Children, 2)
		for i, entity := range []uuid.UUID{first, second} {
			child := detail.Children[i]
			require.Len(t, child.Changes, 1)
			assert.Equal(t, child.Call.ID, child.Changes[0].CallID)
			assert.Equal(t, entity, child.Changes[0].EntityID)
		}
		assert.Equal(t, mcp.FieldContactFullName, detail.Children[0].Changes[0].Field)
		assert.Equal(t, mcp.FieldContactCadence, detail.Children[1].Changes[0].Field)
	})
}
