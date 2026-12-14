//go:build integration_testdb

package mcpplatform

import (
	"context"
	"testing"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/tests/mcptest"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type pageInput struct {
	mcp.Call
	mcp.PageInput
}

type pageOutput struct {
	Size int `json:"size"`
}

// TestPageLimit observes the page size a list tool applies for each limit
// its schema admits, whatever the limit's JSON spelling: 10 when absent, the
// limit up to 25, and 25 above it. A limit below 1 fails the schema
// (MCP-008, the page size clamped by the tool).
//
// TODO: cite MCP-008 in a spec marker once spec/mcp.yaml marks MCP-008 current;
// spec-coverage refuses a citation of a proposed behavior.
func TestPageLimit(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	srv := mcptest.New(t, h, []mcp.Tool{
		mcp.Read("list_probe", "List.", mcp.RequiresPermission(mcp.PermissionCRMRead),
			func(_ context.Context, _ mcp.ReadEnv, in pageInput) (pageOutput, error) {
				return pageOutput{Size: in.Size()}, nil
			}),
	})

	for _, tc := range []struct {
		name, limit string
		size        string
	}{
		{"no limit", ``, `{"size":10}`},
		{"a limit within the bounds", `,"limit":7`, `{"size":7}`},
		{"a limit above 25", `,"limit":30`, `{"size":25}`},
		{"a limit above 25 with a fraction part", `,"limit":30.0`, `{"size":25}`},
		{"a limit above 25 with an exponent", `,"limit":3e1`, `{"size":25}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			agent := srv.Agent(t, "crm:read")
			res := postCall(t, agent, "list_probe", `{"intent":"list"`+tc.limit+`}`)
			require.False(t, res.IsError, resultText(t, res))
			assert.JSONEq(t, tc.size, resultText(t, res))
		})
	}

	t.Run("a limit below 1", func(t *testing.T) {
		t.Parallel()
		agent := srv.Agent(t, "crm:read")
		_, err := callTool(t, agent.Session(t), "list_probe", `{"intent":"list","limit":0}`)
		assert.Equal(t, int64(jsonrpc.CodeInvalidParams), rpcError(t, err).Code)
		assert.Equal(t, string(mcp.OutcomeMalformed), onlyCall(t, srv, agent).Outcome)
	})
}
