//go:build integration_testdb

package mcpserver

import (
	"testing"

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
	"search_contacts":          readOnly,
	"get_contact":              readOnly,
	"list_contacts":            readOnly,
	"list_birthdays":           readOnly,
	"list_calls":               readOnly,
	"get_call":                 readOnly,
	"list_facts":               readOnly,
	"find_contacts_by_fact":    readOnly,
	"list_proposals":           readOnly,
	"list_notes":               readOnly,
	"get_note":                 readOnly,
	"list_interactions":        readOnly,
	"list_recent_interactions": readOnly,
	"get_holiday_cards":        readOnly,
	"list_holiday_cards":       readOnly,
	"export_holiday_cards":     readOnly,
	"search_households":        readOnly,
	"list_import_candidates":   readOnly,

	"create_contact":     additive,
	"add_contact_method": additive,
	"send_feedback":      additive,
	"add_note":           additive,
	"append_to_notepad":  additive,
	"log_interaction":    additive,
	"submit_research":    additive,

	"update_contact":        destructive,
	"skip_cycle":            destructive,
	"undo_skip":             destructive,
	"update_contact_method": destructive,
	"batch":                 destructive,
	"assert_fact":           destructive,
	"review_proposal":       destructive,
	"set_mailing_address":   destructive,
	"create_household":      destructive,
	"update_household":      destructive,
	"set_holiday_card":      destructive,
	"mark_all_cards_sent":   destructive,
	"revert_call":           destructive,
}

// TestToolAnnotations observes, for every tool of the registry
// mcpserver.Tools assembles, the annotations tools/list gives it, and that
// the registry and the table name the same tools.
//
// spec: MCP-037.read-only-hint, MCP-037.additive-not-destructive, MCP-037.overwrite-destructive
func TestToolAnnotations(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	listed := map[string]bool{}
	for _, tool := range everyTool(t, f) {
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
	for name := range wantAnnotations {
		assert.True(t, listed[name], "%s, in the table, was listed", name)
	}
}
