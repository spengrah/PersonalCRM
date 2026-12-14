//go:build integration_testdb

package mcpnotes

import (
	"context"
	"testing"

	"personal-crm/backend/internal/mcpagent"
	"personal-crm/backend/internal/mcpnotes"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// fixture serves NoteTools and AgentTools on a synthetic harness opened on
// the test's own database clone, with an agent that may read, write and read
// the call log.
type fixture struct {
	ctx   context.Context
	h     *synthetic.Harness
	notes *service.NoteService
	*mcptest.Client
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	h := synthetic.NewHarnessForNamespace(t, ctx, "n"+uuid.NewString()[:8], factory.DefaultSeed)
	notes := service.NewNoteService(repository.NewNoteRepository(h.Database().Queries), h.ContactRepo())
	tools := append(mcpnotes.NoteTools(notes), mcpagent.AgentTools(repository.NewMCPRepository(h.Database()))...)
	srv := mcptest.New(t, h, tools)
	return &fixture{ctx: ctx, h: h, notes: notes, Client: srv.Agent(t, "crm:read", "crm:write", "calls:read").Client(t)}
}

// seed stores a contact built by the harness's generator.
func (f *fixture) seed(t *testing.T) *repository.Contact {
	t.Helper()
	c, err := f.h.SeedContact(f.ctx, f.h.Generator().Contact())
	require.NoError(t, err)
	return c
}

// notepad reads the contact's notepad as the GUI reads it; nil when it has
// none.
func (f *fixture) notepad(t *testing.T, contactID uuid.UUID) *repository.Note {
	t.Helper()
	n, err := f.notes.GetContactNotepad(f.ctx, contactID)
	require.NoError(t, err)
	return n
}

// saveNotepad saves the contact's notepad as the GUI saves it.
func (f *fixture) saveNotepad(t *testing.T, contactID uuid.UUID, body string) {
	t.Helper()
	_, err := f.notes.SaveContactNotepad(f.ctx, contactID, body)
	require.NoError(t, err)
}

// addNote writes a note through add_note and returns its id.
func (f *fixture) addNote(t *testing.T, contactID uuid.UUID, text string) uuid.UUID {
	t.Helper()
	var got struct {
		ID uuid.UUID `json:"id"`
	}
	f.OK(t, "add_note", `{"intent":"log what was learned","request_id":"`+uuid.NewString()+`","contact_id":"`+contactID.String()+`","text":`+mcptest.JSONString(text)+`}`, &got)
	return got.ID
}

// listedNote is one list_notes item as the agent receives it.
type listedNote struct {
	ID      uuid.UUID `json:"id"`
	Notepad bool      `json:"notepad"`
	Body    struct {
		Text      string `json:"text"`
		Truncated bool   `json:"truncated"`
	} `json:"body"`
}

type notePage struct {
	Items      []listedNote `json:"items"`
	NextCursor string       `json:"next_cursor"`
}

// gotNote is get_note's result as the agent receives it.
type gotNote struct {
	ID        uuid.UUID `json:"id"`
	ContactID uuid.UUID `json:"contact_id"`
	Notepad   bool      `json:"notepad"`
	Body      string    `json:"body"`
}
