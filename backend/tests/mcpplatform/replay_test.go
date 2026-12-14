//go:build integration_testdb

package mcpplatform

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// renameArgs is update_contact's arguments renaming contact to name.
func renameArgs(intent, requestID string, contact uuid.UUID, name string) string {
	return `{"intent":"` + intent + `","request_id":"` + requestID + `","contact_id":"` + contact.String() + `","full_name":"` + name + `"}`
}

// TestRequestIDReplay observes how a write's request id decides whether its
// handler runs: a retry of an ok write replays its stored result, a
// different write under the id is refused, a failed write claims nothing,
// and a replay re-checks the caller's permission.
//
// spec: MCP-029.success-owns-request-id, MCP-029.same-arguments-replay, MCP-029.replay-rechecks-permission, MCP-029.different-arguments-refused, MCP-029.digest-excludes-intent
func TestRequestIDReplay(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	// setup returns a server whose update_contact and update_contact_again
	// share one handler, its run counter, and a contact.
	setup := func(t *testing.T) (*mcptest.Server, *contactTools, uuid.UUID) {
		t.Helper()
		tools := &contactTools{}
		srv := mcptest.New(t, h, []mcp.Tool{tools.update("update_contact"), tools.update("update_contact_again")})
		return srv, tools, seedContact(t, h)
	}

	replays := []struct {
		name, retry string
	}{
		{"same arguments", `{"intent":"rename","request_id":"r-1","contact_id":"%s","full_name":"First Name"}`},
		{"same arguments with a different intent", `{"intent":"rename again","request_id":"r-1","contact_id":"%s","full_name":"First Name"}`},
		{"keys in another order and different whitespace", "{ \"full_name\" : \"First Name\",\n  \"request_id\":\"r-1\", \"contact_id\":\"%s\", \"intent\":\"rename\" }"},
	}
	for _, tc := range replays {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv, tools, contact := setup(t)
			agent := srv.Agent(t, "crm:read", "crm:write")
			session := agent.Session(t)
			first, err := callTool(t, session, "update_contact", renameArgs("rename", "r-1", contact, "First Name"))
			require.NoError(t, err)
			require.False(t, first.IsError)

			retry := postCall(t, agent, "update_contact", strings.Replace(tc.retry, "%s", contact.String(), 1))
			assert.False(t, retry.IsError)
			assert.Equal(t, resultText(t, first), resultText(t, retry))
			assert.Equal(t, int32(1), tools.runs.Load())

			rows := calls(t, srv, agent)
			require.Len(t, rows, 2)
			assert.Equal(t, string(mcp.OutcomeReplayed), rows[0].Outcome)
			assert.Equal(t, string(mcp.OutcomeOK), rows[1].Outcome)
			require.NotNil(t, rows[0].ReplayOf)
			assert.Equal(t, rows[1].ID, *rows[0].ReplayOf)
		})
	}

	refusals := []struct {
		name, tool string
		name2      string
	}{
		{"different arguments", "update_contact", "Second Name"},
		{"a different tool", "update_contact_again", "First Name"},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv, tools, contact := setup(t)
			agent := srv.Agent(t, "crm:read", "crm:write")
			session := agent.Session(t)
			_, err := callTool(t, session, "update_contact", renameArgs("rename", "r-1", contact, "First Name"))
			require.NoError(t, err)

			res, err := callTool(t, session, tc.tool, renameArgs("rename", "r-1", contact, tc.name2))
			require.NoError(t, err)
			assert.True(t, res.IsError)
			assert.Contains(t, resultText(t, res), "new request_id")
			assert.Equal(t, int32(1), tools.runs.Load(), "the handler did not run")
			name, _ := contactName(t, h, contact)
			assert.Equal(t, "First Name", name, "no domain write")
			refused := calls(t, srv, agent)[0]
			assert.Equal(t, string(mcp.OutcomeRefused), refused.Outcome)
			if assert.NotNil(t, refused.ErrorCode) {
				assert.NotEmpty(t, *refused.ErrorCode)
			}
		})
	}

	// The digest covers the tool and the arguments, never intent or
	// request_id: each pair of calls below runs under its own request id.
	digests := []struct {
		name       string
		second     string
		secondArgs string
		sameDigest bool
	}{
		{"equivalent arguments under another request id and intent", "update_contact",
			"{ \"full_name\": \"First Name\", \"contact_id\": \"" + uuid.Nil.String() + "\", \"request_id\": \"r-2\", \"intent\": \"rename again\" }", true},
		{"the same arguments to another tool", "update_contact_again", renameArgs("rename", "r-2", uuid.Nil, "First Name"), false},
	}
	for _, tc := range digests {
		t.Run("digest of "+tc.name, func(t *testing.T) {
			t.Parallel()
			srv, _, contact := setup(t)
			agent := srv.Agent(t, "crm:read", "crm:write")
			session := agent.Session(t)
			res, err := callTool(t, session, "update_contact", renameArgs("rename", "r-1", contact, "First Name"))
			require.NoError(t, err)
			require.False(t, res.IsError)
			second := strings.ReplaceAll(tc.secondArgs, uuid.Nil.String(), contact.String())
			res = postCall(t, agent, tc.second, second)
			require.False(t, res.IsError)

			rows := calls(t, srv, agent)
			require.Len(t, rows, 2)
			for _, row := range rows {
				assert.Equal(t, string(mcp.OutcomeOK), row.Outcome)
				assert.Len(t, row.ArgumentsSHA256, 32)
			}
			if tc.sameDigest {
				assert.Equal(t, rows[1].ArgumentsSHA256, rows[0].ArgumentsSHA256)
			} else {
				assert.NotEqual(t, rows[1].ArgumentsSHA256, rows[0].ArgumentsSHA256)
			}
		})
	}

	t.Run("a write that writes and then fails", func(t *testing.T) {
		t.Parallel()
		srv, tools, contact := setup(t)
		before, _ := contactName(t, h, contact)
		agent := srv.Agent(t, "crm:read", "crm:write")
		session := agent.Session(t)
		res, err := callTool(t, session, "update_contact", `{"intent":"rename","request_id":"r-1","contact_id":"`+contact.String()+`","full_name":"First Name","fail":true}`)
		require.NoError(t, err)
		assert.True(t, res.IsError)
		after, _ := contactName(t, h, contact)
		assert.Equal(t, before, after, "none of its writes remain")

		res, err = callTool(t, session, "update_contact", renameArgs("rename", "r-1", contact, "First Name"))
		require.NoError(t, err)
		assert.False(t, res.IsError)
		assert.Equal(t, int32(2), tools.runs.Load(), "the corrected retry ran")
		after, _ = contactName(t, h, contact)
		assert.Equal(t, "First Name", after)
		rows := calls(t, srv, agent)
		require.Len(t, rows, 2)
		assert.Equal(t, string(mcp.OutcomeOK), rows[0].Outcome)
		assert.Equal(t, string(mcp.OutcomeToolError), rows[1].Outcome)
	})

	t.Run("one request id used by two agents", func(t *testing.T) {
		t.Parallel()
		srv, tools, contact := setup(t)
		for _, name := range []string{"First Name", "Second Name"} {
			agent := srv.Agent(t, "crm:read", "crm:write")
			res, err := callTool(t, agent.Session(t), "update_contact", renameArgs("rename", "r-1", contact, name))
			require.NoError(t, err)
			assert.False(t, res.IsError)
			assert.Equal(t, string(mcp.OutcomeOK), onlyCall(t, srv, agent).Outcome)
		}
		assert.Equal(t, int32(2), tools.runs.Load())
	})

	t.Run("the tool's permission removed between a call and its replay", func(t *testing.T) {
		t.Parallel()
		srv, tools, contact := setup(t)
		agent := srv.Agent(t, "crm:read", "crm:write")
		session := agent.Session(t)
		_, err := callTool(t, session, "update_contact", renameArgs("rename", "r-1", contact, "First Name"))
		require.NoError(t, err)
		require.NoError(t, srv.Calls().SetGrants(t.Context(), agent.ID, []string{"crm:read"}))

		_, err = callTool(t, session, "no_such_tool", renameArgs("rename", "r-1", contact, "First Name"))
		unknown := rpcError(t, err)
		_, err = callTool(t, session, "update_contact", renameArgs("rename", "r-1", contact, "First Name"))
		forbidden := rpcError(t, err)
		assert.Equal(t, unknown.Code, forbidden.Code)
		assert.Equal(t, strings.ReplaceAll(unknown.Message, "no_such_tool", "update_contact"), forbidden.Message)
		assert.Equal(t, int32(1), tools.runs.Load())
		assert.Equal(t, string(mcp.OutcomeDenied), calls(t, srv, agent)[0].Outcome)
	})
}

// TestConcurrentIdenticalWrites observes two identical writes sent at once:
// the second waits on the first's request-id lock, then replays, so the
// handler runs once and both report the same success.
//
// spec: MCP-029.serialized-per-request-id, MCP-029.concurrent-once
func TestConcurrentIdenticalWrites(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	tools := &contactTools{gate: gate}
	srv := mcptest.New(t, h, []mcp.Tool{tools.update("update_contact")})
	contact := seedContact(t, h)
	agent := srv.Agent(t, "crm:read", "crm:write")
	args := renameArgs("rename", "r-1", contact, "First Name")

	sessions := []*sdkmcp.ClientSession{agent.Session(t), agent.Session(t)}
	// Registered after the agent's server, so it runs before the server
	// closes: a failed wait below must not leave a handler blocked.
	t.Cleanup(release)
	results := make([]*sdkmcp.CallToolResult, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	call := func(i int) {
		defer wg.Done()
		results[i], errs[i] = sessions[i].CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "update_contact", Arguments: json.RawMessage(args)})
	}

	wg.Add(2)
	go call(0)
	require.Eventually(t, func() bool { return tools.blocker.Load() != 0 }, 10*time.Second, 10*time.Millisecond,
		"the first call reaches its handler holding the lock")
	go call(1)
	require.Eventually(t, func() bool {
		waiting, err := h.Database().Queries.TestCountBackendsBlockedBy(t.Context(), tools.blocker.Load())
		require.NoError(t, err)
		return waiting == 1
	}, 10*time.Second, 10*time.Millisecond, "the second call waits on the first call's lock")
	release()
	wg.Wait()

	for i := range results {
		require.NoError(t, errs[i])
		assert.False(t, results[i].IsError)
	}
	assert.Equal(t, resultText(t, results[0]), resultText(t, results[1]))
	assert.Equal(t, int32(1), tools.runs.Load())
	rows := calls(t, srv, agent)
	require.Len(t, rows, 2)
	assert.ElementsMatch(t, []string{string(mcp.OutcomeOK), string(mcp.OutcomeReplayed)}, []string{rows[0].Outcome, rows[1].Outcome})
}
