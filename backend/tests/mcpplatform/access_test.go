//go:build integration_testdb

package mcpplatform

import (
	"slices"
	"strings"
	"testing"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/tests/mcptest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// accessRow is one row of the access table: a stored grant set and the
// effective set it gives.
type accessRow struct {
	name      string
	stored    []string
	effective []mcp.Permission
}

const (
	r = mcp.PermissionCRMRead
	w = mcp.PermissionCRMWrite
	s = mcp.PermissionResearchSubmit
	m = mcp.PermissionMessagesRead
	c = mcp.PermissionCallsRead
)

// accessTable is the access table's rows (models, section 1.3): each valid
// set of MCP-004, each invalid set, which grants nothing, and each unknown
// string, which grants and breaks nothing.
var accessTable = []accessRow{
	{"V1 empty", nil, nil},
	{"V2 calls:read", []string{"calls:read"}, []mcp.Permission{c}},
	{"V3 research:submit", []string{"research:submit"}, []mcp.Permission{s}},
	{"V4 crm:read", []string{"crm:read"}, []mcp.Permission{r}},
	{"V5 read and write", []string{"crm:read", "crm:write"}, []mcp.Permission{r, w}},
	{"V6 read and messages", []string{"crm:read", "messages:read"}, []mcp.Permission{r, m}},
	{"V7 read, write and messages", []string{"crm:read", "crm:write", "messages:read"}, []mcp.Permission{r, w, m}},
	{"V8 read and calls", []string{"crm:read", "calls:read"}, []mcp.Permission{r, c}},
	{"V9 read, write and calls", []string{"crm:read", "crm:write", "calls:read"}, []mcp.Permission{r, w, c}},
	{"V10 read, messages and calls", []string{"crm:read", "messages:read", "calls:read"}, []mcp.Permission{r, m, c}},
	{"V11 read, write, messages and calls", []string{"crm:read", "crm:write", "messages:read", "calls:read"}, []mcp.Permission{r, w, m, c}},
	{"I1 write without read", []string{"crm:write"}, nil},
	{"I2 messages without read", []string{"messages:read"}, nil},
	{"I3 write and messages without read", []string{"crm:write", "messages:read"}, nil},
	{"I4 write and calls without read", []string{"crm:write", "calls:read"}, nil},
	{"I5 research beside calls", []string{"research:submit", "calls:read"}, nil},
	{"I6 research beside read", []string{"research:submit", "crm:read"}, nil},
	{"I7 research beside read and write", []string{"research:submit", "crm:read", "crm:write"}, nil},
	{"U1 unknown beside read and write", []string{"crm:read", "crm:write", "crm:admin"}, []mcp.Permission{r, w}},
	{"U2 unknown beside research", []string{"research:submit", "crm:admin"}, []mcp.Permission{s}},
	{"U3 unknown alone", []string{"crm:admin"}, nil},
	{"U4 unknown beside write without read", []string{"crm:write", "crm:admin"}, nil},
}

// TestAccessPolicies observes that a caller lists and can call a tool
// exactly when the tool's policy admits its effective set: a tool requiring
// one of the five permissions, an AnyAgent tool, and batch over batchable
// tools requiring crm:write and research:submit. A forbidden tool answers as
// a nonexistent one does.
//
// The test driver computes each caller's effective set itself, so the
// server's handling of a stored invalid set, its log included, is
// TestStoredGrantSets' (tests/mcpserver).
//
// spec: MCP-005
func TestAccessPolicies(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	requiring := map[string]mcp.Permission{
		"read_crm":      r,
		"read_write":    w,
		"read_research": s,
		"read_messages": m,
		"read_calls":    c,
	}
	tools := []mcp.Tool{writeTool("feedback", mcp.AnyAgent())}
	for name, p := range requiring {
		tools = append(tools, readTool(name, mcp.RequiresPermission(p)))
	}
	tools = append(tools,
		writeTool("write_crm", mcp.RequiresPermission(w)),
		writeTool("write_research", mcp.RequiresPermission(s)),
	)
	srv := mcptest.New(t, h, tools)

	for _, row := range accessTable {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			agent := srv.Agent(t, row.stored...)
			session := agent.Session(t)
			holds := func(p mcp.Permission) bool { return slices.Contains(row.effective, p) }

			admitted := map[string]bool{"feedback": true, "batch": holds(w) || holds(s), "write_crm": holds(w), "write_research": holds(s)}
			for name, p := range requiring {
				admitted[name] = holds(p)
			}
			var want []string
			for name, ok := range admitted {
				if ok {
					want = append(want, name)
				}
			}
			assert.ElementsMatch(t, want, toolNames(t, session))

			_, err := callTool(t, session, "no_such_tool", `{"intent":"probe"}`)
			unknown := rpcError(t, err)
			for name, ok := range admitted {
				args := `{"intent":"probe","request_id":"` + name + `"}`
				if strings.HasPrefix(name, "read_") {
					args = `{"intent":"probe"}`
				}
				if name == "batch" {
					op := "write_crm"
					if !holds(w) {
						op = "write_research"
					}
					args = `{"intent":"probe","request_id":"batch","operations":[{"tool":"` + op + `","arguments":{}}]}`
				}
				res, err := callTool(t, session, name, args)
				if ok {
					require.NoError(t, err, name)
					assert.False(t, res.IsError, name)
					continue
				}
				forbidden := rpcError(t, err)
				assert.Equal(t, unknown.Code, forbidden.Code, name)
				assert.Equal(t, strings.ReplaceAll(unknown.Message, "no_such_tool", name), forbidden.Message, name)
			}
		})
	}

	t.Run("batch is absent for calls:read alone and for crm:read alone", func(t *testing.T) {
		t.Parallel()
		for _, grants := range [][]string{{"calls:read"}, {"crm:read"}} {
			assert.NotContains(t, toolNames(t, srv.Agent(t, grants...).Session(t)), "batch", grants)
		}
	})

	t.Run("a registry with no batchable tool lists no batch", func(t *testing.T) {
		t.Parallel()
		noBatchable := mcptest.New(t, h, []mcp.Tool{
			readTool("read_crm", mcp.RequiresPermission(r)),
			readTool("read_write", mcp.RequiresPermission(w)),
			writeTool("feedback", mcp.AnyAgent()),
		})
		agent := noBatchable.Agent(t, "crm:read", "crm:write", "calls:read")
		assert.ElementsMatch(t, []string{"read_crm", "read_write", "feedback"}, toolNames(t, agent.Session(t)))
	})

	t.Run("a forbidden tool called with input failing its schema is denied", func(t *testing.T) {
		t.Parallel()
		agent := srv.Agent(t, "crm:read")
		session := agent.Session(t)
		_, err := callTool(t, session, "no_such_tool", `{"intent":7,"extra":true}`)
		unknown := rpcError(t, err)
		_, err = callTool(t, session, "write_crm", `{"intent":7,"extra":true}`)
		forbidden := rpcError(t, err)
		assert.Equal(t, unknown.Code, forbidden.Code)
		assert.Equal(t, strings.ReplaceAll(unknown.Message, "no_such_tool", "write_crm"), forbidden.Message)

		rows := calls(t, srv, agent)
		require.Len(t, rows, 2)
		for _, row := range rows {
			assert.Equal(t, string(mcp.OutcomeDenied), row.Outcome, row.Tool)
		}
	})
}
