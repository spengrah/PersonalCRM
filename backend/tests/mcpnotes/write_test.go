//go:build integration_testdb

package mcpnotes

import (
	"strings"
	"testing"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAddNote observes add_note inserting a note in category note that names
// the call that wrote it, and leaving the notepad as it was.
func TestAddNote(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	f.saveNotepad(t, c.ID, "Notepad before the agent's note")
	before := f.notepad(t, c.ID)

	// spec: MCP-016.inserts-note-category, MCP-016.notepad-untouched
	id := f.addNote(t, c.ID, "  Met at the conference  ")
	call := f.LastCall(t)
	require.Equal(t, "add_note", call.Tool)

	stored, err := f.h.Database().Queries.GetNote(f.ctx, id)
	require.NoError(t, err)
	assert.Equal(t, c.ID, stored.ContactID)
	assert.Equal(t, "Met at the conference", stored.Body)
	require.NotNil(t, stored.Category)
	assert.Equal(t, string(repository.NoteCategoryNote), *stored.Category)
	require.NotNil(t, stored.SourceRef)
	assert.Equal(t, mcp.SourceRef(call.ID), *stored.SourceRef)

	after := f.notepad(t, c.ID)
	assert.Equal(t, before.ID, after.ID)
	assert.Equal(t, before.Body, after.Body)
	assert.Equal(t, before.UpdatedAt, after.UpdatedAt)
}

// appendArgs is append_to_notepad's arguments for the contact and text.
func appendArgs(contactID uuid.UUID, text string) string {
	return `{"intent":"keep the notepad current","request_id":"` + uuid.NewString() + `","contact_id":"` + contactID.String() + `","text":` + mcptest.JSONString(text) + `}`
}

// TestAppendToNotepad observes append_to_notepad adding a paragraph to the
// notepad, creating one when the contact has none, keeping an edit saved
// since the agent read it, and refusing empty and oversize appends.
func TestAppendToNotepad(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("append to an existing notepad", func(t *testing.T) {
		// spec: MCP-034.appends-paragraph
		c := f.seed(t)
		f.saveNotepad(t, c.ID, "First paragraph")
		before := f.notepad(t, c.ID)

		f.OK(t, "append_to_notepad", appendArgs(c.ID, "Second paragraph"), &struct{}{})
		after := f.notepad(t, c.ID)
		assert.Equal(t, before.ID, after.ID)
		assert.Equal(t, "First paragraph\n\nSecond paragraph", after.Body)
	})

	t.Run("append with no notepad", func(t *testing.T) {
		// spec: MCP-034.appends-paragraph
		c := f.seed(t)
		require.Nil(t, f.notepad(t, c.ID))

		f.OK(t, "append_to_notepad", appendArgs(c.ID, "The only paragraph"), &struct{}{})
		after := f.notepad(t, c.ID)
		require.NotNil(t, after)
		assert.Equal(t, "The only paragraph", after.Body)
	})

	t.Run("a GUI save of the notepad between the agent's read and its append", func(t *testing.T) {
		// spec: MCP-034.no-lost-update
		c := f.seed(t)
		f.saveNotepad(t, c.ID, "What the agent read")
		var page notePage
		f.OK(t, "list_notes", `{"intent":"read the notepad","contact_id":"`+c.ID.String()+`"}`, &page)
		require.Len(t, page.Items, 1)
		require.Equal(t, "What the agent read", page.Items[0].Body.Text)
		f.saveNotepad(t, c.ID, "What Spencer saved since")

		f.OK(t, "append_to_notepad", appendArgs(c.ID, "The agent's paragraph"), &struct{}{})
		assert.Equal(t, "What Spencer saved since\n\nThe agent's paragraph", f.notepad(t, c.ID).Body)
	})

	t.Run("whitespace-only text", func(t *testing.T) {
		// spec: MCP-034.refuses-empty-and-oversize
		c := f.seed(t)
		f.saveNotepad(t, c.ID, "Unchanged")

		f.Refused(t, "append_to_notepad", appendArgs(c.ID, " \n\t "))
		assert.Equal(t, "Unchanged", f.notepad(t, c.ID).Body)
	})

	t.Run("an append reaching exactly 50,000 characters", func(t *testing.T) {
		// spec: MCP-034.refuses-empty-and-oversize
		c := f.seed(t)
		f.saveNotepad(t, c.ID, "start")
		text := strings.Repeat("é", 50000-len("start")-2)

		f.OK(t, "append_to_notepad", appendArgs(c.ID, text), &struct{}{})
		assert.Equal(t, "start\n\n"+text, f.notepad(t, c.ID).Body)
	})

	t.Run("an append passing 50,000 characters", func(t *testing.T) {
		// spec: MCP-034.refuses-empty-and-oversize
		c := f.seed(t)
		f.saveNotepad(t, c.ID, "start")
		before := f.notepad(t, c.ID)

		text := f.Refused(t, "append_to_notepad", appendArgs(c.ID, strings.Repeat("é", 50000-len("start")-1)))
		assert.Contains(t, text, "add_note")
		after := f.notepad(t, c.ID)
		assert.Equal(t, before.Body, after.Body)
		assert.Equal(t, before.UpdatedAt, after.UpdatedAt)
	})

	t.Run("an append passing 50,000 characters with no notepad", func(t *testing.T) {
		// spec: MCP-034.refuses-empty-and-oversize
		c := f.seed(t)

		f.Refused(t, "append_to_notepad", appendArgs(c.ID, strings.Repeat("é", 50001)))
		assert.Nil(t, f.notepad(t, c.ID))
	})
}
