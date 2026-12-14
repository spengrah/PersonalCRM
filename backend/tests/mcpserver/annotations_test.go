//go:build integration_testdb

package mcpserver

import (
	"testing"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpserver"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// annotation is what a tool's annotations say about it.
type annotation int

const (
	readOnly    annotation = iota // readOnlyHint
	additive                      // destructiveHint false
	destructive                   // destructiveHint true
)

// wantAnnotations is the MCP arc's table of tools and their annotations: a
// read tool is read-only, a tool that only adds is not destructive, and a
// tool that can overwrite a stored value, and batch, is destructive.
var wantAnnotations = map[string]annotation{
	"search_contacts":   readOnly,
	"get_contact":       readOnly,
	"list_calls":        readOnly,
	"get_call":          readOnly,
	"list_facts":        readOnly,
	"list_proposals":    readOnly,
	"list_notes":        readOnly,
	"get_note":          readOnly,
	"list_interactions": readOnly,
	"get_holiday_cards": readOnly,

	"create_contact":     additive,
	"add_contact_method": additive,
	"send_feedback":      additive,
	"add_note":           additive,
	"append_to_notepad":  additive,
	"log_interaction":    additive,
	"submit_research":    additive,

	"update_contact":        destructive,
	"update_contact_method": destructive,
	"batch":                 destructive,
	"assert_fact":           destructive,
	"review_proposal":       destructive,
	"set_mailing_address":   destructive,
	"create_household":      destructive,
	"update_household":      destructive,
	"set_holiday_card":      destructive,
}

// TestToolAnnotations observes, for every tool of the registry
// mcpserver.Tools assembles, the annotations tools/list gives it. Two
// agents, one holding every permission research:submit admits beside it and
// one holding research:submit, list the whole registry between them.
//
// spec: MCP-037.read-only-hint, MCP-037.additive-not-destructive, MCP-037.overwrite-destructive
func TestToolAnnotations(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	writer := f.agent(t, string(mcp.PermissionCRMRead), string(mcp.PermissionCRMWrite), string(mcp.PermissionMessagesRead), string(mcp.PermissionCallsRead))
	researcher := f.agent(t, string(mcp.PermissionResearchSubmit))

	listed := map[string]bool{}
	for _, a := range []*agent{writer, researcher} {
		tools, err := f.session(t, a.token).ListTools(t.Context(), nil)
		require.NoError(t, err)
		for _, tool := range tools.Tools {
			listed[tool.Name] = true
			want, ok := wantAnnotations[tool.Name]
			if !assert.True(t, ok, "%s is in the table", tool.Name) {
				continue
			}
			require.NotNil(t, tool.Annotations, tool.Name)
			switch want {
			case readOnly:
				assert.True(t, tool.Annotations.ReadOnlyHint, "%s carries readOnlyHint", tool.Name)
			case additive, destructive:
				assert.False(t, tool.Annotations.ReadOnlyHint, "%s carries no readOnlyHint", tool.Name)
				if assert.NotNil(t, tool.Annotations.DestructiveHint, "%s carries destructiveHint", tool.Name) {
					assert.Equal(t, want == destructive, *tool.Annotations.DestructiveHint, "%s destructiveHint", tool.Name)
				}
			}
		}
	}
	for _, d := range mcp.Declarations(mcpserver.Tools(f.deps)) {
		assert.True(t, listed[d.Name], "%s was listed", d.Name)
	}
	for name := range wantAnnotations {
		assert.True(t, listed[name], "%s, in the table, was listed", name)
	}
}
