//go:build integration_testdb

package mcpserver

import (
	"encoding/json"
	"testing"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// clearing is what an agent sends to remove a contact's method or clear its
// primary: the method named, an empty value, false for every primary flag
// and an empty method list. Each tool receives the arguments its input
// schema declares.
func clearing(contactID, methodID uuid.UUID) map[string]any {
	return map[string]any{
		"intent":       "probe",
		"request_id":   uuid.NewString(),
		"contact_id":   contactID,
		"method_id":    methodID,
		"value":        "",
		"primary":      false,
		"is_primary":   false,
		"make_primary": false,
		"methods":      []any{},
	}
}

// declared keeps the arguments the tool's input schema declares.
func declared(t *testing.T, tool *sdkmcp.Tool, args map[string]any) map[string]any {
	t.Helper()
	schema, ok := tool.InputSchema.(map[string]any)
	require.True(t, ok, tool.Name)
	properties, _ := schema["properties"].(map[string]any)
	out := map[string]any{}
	for name, value := range args {
		if _, ok := properties[name]; ok {
			out[name] = value
		}
	}
	return out
}

// methodState is what the test compares of a stored method.
type methodState struct {
	ID        uuid.UUID
	Value     string
	IsPrimary bool
}

func (f *fixture) methods(t *testing.T, contactID uuid.UUID) []methodState {
	t.Helper()
	c, err := f.h.ContactService().GetContact(t.Context(), contactID)
	require.NoError(t, err)
	out := make([]methodState, 0, len(c.Methods))
	for _, m := range c.Methods {
		out = append(out, methodState{ID: m.ID, Value: m.Value, IsPrimary: m.IsPrimary})
	}
	return out
}

// TestNoToolRemovesAMethod observes, for every tool of the registry
// mcpserver.Tools assembles, that a call asking it to remove a contact's
// method or clear its primary leaves every method and the primary as they
// were. Two agents, one holding every permission research:submit admits
// beside it and one holding research:submit, list the whole registry
// between them.
//
// spec: MCP-015.no-removal
func TestNoToolRemovesAMethod(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	writer := f.agent(t, string(mcp.PermissionCRMRead), string(mcp.PermissionCRMWrite), string(mcp.PermissionMessagesRead), string(mcp.PermissionCallsRead))

	res, err := callTool(t, f.session(t, writer.token), "create_contact", `{"intent":"seed","request_id":"`+uuid.NewString()+`","full_name":"Probe Contact","methods":[`+
		`{"type":"`+string(repository.ContactMethodEmail)+`","value":"first-`+uuid.NewString()[:8]+`@example.com","is_primary":true},`+
		`{"type":"`+string(repository.ContactMethodEmail)+`","value":"second-`+uuid.NewString()[:8]+`@example.com"}]}`)
	require.NoError(t, err)
	require.False(t, res.IsError, resultText(t, res))
	var created struct {
		ID uuid.UUID `json:"id"`
	}
	require.NoError(t, json.Unmarshal([]byte(resultText(t, res)), &created))
	before := f.methods(t, created.ID)
	require.Len(t, before, 2)
	require.True(t, before[0].IsPrimary != before[1].IsPrimary, "one of the two methods is primary: %+v", before)

	argSets := make([]map[string]any, len(before))
	for i, m := range before {
		argSets[i] = clearing(created.ID, m.ID)
	}
	callEveryTool(t, f, argSets, func(tool string, args map[string]any) {
		require.ElementsMatch(t, before, f.methods(t, created.ID), "%s on method %s", tool, args["method_id"])
	})
}
