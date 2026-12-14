//go:build integration_testdb

package mcpnotes

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestListNotes observes list_notes returning a contact's notes of every
// category newest first, the notepad marked, and get_note one note whole.
func TestListNotes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("the notepad the GUI saved and a note an agent added, newest first", func(t *testing.T) {
		// spec: MCP-011.all-categories
		// TODO: cite MCP-031 in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		c := f.seed(t)
		f.saveNotepad(t, c.ID, "Notepad from the GUI")
		notepad := f.notepad(t, c.ID)
		added := f.addNote(t, c.ID, "Note from an agent")

		var page notePage
		f.OK(t, "list_notes", `{"intent":"prepare for a call","contact_id":"`+c.ID.String()+`"}`, &page)
		require.Len(t, page.Items, 2)
		assert.Equal(t, added, page.Items[0].ID)
		assert.False(t, page.Items[0].Notepad)
		assert.Equal(t, "Note from an agent", page.Items[0].Body.Text)
		assert.Equal(t, notepad.ID, page.Items[1].ID)
		assert.True(t, page.Items[1].Notepad)
		assert.Equal(t, "Notepad from the GUI", page.Items[1].Body.Text)
		assert.Empty(t, page.NextCursor)
	})

	t.Run("a body over 2,000 characters is cut short in the list and whole from get_note", func(t *testing.T) {
		// spec: MCP-011.whole-note
		// TODO: cite MCP-008 in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		c := f.seed(t)
		body := strings.Repeat("é", 2500)
		id := f.addNote(t, c.ID, body)

		var page notePage
		f.OK(t, "list_notes", `{"intent":"prepare for a call","contact_id":"`+c.ID.String()+`"}`, &page)
		require.Len(t, page.Items, 1)
		assert.True(t, page.Items[0].Body.Truncated)
		assert.Equal(t, strings.Repeat("é", 2000), page.Items[0].Body.Text)

		var got gotNote
		f.OK(t, "get_note", `{"intent":"read the whole note","note_id":"`+id.String()+`"}`, &got)
		assert.Equal(t, gotNote{ID: id, ContactID: c.ID, Body: body}, got)
	})

	t.Run("a second page", func(t *testing.T) {
		// TODO: cite MCP-008 in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		c := f.seed(t)
		oldest := f.addNote(t, c.ID, "first")
		middle := f.addNote(t, c.ID, "second")
		newest := f.addNote(t, c.ID, "third")

		var first notePage
		f.OK(t, "list_notes", `{"intent":"prepare for a call","limit":2,"contact_id":"`+c.ID.String()+`"}`, &first)
		require.Len(t, first.Items, 2)
		assert.Equal(t, []uuid.UUID{newest, middle}, []uuid.UUID{first.Items[0].ID, first.Items[1].ID})
		require.NotEmpty(t, first.NextCursor)

		var second notePage
		f.OK(t, "list_notes", `{"intent":"prepare for a call","limit":2,"contact_id":"`+c.ID.String()+`","cursor":"`+first.NextCursor+`"}`, &second)
		require.Len(t, second.Items, 1)
		assert.Equal(t, oldest, second.Items[0].ID)
		assert.Empty(t, second.NextCursor)
	})

	t.Run("a note of a soft-deleted contact", func(t *testing.T) {
		c := f.seed(t)
		id := f.addNote(t, c.ID, "kept after the delete")
		require.NoError(t, f.h.ContactService().DeleteContact(f.ctx, c.ID))

		text := f.Refused(t, "list_notes", `{"intent":"prepare for a call","contact_id":"`+c.ID.String()+`"}`)
		assert.Contains(t, text, "search_contacts")
		text = f.Refused(t, "get_note", `{"intent":"read the whole note","note_id":"`+id.String()+`"}`)
		assert.Contains(t, text, "list_notes")
	})
}
