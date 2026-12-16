// Package mcpnotes holds the MCP server's note tools: list_notes and get_note
// read a contact's notes, add_note inserts a note, and append_to_notepad
// appends to the notepad. No tool replaces or deletes a note.
package mcpnotes

import (
	"context"
	"errors"
	"fmt"
	"time"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpcontacts"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
)

// NoteTools is the note tools' registration group (arc section 4). It panics
// when notes is nil.
func NoteTools(notes *service.NoteService) []mcp.Tool {
	if notes == nil {
		panic("mcpnotes: NoteTools needs the note service")
	}
	return []mcp.Tool{
		mcp.Read("list_notes",
			"List a contact's notes, newest first: the notepad (marked notepad: true) and every other note, whoever wrote it. Long bodies are cut short; get_note returns one whole.",
			mcp.RequiresPermission(mcp.PermissionCRMRead), listNotes(notes)),
		mcp.Read("get_note",
			"Read one note whole.",
			mcp.RequiresPermission(mcp.PermissionCRMRead), getNote(notes)),
		mcp.Write("add_note",
			"Add a separate note to a contact, such as what you learned in a conversation. To add to the contact's running notepad instead, use append_to_notepad.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), false, addNote(notes)),
		mcp.Write("append_to_notepad",
			fmt.Sprintf("Append text to the end of a contact's notepad as a new paragraph, creating the notepad if the contact has none. Edits made since you read the notepad are kept. The notepad holds at most %d characters. For a separate note, use add_note.", service.MaxNotepadChars),
			mcp.RequiresPermission(mcp.PermissionCRMWrite), false, appendToNotepad(notes)),
	}
}

// errNoteNotFound answers a get_note call naming no note of a live contact.
var errNoteNotFound = &mcp.ToolError{
	Code:    "note_not_found",
	Message: "No note has that note_id, or its contact was deleted or merged. Call list_notes for the contact and use an id it returns.",
}

var errEmptyText = &mcp.ToolError{Code: "empty_text", Message: "text is empty. Give the text to write."}

// noteError turns a note service refusal into a tool error, and passes any
// other error through.
func noteError(err error) error {
	switch {
	case errors.Is(err, db.ErrNotFound):
		return mcpcontacts.ErrContactNotFound
	case errors.Is(err, service.ErrEmptyNoteText):
		return errEmptyText
	case errors.Is(err, service.ErrNotepadTooLong):
		return &mcp.ToolError{Code: "notepad_too_long", Message: fmt.Sprintf("The notepad would exceed %d characters. Shorten the text, or write it with add_note.", service.MaxNotepadChars)}
	}
	return err
}

type listNotesInput struct {
	mcp.Call
	mcp.PageInput
	ContactID uuid.UUID `json:"contact_id" jsonschema:"The contact's id, from search_contacts."`
}

// listedNote is one list_notes item.
type listedNote struct {
	ID        uuid.UUID `json:"id"`
	Notepad   bool      `json:"notepad,omitempty"`
	Body      mcp.Text  `json:"body"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func isNotepad(n repository.Note) bool {
	return n.Category != nil && *n.Category == string(repository.NoteCategoryNotepad)
}

func listNotes(notes *service.NoteService) func(context.Context, mcp.ReadEnv, listNotesInput) (mcp.Page[listedNote], error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in listNotesInput) (mcp.Page[listedNote], error) {
		after, err := in.After("list_notes")
		if err != nil {
			return mcp.Page[listedNote]{}, err
		}
		size := in.Size()
		rows, err := notes.ListContactNotesPage(ctx, in.ContactID, after, int32(size+1))
		if err != nil {
			return mcp.Page[listedNote]{}, noteError(err)
		}
		page := mcp.Page[listedNote]{Items: make([]listedNote, 0, min(len(rows), size))}
		if len(rows) > size {
			rows = rows[:size]
			last := rows[size-1]
			page.NextCursor = mcp.KeysetCursor(repository.Keyset{CreatedAt: last.CreatedAt, ID: last.ID})
		}
		for _, n := range rows {
			page.Items = append(page.Items, listedNote{
				ID: n.ID, Notepad: isNotepad(n), Body: mcp.ListText(n.Body), CreatedAt: n.CreatedAt, UpdatedAt: n.UpdatedAt,
			})
		}
		return page, nil
	}
}

type getNoteInput struct {
	mcp.Call
	NoteID uuid.UUID `json:"note_id" jsonschema:"The note's id, from list_notes."`
}

// note is one note whole, as get_note returns it.
type note struct {
	ID        uuid.UUID `json:"id"`
	ContactID uuid.UUID `json:"contact_id"`
	Notepad   bool      `json:"notepad,omitempty"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func toNote(n *repository.Note) note {
	return note{ID: n.ID, ContactID: n.ContactID, Notepad: isNotepad(*n), Body: n.Body, CreatedAt: n.CreatedAt, UpdatedAt: n.UpdatedAt}
}

func getNote(notes *service.NoteService) func(context.Context, mcp.ReadEnv, getNoteInput) (note, error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in getNoteInput) (note, error) {
		n, err := notes.GetNote(ctx, in.NoteID)
		if errors.Is(err, db.ErrNotFound) {
			return note{}, errNoteNotFound
		}
		if err != nil {
			return note{}, err
		}
		return toNote(n), nil
	}
}

type addNoteInput struct {
	mcp.WriteCall
	ContactID uuid.UUID `json:"contact_id" jsonschema:"The contact's id, from search_contacts."`
	Text      string    `json:"text" jsonschema:"The note's text."`
}

// written is the note a write tool wrote, without its body, which the agent
// already holds.
type written struct {
	ID        uuid.UUID `json:"id"`
	ContactID uuid.UUID `json:"contact_id"`
	Notepad   bool      `json:"notepad,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func toWritten(n *repository.Note) written {
	return written{ID: n.ID, ContactID: n.ContactID, Notepad: isNotepad(*n), CreatedAt: n.CreatedAt, UpdatedAt: n.UpdatedAt}
}

func addNote(notes *service.NoteService) func(context.Context, mcp.WriteEnv, addNoteInput) (written, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in addNoteInput) (written, error) {
		n, err := AddNote(ctx, env, notes, in.ContactID, in.Text)
		if err != nil {
			return written{}, noteError(err)
		}
		return toWritten(n), nil
	}
}

// AddNote inserts a note for a live contact in the call's transaction, with
// the call as its source, and records the note the call created.
func AddNote(ctx context.Context, env mcp.WriteEnv, notes *service.NoteService, contactID uuid.UUID, text string) (*repository.Note, error) {
	n, err := notes.AddNoteTx(ctx, env.Tx, contactID, text, mcp.SourceRef(env.CallID))
	if err != nil {
		return nil, err
	}
	env.Record(mcp.Change{Entity: mcp.EntityNote, EntityID: n.ID, Field: mcp.FieldRow, Current: mcp.NoteRowOf(n)})
	return n, nil
}

type appendInput struct {
	mcp.WriteCall
	ContactID uuid.UUID `json:"contact_id" jsonschema:"The contact's id, from search_contacts."`
	Text      string    `json:"text" jsonschema:"The paragraph to append."`
}

func appendToNotepad(notes *service.NoteService) func(context.Context, mcp.WriteEnv, appendInput) (written, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in appendInput) (written, error) {
		n, previous, err := notes.AppendToNotepadTx(ctx, env.Tx, in.ContactID, in.Text)
		if err != nil {
			return written{}, noteError(err)
		}
		env.Record(mcp.Change{Entity: mcp.EntityNote, EntityID: n.ID, Field: mcp.FieldNoteBody, Previous: previous, Current: n.Body})
		return toWritten(n), nil
	}
}
