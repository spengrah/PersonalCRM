//go:build integration_testdb

package mcpagent

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestListCallsFilters observes each filter list_calls takes selecting
// exactly the calls it names, and a filter on any other field refused by
// the schema.
func TestListCallsFilters(t *testing.T) {
	t.Parallel()
	_, srv := newServer(t)
	a, b, reader := srv.Agent(t), srv.Agent(t, "calls:read"), srv.Agent(t, "calls:read")
	labels := map[uuid.UUID]string{a.ID: "a", b.ID: "b", reader.ID: "reader"}

	aSession := a.Session(t)
	callTool(t, aSession, "send_feedback", `{"intent":"report","request_id":"a-1","text":"A gap."}`)
	_, err := aSession.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "no_such_tool", Arguments: json.RawMessage(`{"intent":"try"}`)})
	require.Error(t, err)
	bSession := b.Session(t)
	callTool(t, bSession, "send_feedback", `{"intent":"report","request_id":"b-1","text":"Another gap."}`)
	callTool(t, bSession, "list_calls", `{"intent":"look"}`)

	session := reader.Session(t)
	// listed names each call of a page by its agent, tool and outcome. It
	// leaves out the reader's own calls, which each case adds to.
	listed := func(t *testing.T, filter string) []string {
		t.Helper()
		var out []string
		for _, item := range listCalls(t, session, `{"intent":"audit","limit":25`+filter+`}`).Items {
			if item.AgentID == reader.ID {
				continue
			}
			key := labels[item.AgentID] + ":" + item.Tool.Text + ":" + item.Outcome
			if !slices.Contains(out, key) {
				out = append(out, key)
			}
		}
		slices.Sort(out)
		return out
	}

	cases := []struct {
		name, filter string
		want         []string
	}{
		{"agent", `,"agent_id":"` + a.ID.String() + `"`, []string{"a:no_such_tool:denied", "a:send_feedback:ok"}},
		{"tool", `,"tool":"send_feedback"`, []string{"a:send_feedback:ok", "b:send_feedback:ok"}},
		{"outcome", `,"outcome":"denied"`, []string{"a:no_such_tool:denied"}},
		{"feedback", `,"feedback":true`, []string{"a:send_feedback:ok", "b:send_feedback:ok"}},
		{"not feedback", `,"feedback":false`, []string{"a:no_such_tool:denied", "b:list_calls:ok"}},
		{"agent and feedback", `,"agent_id":"` + b.ID.String() + `","feedback":true`, []string{"b:send_feedback:ok"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// spec: MCP-030.list-filters
			assert.Equal(t, tc.want, listed(t, tc.filter))
		})
	}

	t.Run("a filter on another field", func(t *testing.T) {
		// spec: MCP-030.list-filters
		_, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
			Name: "list_calls", Arguments: json.RawMessage(`{"intent":"audit","intent_contains":"report"}`),
		})
		var rpcErr *jsonrpc.Error
		require.ErrorAs(t, err, &rpcErr)
		assert.EqualValues(t, jsonrpc.CodeInvalidParams, rpcErr.Code)
	})
}

// TestListCallsPages observes list_calls' pages: 10 calls when no limit is
// given, at most 25 for any limit, and a cursor that continues by
// (created_at, id), so calls sharing one created_at are each returned once,
// newest first. These are MCP-008's page limits and order, which
// spec/mcp.yaml marks proposed, so no subtest carries a spec marker.
func TestListCallsPages(t *testing.T) {
	t.Parallel()
	h, srv := newServer(t)
	agent := srv.Agent(t)
	// Rows inserted in one transaction share its created_at.
	tx, err := h.Database().Pool.Begin(t.Context())
	require.NoError(t, err)
	var stored []uuid.UUID
	for range 30 {
		id := uuid.New()
		require.NoError(t, srv.Calls().InsertCallTx(t.Context(), tx, repository.MCPCall{
			ID: id, AgentID: agent.ID, CredentialID: agent.CredentialID, Tool: "send_feedback", Outcome: "ok",
		}))
		stored = append(stored, id)
	}
	require.NoError(t, tx.Commit(t.Context()))
	// Newest first is created_at descending, then id descending.
	slices.SortFunc(stored, func(x, y uuid.UUID) int { return -bytes.Compare(x[:], y[:]) })

	session := srv.Agent(t, "calls:read").Session(t)
	filter := `"intent":"audit","agent_id":"` + agent.ID.String() + `"`

	t.Run("no limit", func(t *testing.T) {
		page := listCalls(t, session, `{`+filter+`}`)
		assert.Len(t, page.Items, 10)
		assert.NotEmpty(t, page.NextCursor)
	})

	t.Run("a limit of 30", func(t *testing.T) {
		page := listCalls(t, session, `{`+filter+`,"limit":30}`)
		assert.Len(t, page.Items, 25)
		assert.NotEmpty(t, page.NextCursor)
	})

	t.Run("calls sharing one created_at, paged by cursor", func(t *testing.T) {
		var got []uuid.UUID
		cursor := ""
		for pages := 0; pages < 10; pages++ {
			args := `{` + filter + `,"limit":7`
			if cursor != "" {
				args += `,"cursor":"` + cursor + `"`
			}
			page := listCalls(t, session, args+`}`)
			for _, item := range page.Items {
				got = append(got, item.ID)
			}
			if cursor = page.NextCursor; cursor == "" {
				break
			}
		}
		assert.Equal(t, stored, got)
	})
}

// TestListCallsItems observes each listed call carrying its stored id, agent
// id, tool, intent, request id, arguments, result, outcome and time, newest
// first across calls with distinct times, with a result over 2,000
// characters cut and flagged (MCP-008's order and truncation, which spec/mcp.yaml
// marks proposed, so the test carries no spec marker).
func TestListCallsItems(t *testing.T) {
	t.Parallel()
	_, srv := newServer(t, overwriteTool())
	reader := srv.Agent(t, "calls:read").Session(t)
	agent := srv.Agent(t, "crm:read", "crm:write")
	session := agent.Session(t)
	contact := uuid.New().String()
	long := strings.Repeat("é", 2500)
	// Each call runs in its own transaction, so each gets its own created_at.
	for i, current := range []string{"B", "C", long} {
		callTool(t, session, "overwrite", `{"intent":"rename","request_id":"ow-`+strconv.Itoa(i+1)+
			`","contact_id":"`+contact+`","previous":"A","current":"`+current+`"}`)
	}

	page := listCalls(t, reader, `{"intent":"audit","agent_id":"`+agent.ID.String()+`"}`)
	require.Len(t, page.Items, 3)
	var order []string
	for i, item := range page.Items {
		stored, err := srv.Calls().GetCall(t.Context(), item.ID)
		require.NoError(t, err, "listed id %s is a stored call", item.ID)
		c := stored.Call
		require.NotNil(t, c.Intent)
		require.NotNil(t, c.RequestID)
		order = append(order, *c.RequestID)

		assert.Equal(t, agent.ID, item.AgentID)
		assert.Equal(t, mcp.Text{Text: "overwrite"}, item.Tool)
		assert.Equal(t, &mcp.Text{Text: "rename"}, item.Intent)
		assert.Equal(t, &mcp.Text{Text: *c.RequestID}, item.RequestID)
		assert.Equal(t, "ok", item.Outcome)
		assert.True(t, c.CreatedAt.Equal(item.CreatedAt), "listed time %s is the stored %s", item.CreatedAt, c.CreatedAt)
		if i > 0 {
			assert.True(t, item.CreatedAt.Before(page.Items[i-1].CreatedAt), "newest first")
		}

		require.NotNil(t, item.Arguments)
		require.NotNil(t, item.Result)
		if *c.RequestID != "ow-3" {
			assert.Equal(t, &mcp.Text{Text: string(c.Arguments)}, item.Arguments)
			assert.Equal(t, &mcp.Text{Text: string(c.Result)}, item.Result)
			continue
		}
		for _, text := range []struct {
			listed *mcp.Text
			stored string
		}{{item.Arguments, string(c.Arguments)}, {item.Result, string(c.Result)}} {
			assert.True(t, text.listed.Truncated)
			assert.Equal(t, 2000, utf8.RuneCountInString(text.listed.Text))
			assert.True(t, strings.HasPrefix(text.stored, text.listed.Text), "the cut text begins the stored text")
		}
		var result overwriteOutput
		require.NoError(t, json.Unmarshal(c.Result, &result))
		assert.Equal(t, long, result.Current, "the stored result is the tool's result")
	}
	assert.Equal(t, []string{"ow-3", "ow-2", "ow-1"}, order)
}

// TestListCallsTruncatesLongText observes every list_calls field that can
// exceed 2,000 characters cut to 2,000 and flagged, whatever outcome kept
// it, and get_call returning it whole. The cut is MCP-008's truncation of
// list text, which spec/mcp.yaml marks proposed, so only the whole read
// carries a marker.
func TestListCallsTruncatesLongText(t *testing.T) {
	t.Parallel()
	_, srv := newServer(t)
	reader := srv.Agent(t, "calls:read").Session(t)
	long := strings.Repeat("é", 2500)
	cut := &mcp.Text{Text: strings.Repeat("é", 2000), Truncated: true}

	// only returns the agent's one call, as list_calls and get_call return
	// it.
	only := func(t *testing.T, agent *mcptest.Agent) (listedCall, gotCall) {
		t.Helper()
		page := listCalls(t, reader, `{"intent":"audit","agent_id":"`+agent.ID.String()+`"}`)
		require.Len(t, page.Items, 1)
		return page.Items[0], getCall(t, reader, page.Items[0].ID)
	}

	t.Run("arguments over 2,000 characters", func(t *testing.T) {
		// spec: MCP-030.get-whole
		agent := srv.Agent(t)
		callTool(t, agent.Session(t), "send_feedback", `{"intent":"report","request_id":"long-1","text":"`+long+`"}`)
		item, whole := only(t, agent)
		require.NotNil(t, item.Arguments)
		assert.True(t, item.Arguments.Truncated)
		assert.Equal(t, 2000, utf8.RuneCountInString(item.Arguments.Text))
		assert.JSONEq(t, `{"intent":"report","request_id":"long-1","text":"`+long+`"}`, string(whole.Arguments))
	})

	t.Run("a malformed call's intent over 2,000 characters", func(t *testing.T) {
		// spec: MCP-030.get-whole
		agent := srv.Agent(t)
		_, err := agent.Session(t).CallTool(t.Context(), &sdkmcp.CallToolParams{
			Name: "send_feedback", Arguments: json.RawMessage(`{"intent":"` + long + `","request_id":"long-2","text":"x"}`),
		})
		require.Error(t, err)
		item, whole := only(t, agent)
		assert.Equal(t, "malformed", item.Outcome)
		assert.Equal(t, cut, item.Intent)
		require.NotNil(t, whole.Intent)
		assert.Equal(t, long, *whole.Intent)
	})

	t.Run("a denied call's tool name over 2,000 characters", func(t *testing.T) {
		agent := srv.Agent(t)
		_, err := agent.Session(t).CallTool(t.Context(), &sdkmcp.CallToolParams{
			Name: long, Arguments: json.RawMessage(`{"intent":"try"}`),
		})
		require.Error(t, err)
		item, _ := only(t, agent)
		assert.Equal(t, "denied", item.Outcome)
		assert.Equal(t, *cut, item.Tool)
	})
}
