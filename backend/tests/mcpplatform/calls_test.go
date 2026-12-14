//go:build integration_testdb

package mcpplatform

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"personal-crm/backend/internal/logger"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type modeInput struct {
	mcp.Call
	Text string `json:"text,omitempty"`
	Mode string `json:"mode,omitempty"`
}

type modeWriteInput struct {
	mcp.WriteCall
	Text string `json:"text,omitempty"`
	Mode string `json:"mode,omitempty"`
}

// slowCall is how long a handler runs in mode slow.
const slowCall = 20 * time.Millisecond

// fail returns the error a handler returns for mode: a ToolError, another
// error, or none. In mode slow it returns none after slowCall.
func fail(mode string) error {
	switch mode {
	case "slow":
		time.Sleep(slowCall)
	case "tool_error":
		return &mcp.ToolError{Code: "asked_to_fail", Message: "Change the mode to succeed."}
	case "error":
		return errors.New("database exploded: secret detail")
	}
	return nil
}

// modeTools is a read and a write tool whose handlers fail as their mode
// asks, and count their runs.
func modeTools(runs *atomic.Int32) []mcp.Tool {
	return []mcp.Tool{
		mcp.Read("probe_read", "Probe.", mcp.RequiresPermission(mcp.PermissionCRMRead),
			func(_ context.Context, _ mcp.ReadEnv, in modeInput) (echoOutput, error) {
				runs.Add(1)
				return echoOutput{Text: in.Text}, fail(in.Mode)
			}),
		mcp.Write("probe_write", "Probe.", mcp.RequiresPermission(mcp.PermissionCRMWrite), false,
			func(_ context.Context, _ mcp.WriteEnv, in modeWriteInput) (echoOutput, error) {
				runs.Add(1)
				return echoOutput{Text: in.Text}, fail(in.Mode)
			}),
	}
}

// TestInputSchema observes the schema every call passes before any handler
// runs: intent of 1 to 500 characters on every tool, request_id of 1 to 100
// characters on every write, and no argument of the wrong type or unknown
// to the tool. A failure answers a JSON-RPC error and is recorded
// malformed; a handler's error answers an isError result and is recorded
// tool_error.
//
// spec: MCP-006, MCP-007.is-error-result
func TestInputSchema(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	var runs atomic.Int32
	srv := mcptest.New(t, h, modeTools(&runs))

	refused := []struct {
		name, tool, args string
	}{
		{"intent missing", "probe_read", `{"text":"x"}`},
		{"intent empty", "probe_read", `{"intent":""}`},
		{"intent of 501 characters", "probe_read", `{"intent":"` + strings.Repeat("é", 501) + `"}`},
		{"a write without request_id", "probe_write", `{"intent":"i"}`},
		{"a request_id that is empty", "probe_write", `{"intent":"i","request_id":""}`},
		{"a request_id of 101 characters", "probe_write", `{"intent":"i","request_id":"` + strings.Repeat("r", 101) + `"}`},
		{"an argument of the wrong type", "probe_read", `{"intent":"i","text":5}`},
		{"an unknown argument", "probe_read", `{"intent":"i","colour":"red"}`},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var runs atomic.Int32
			srv := mcptest.New(t, h, modeTools(&runs))
			agent := srv.Agent(t, "crm:read", "crm:write")
			_, err := callTool(t, agent.Session(t), tc.tool, tc.args)
			assert.Equal(t, int64(jsonrpc.CodeInvalidParams), rpcError(t, err).Code)
			assert.Zero(t, runs.Load(), "no handler runs")
			row := onlyCall(t, srv, agent)
			assert.Equal(t, string(mcp.OutcomeMalformed), row.Outcome)
			assert.JSONEq(t, tc.args, string(row.Arguments))
		})
	}

	accepted := []struct {
		name, tool, args string
	}{
		{"intent of 1 character", "probe_read", `{"intent":"i"}`},
		{"intent of 500 characters", "probe_read", `{"intent":"` + strings.Repeat("é", 500) + `"}`},
		{"a request_id of 1 character", "probe_write", `{"intent":"i","request_id":"r"}`},
		{"a request_id of 100 characters", "probe_write", `{"intent":"i","request_id":"` + strings.Repeat("r", 100) + `"}`},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			agent := srv.Agent(t, "crm:read", "crm:write")
			res, err := callTool(t, agent.Session(t), tc.tool, tc.args)
			require.NoError(t, err)
			assert.False(t, res.IsError)
			assert.Equal(t, string(mcp.OutcomeOK), onlyCall(t, srv, agent).Outcome)
		})
	}

	for _, tool := range []string{"probe_read", "probe_write"} {
		t.Run(tool+" returning a ToolError", func(t *testing.T) {
			t.Parallel()
			agent := srv.Agent(t, "crm:read", "crm:write")
			res, err := callTool(t, agent.Session(t), tool, args(tool, `"mode":"tool_error"`))
			require.NoError(t, err)
			assert.True(t, res.IsError)
			assert.Equal(t, "Change the mode to succeed.", resultText(t, res))
			row := onlyCall(t, srv, agent)
			assert.Equal(t, string(mcp.OutcomeToolError), row.Outcome)
			require.NotNil(t, row.ErrorCode)
			assert.Equal(t, "asked_to_fail", *row.ErrorCode)
		})

		t.Run(tool+" returning another error", func(t *testing.T) {
			t.Parallel()
			agent := srv.Agent(t, "crm:read", "crm:write")
			res, err := callTool(t, agent.Session(t), tool, args(tool, `"mode":"error"`))
			require.NoError(t, err)
			assert.True(t, res.IsError)
			text := resultText(t, res)
			assert.Contains(t, text, "failed")
			assert.NotContains(t, text, "secret detail")
			assert.Equal(t, string(mcp.OutcomeToolError), onlyCall(t, srv, agent).Outcome)
		})
	}
}

// args is a call's arguments for a probe tool: intent, request_id for the
// write, and extra.
func args(tool, extra string) string {
	if tool == "probe_write" {
		return `{"intent":"i","request_id":"r",` + extra + `}`
	}
	return `{"intent":"i",` + extra + `}`
}

// TestCallRows observes the one top-level row each tools/call that names a
// tool writes, with the fields that parsed, and that a call whose row
// cannot be written fails, returns no result and applies nothing.
//
// spec: MCP-028.one-row-per-attempt, MCP-028.outcomes, MCP-028.denied-and-malformed-recorded, MCP-028.unlogged-fails
func TestCallRows(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	var runs atomic.Int32
	tools := append(modeTools(&runs), (&contactTools{}).update("update_contact"))
	srv := mcptest.New(t, h, tools)

	assertRow := func(t *testing.T, agent *mcptest.Agent, row repository.MCPCall, tool string, outcome mcp.Outcome) {
		t.Helper()
		assert.Equal(t, agent.ID, row.AgentID)
		assert.Equal(t, agent.CredentialID, row.CredentialID)
		assert.Equal(t, tool, row.Tool)
		assert.Equal(t, string(outcome), row.Outcome)
		assert.Nil(t, row.ParentCallID)
		// Every row but an ok or replayed one says why the call failed.
		if outcome == mcp.OutcomeOK || outcome == mcp.OutcomeReplayed {
			assert.Nil(t, row.ErrorCode)
		} else if assert.NotNil(t, row.ErrorCode) {
			assert.NotEmpty(t, *row.ErrorCode)
		}
	}

	t.Run("a read ok", func(t *testing.T) {
		t.Parallel()
		agent := srv.Agent(t, "crm:read")
		_, err := callTool(t, agent.Session(t), "probe_read", `{"intent":"read it","text":"x"}`)
		require.NoError(t, err)
		row := onlyCall(t, srv, agent)
		assertRow(t, agent, row, "probe_read", mcp.OutcomeOK)
		assert.Equal(t, "read it", *row.Intent)
		assert.JSONEq(t, `{"intent":"read it","text":"x"}`, string(row.Arguments))
		assert.Nil(t, row.RequestID)
		assert.Len(t, row.ArgumentsSHA256, 32)
	})

	t.Run("a write ok", func(t *testing.T) {
		t.Parallel()
		agent := srv.Agent(t, "crm:read", "crm:write")
		res, err := callTool(t, agent.Session(t), "probe_write", `{"intent":"write it","request_id":"w-1","text":"x"}`)
		require.NoError(t, err)
		row := onlyCall(t, srv, agent)
		assertRow(t, agent, row, "probe_write", mcp.OutcomeOK)
		assert.Equal(t, "write it", *row.Intent)
		assert.Equal(t, "w-1", *row.RequestID)
		assert.JSONEq(t, `{"intent":"write it","request_id":"w-1","text":"x"}`, string(row.Arguments))
		assert.Len(t, row.ArgumentsSHA256, 32)
		assert.JSONEq(t, resultText(t, res), string(row.Result))
	})

	t.Run("a call's duration", func(t *testing.T) {
		t.Parallel()
		agent := srv.Agent(t, "crm:read", "crm:write")
		_, err := callTool(t, agent.Session(t), "probe_write", `{"intent":"write it","request_id":"w-1","mode":"slow"}`)
		require.NoError(t, err)
		row := onlyCall(t, srv, agent)
		assertRow(t, agent, row, "probe_write", mcp.OutcomeOK)
		assert.GreaterOrEqual(t, row.DurationMS, int32(slowCall.Milliseconds()))
	})

	t.Run("a tool_error", func(t *testing.T) {
		t.Parallel()
		agent := srv.Agent(t, "crm:read")
		_, err := callTool(t, agent.Session(t), "probe_read", `{"intent":"read it","mode":"tool_error"}`)
		require.NoError(t, err)
		row := onlyCall(t, srv, agent)
		assertRow(t, agent, row, "probe_read", mcp.OutcomeToolError)
		assert.Equal(t, "asked_to_fail", *row.ErrorCode)
		assert.Equal(t, "read it", *row.Intent)
	})

	t.Run("denied for a nonexistent tool", func(t *testing.T) {
		t.Parallel()
		agent := srv.Agent(t, "crm:read")
		_, err := callTool(t, agent.Session(t), "no_such_tool", `{"intent":"guess","request_id":"g"}`)
		require.Error(t, err)
		row := onlyCall(t, srv, agent)
		assertRow(t, agent, row, "no_such_tool", mcp.OutcomeDenied)
		assert.Equal(t, "guess", *row.Intent)
		assert.Equal(t, "g", *row.RequestID)
	})

	t.Run("denied for a forbidden tool", func(t *testing.T) {
		t.Parallel()
		agent := srv.Agent(t, "crm:read")
		_, err := callTool(t, agent.Session(t), "probe_write", `{"intent":"try","request_id":"t"}`)
		require.Error(t, err)
		row := onlyCall(t, srv, agent)
		assertRow(t, agent, row, "probe_write", mcp.OutcomeDenied)
		assert.Equal(t, "try", *row.Intent)
	})

	t.Run("malformed", func(t *testing.T) {
		t.Parallel()
		agent := srv.Agent(t, "crm:read")
		_, err := callTool(t, agent.Session(t), "probe_read", `{"intent":"bad","text":5}`)
		require.Error(t, err)
		row := onlyCall(t, srv, agent)
		assertRow(t, agent, row, "probe_read", mcp.OutcomeMalformed)
		assert.Equal(t, "bad", *row.Intent)
		assert.JSONEq(t, `{"intent":"bad","text":5}`, string(row.Arguments))
	})

	// A field missing, null or of another type is no value; a supplied empty
	// string is one.
	for _, tc := range []struct {
		name, tool string
		outcome    mcp.Outcome
	}{
		{"denied", "no_such_tool", mcp.OutcomeDenied},
		{"malformed", "probe_write", mcp.OutcomeMalformed},
	} {
		t.Run(tc.name+" with null intent and request_id", func(t *testing.T) {
			t.Parallel()
			agent := srv.Agent(t, "crm:read", "crm:write")
			_, err := callTool(t, agent.Session(t), tc.tool, `{"intent":null,"request_id":null}`)
			require.Error(t, err)
			row := onlyCall(t, srv, agent)
			assertRow(t, agent, row, tc.tool, tc.outcome)
			assert.Nil(t, row.Intent)
			assert.Nil(t, row.RequestID)
		})

		t.Run(tc.name+" with empty intent and request_id", func(t *testing.T) {
			t.Parallel()
			agent := srv.Agent(t, "crm:read", "crm:write")
			_, err := callTool(t, agent.Session(t), tc.tool, `{"intent":"","request_id":""}`)
			require.Error(t, err)
			row := onlyCall(t, srv, agent)
			assertRow(t, agent, row, tc.tool, tc.outcome)
			require.NotNil(t, row.Intent)
			assert.Empty(t, *row.Intent)
			require.NotNil(t, row.RequestID)
			assert.Empty(t, *row.RequestID)
		})
	}

	// The SDK decodes a tools/call's params before any method runs; a call
	// naming a tool whose params it cannot decode is still recorded, in the
	// order every call is checked.
	for _, tc := range []struct {
		name, tool, params string
		outcome            mcp.Outcome
	}{
		{"malformed params of a tool the caller may call", "probe_read", `"_meta":true`, mcp.OutcomeMalformed},
		{"malformed params of a forbidden tool", "probe_write", `"requestState":5`, mcp.OutcomeDenied},
		{"malformed params of a nonexistent tool", "no_such_tool", `"_meta":true`, mcp.OutcomeDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			agent := srv.Agent(t, "crm:read")
			resp := agent.Post(t, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tc.tool+
				`","arguments":{"intent":"try","request_id":"t"},`+tc.params+`}}`))
			answer := readAnswer(t, resp)
			assert.Nil(t, answer.Result)
			require.NotNil(t, answer.Error)

			row := onlyCall(t, srv, agent)
			assertRow(t, agent, row, tc.tool, tc.outcome)
			assert.Equal(t, "try", *row.Intent)
			assert.Equal(t, "t", *row.RequestID)
			assert.JSONEq(t, `{"intent":"try","request_id":"t"}`, string(row.Arguments))
		})
	}

	// Under protocol 2026-07-28 the SDK checks a call's _meta before any
	// method runs, and answers a call it refuses with HTTP 400. The call is
	// still recorded, and its answer is the SDK's.
	for _, tc := range []struct {
		name, tool string
		outcome    mcp.Outcome
	}{
		{"a 2026-07-28 call without client capabilities to a tool the caller may call", "probe_read", mcp.OutcomeMalformed},
		{"a 2026-07-28 call without client capabilities to a forbidden tool", "probe_write", mcp.OutcomeDenied},
		{"a 2026-07-28 call without client capabilities to a nonexistent tool", "no_such_tool", mcp.OutcomeDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			agent := srv.Agent(t, "crm:read")
			url := serveAs(t, h, mcp.Caller{AgentID: agent.ID, CredentialID: agent.CredentialID, Permissions: []mcp.Permission{mcp.PermissionCRMRead}}, tools)
			resp := post(t, url, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tc.tool+
				`","arguments":{"intent":"try","request_id":"t"},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`,
				http.Header{"Mcp-Protocol-Version": {"2026-07-28"}, "Mcp-Method": {"tools/call"}, "Mcp-Name": {tc.tool}})
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			answer := readAnswer(t, resp)
			assert.Nil(t, answer.Result)
			require.NotNil(t, answer.Error)
			assert.Equal(t, int64(jsonrpc.CodeInvalidParams), answer.Error.Code)

			row := onlyCall(t, srv, agent)
			assertRow(t, agent, row, tc.tool, tc.outcome)
			assert.Equal(t, "try", *row.Intent)
			assert.Equal(t, "t", *row.RequestID)
			assert.JSONEq(t, `{"intent":"try","request_id":"t"}`, string(row.Arguments))
		})
	}

	t.Run("params naming no tool", func(t *testing.T) {
		t.Parallel()
		agent := srv.Agent(t, "crm:read")
		resp := agent.Post(t, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":5,"arguments":{"intent":"try"},"_meta":true}}`))
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		assert.Empty(t, calls(t, srv, agent))
	})

	t.Run("a read whose call row fails to write", func(t *testing.T) {
		t.Parallel()
		agent := srv.Agent(t, "crm:read")
		var runs atomic.Int32
		session := unrecordable(t, h, agent, modeTools(&runs))
		res, err := callTool(t, session, "probe_read", `{"intent":"read it","text":"x"}`)
		assert.Nil(t, res)
		assert.Equal(t, int64(jsonrpc.CodeInternalError), rpcError(t, err).Code)
		assert.Equal(t, int32(1), runs.Load(), "the handler ran")
		assert.Empty(t, calls(t, srv, agent))
	})

	t.Run("a write whose call row fails to write", func(t *testing.T) {
		t.Parallel()
		agent := srv.Agent(t, "crm:read", "crm:write")
		contact := seedContact(t, h)
		name, _ := contactName(t, h, contact)
		session := unrecordable(t, h, agent, tools)
		res, err := callTool(t, session, "update_contact", `{"intent":"rename","request_id":"r","contact_id":"`+contact.String()+`","full_name":"Renamed Person"}`)
		assert.Nil(t, res)
		assert.Equal(t, int64(jsonrpc.CodeInternalError), rpcError(t, err).Code)
		after, _ := contactName(t, h, contact)
		assert.Equal(t, name, after, "none of the handler's writes remain")
		assert.Empty(t, calls(t, srv, agent))
	})
}

// unrecordable returns a session acting as the agent whose requests carry
// a Caller naming a credential that does not exist, so every call row they
// write fails the row's foreign key.
func unrecordable(t *testing.T, h *synthetic.Harness, agent *mcptest.Agent, tools []mcp.Tool) *sdkmcp.ClientSession {
	t.Helper()
	url := serveAs(t, h, mcp.Caller{
		AgentID:      agent.ID,
		CredentialID: uuid.New(),
		Permissions:  []mcp.Permission{mcp.PermissionCRMRead, mcp.PermissionCRMWrite},
	}, tools)
	session, err := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "mcpplatform", Version: "1"}, nil).
		Connect(t.Context(), &sdkmcp.StreamableClientTransport{Endpoint: url, DisableStandaloneSSE: true}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// serveAs serves mcp.NewHandler over tools, each request carrying caller,
// and returns the server's URL.
func serveAs(t *testing.T, h *synthetic.Harness, caller mcp.Caller, tools []mcp.Tool) string {
	t.Helper()
	handler := mcp.NewHandler(mcp.HandlerDeps{Database: h.Database(), Calls: repository.NewMCPRepository(h.Database())}, tools)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(mcp.WithCaller(r.Context(), caller)))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// TestUnreadableBody observes that a JSON-RPC body that cannot be read, or
// that exceeds the 1 MiB cap, names no tool: it writes no call row and is
// logged by the application logger.
//
// spec: MCP-028.one-row-per-attempt
//
//nolint:paralleltest // captures the process-wide logger with logger.SetOutput
func TestUnreadableBody(t *testing.T) {
	h := newHarness(t)
	srv := mcptest.New(t, h, []mcp.Tool{readTool("probe_read", mcp.RequiresPermission(mcp.PermissionCRMRead))})

	for _, tc := range []struct {
		name, body string
	}{
		{"a body that is not JSON-RPC", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"probe_read"`},
		{"a body over the cap", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"probe_read","arguments":{"intent":"i","text":"` +
			strings.Repeat("x", 1<<20) + `"}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := srv.Agent(t, "crm:read")
			var buf bytes.Buffer
			restore := logger.SetOutput(&buf)
			defer restore()
			resp := agent.Post(t, []byte(tc.body))
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			restore()

			assert.GreaterOrEqual(t, resp.StatusCode, http.StatusBadRequest)
			assert.Empty(t, calls(t, srv, agent))
			assert.Contains(t, buf.String(), agent.ID.String())
		})
	}
}

// TestNoCaller observes that mcp.NewHandler refuses a request that carries
// no mcp.Caller with 401, before any MCP method runs, and writes no row.
func TestNoCaller(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	handler := mcp.NewHandler(mcp.HandlerDeps{Database: h.Database(), Calls: repository.NewMCPRepository(h.Database())},
		[]mcp.Tool{readTool("probe_read", mcp.RequiresPermission(mcp.PermissionCRMRead))})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	status := func(body string) int {
		resp := post(t, server.URL, body, nil)
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	t.Run("a tools/list request with no mcp.Caller", func(t *testing.T) {
		assert.Equal(t, http.StatusUnauthorized, status(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	})

	t.Run("a tools/call request with no mcp.Caller", func(t *testing.T) {
		assert.Equal(t, http.StatusUnauthorized, status(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"probe_read","arguments":{"intent":"i"}}}`))
		rows, err := repository.NewMCPRepository(h.Database()).ListCalls(t.Context(), repository.MCPCallFilter{Limit: 1})
		require.NoError(t, err)
		assert.Empty(t, rows, "no call row in the test's database")
	})
}
