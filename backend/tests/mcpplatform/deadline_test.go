//go:build integration_testdb

package mcpplatform

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/tests/mcptest"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// workTime is how much of a request's deadline the tests below leave a
// call's work: the deadline is mcp.RecordReserve after it.
const workTime = 500 * time.Millisecond

// TestWorkOutOfTime observes that a call whose work runs out of time is
// answered within the request's deadline and writes its call row, with its
// intent and arguments, and that a write whose work ran out of time claims
// no request id: its retry runs.
//
// spec: MCP-028.one-row-per-attempt, MCP-029.success-owns-request-id
func TestWorkOutOfTime(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	contacts := &contactTools{}
	tools := []mcp.Tool{
		mcp.Read("wait_read", "Wait until the call's work runs out of time.", mcp.RequiresPermission(mcp.PermissionCRMRead),
			func(ctx context.Context, _ mcp.ReadEnv, _ echoInput) (echoOutput, error) {
				<-ctx.Done()
				return echoOutput{}, ctx.Err()
			}),
		contacts.update("update_contact"),
	}
	srv := mcptest.New(t, h, tools)

	t.Run("a read that runs out of time", func(t *testing.T) {
		agent := srv.Agent(t, "crm:read")
		session := serveWithin(t, h, agent, []mcp.Permission{mcp.PermissionCRMRead}, tools)
		args := `{"intent":"wait for a read","text":"x"}`

		res, err := callWithin(t, session, "wait_read", args)
		require.NoError(t, err, "answered within the request's deadline")
		assert.True(t, res.IsError)

		row := onlyCall(t, srv, agent)
		assert.Equal(t, string(mcp.OutcomeToolError), row.Outcome)
		require.NotNil(t, row.Intent)
		assert.Equal(t, "wait for a read", *row.Intent)
		assert.JSONEq(t, args, string(row.Arguments))
	})

	t.Run("a write that waits on a row lock until it runs out of time, then its retry", func(t *testing.T) {
		agent := srv.Agent(t, "crm:read", "crm:write")
		session := serveWithin(t, h, agent, []mcp.Permission{mcp.PermissionCRMRead, mcp.PermissionCRMWrite}, tools)
		contact := seedContact(t, h)
		name, _ := contactName(t, h, contact)
		args := `{"intent":"rename a contact","request_id":"r","contact_id":"` + contact.String() + `","full_name":"Renamed Person"}`

		// Another transaction holds the contact's row lock until the write
		// has run out of time.
		holder, err := h.Database().Pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = holder.Rollback(context.WithoutCancel(t.Context())) })
		stored, err := db.New(holder).GetContact(t.Context(), contact)
		require.NoError(t, err)
		_, err = db.New(holder).UpdateContact(t.Context(), db.UpdateContactParams{
			ID: stored.ID, FullName: stored.FullName, Cadence: stored.Cadence, ProfilePhoto: stored.ProfilePhoto,
		})
		require.NoError(t, err)

		res, err := callWithin(t, session, "update_contact", args)
		require.NoError(t, err, "answered within the request's deadline")
		assert.True(t, res.IsError)

		row := onlyCall(t, srv, agent)
		assert.Equal(t, string(mcp.OutcomeToolError), row.Outcome)
		require.NotNil(t, row.Intent)
		assert.Equal(t, "rename a contact", *row.Intent)
		require.NotNil(t, row.RequestID)
		assert.Equal(t, "r", *row.RequestID)
		assert.JSONEq(t, args, string(row.Arguments))
		require.NoError(t, holder.Rollback(t.Context()))
		after, _ := contactName(t, h, contact)
		assert.Equal(t, name, after, "the write that ran out of time applied nothing")

		res, err = callTool(t, session, "update_contact", args)
		require.NoError(t, err)
		assert.False(t, res.IsError, resultText(t, res))
		assert.Equal(t, string(mcp.OutcomeOK), calls(t, srv, agent)[0].Outcome, "the retry ran, as the failed write claimed no request id")
		after, _ = contactName(t, h, contact)
		assert.Equal(t, "Renamed Person", after)
	})
}

// callWithin calls a tool and gives up when the request's deadline has
// passed, so a call answered after it fails.
func callWithin(t *testing.T, s *sdkmcp.ClientSession, name, args string) (*sdkmcp.CallToolResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), mcp.RecordReserve+workTime)
	defer cancel()
	return s.CallTool(ctx, &sdkmcp.CallToolParams{Name: name, Arguments: json.RawMessage(args)})
}

// serveWithin returns a session acting as the agent with the permissions,
// against mcp.NewHandler over tools, whose every request has a deadline of
// mcp.RecordReserve and workTime from when it arrives.
func serveWithin(t *testing.T, h *synthetic.Harness, agent *mcptest.Agent, permissions []mcp.Permission, tools []mcp.Tool) *sdkmcp.ClientSession {
	t.Helper()
	handler := mcp.NewHandler(mcp.HandlerDeps{Database: h.Database(), Calls: repository.NewMCPRepository(h.Database())}, tools)
	caller := mcp.Caller{AgentID: agent.ID, CredentialID: agent.CredentialID, Permissions: permissions}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(mcp.WithCaller(r.Context(), caller), mcp.RecordReserve+workTime)
		defer cancel()
		handler.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(server.Close)
	session, err := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "mcpplatform", Version: "1"}, nil).
		Connect(t.Context(), &sdkmcp.StreamableClientTransport{Endpoint: server.URL, DisableStandaloneSSE: true}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}
