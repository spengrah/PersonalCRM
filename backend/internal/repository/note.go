package repository

import (
	"context"
	"errors"
	"time"

	"personal-crm/backend/internal/db"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// NoteCategory defines the category types for notes
type NoteCategory string

const (
	// NoteCategoryNotepad is the category for the single "scratchpad" note per contact
	NoteCategoryNotepad NoteCategory = "notepad"
	// NoteCategoryNote is the category of a note that is not the notepad,
	// whoever writes it.
	NoteCategoryNote NoteCategory = "note"
)

// Note represents a note entity
type Note struct {
	ID        uuid.UUID `json:"id"`
	ContactID uuid.UUID `json:"contact_id"`
	Body      string    `json:"body"`
	Category  *string   `json:"category,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// NoteRepository handles note data access
type NoteRepository struct {
	queries db.Querier
}

// NewNoteRepository creates a new note repository
func NewNoteRepository(queries db.Querier) *NoteRepository {
	return &NoteRepository{queries: queries}
}

// convertDbNote converts a sqlc generated note to our domain model
func convertDbNote(dbNote *db.Note) Note {
	note := Note{
		Body: dbNote.Body,
	}

	note.ID = dbNote.ID

	note.ContactID = dbNote.ContactID

	note.Category = dbNote.Category

	if dbNote.CreatedAt != nil {
		note.CreatedAt = *dbNote.CreatedAt
	}

	if dbNote.UpdatedAt != nil {
		note.UpdatedAt = *dbNote.UpdatedAt
	}

	return note
}

// GetContactNotepad retrieves the notepad note for a contact
// Returns nil if no notepad note exists
func (r *NoteRepository) GetContactNotepad(ctx context.Context, contactID uuid.UUID) (*Note, error) {
	category := string(NoteCategoryNotepad)
	dbNote, err := r.queries.GetContactNoteByCategory(ctx, db.GetContactNoteByCategoryParams{
		ContactID: contactID,
		Category:  &category,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}

	note := convertDbNote(dbNote)
	return &note, nil
}

// CreateNotepad creates a new notepad note for a contact
func (r *NoteRepository) CreateNotepad(ctx context.Context, contactID uuid.UUID, body string) (*Note, error) {
	category := string(NoteCategoryNotepad)
	dbNote, err := r.queries.CreateNote(ctx, db.CreateNoteParams{
		ContactID: contactID,
		Body:      body,
		Category:  &category,
	})
	if err != nil {
		return nil, err
	}

	note := convertDbNote(dbNote)
	return &note, nil
}

// UpsertNotepad creates or updates the notepad note for a contact (atomic operation)
// This is safe against concurrent requests creating duplicate notes
func (r *NoteRepository) UpsertNotepad(ctx context.Context, contactID uuid.UUID, body string) (*Note, error) {
	category := string(NoteCategoryNotepad)
	dbNote, err := r.queries.UpsertContactNoteByCategory(ctx, db.UpsertContactNoteByCategoryParams{
		ContactID: contactID,
		Body:      body,
		Category:  &category,
	})
	if err != nil {
		return nil, err
	}

	note := convertDbNote(dbNote)
	return &note, nil
}

// UpdateNote updates an existing note
func (r *NoteRepository) UpdateNote(ctx context.Context, noteID uuid.UUID, body string, category *string) (*Note, error) {
	dbNote, err := r.queries.UpdateNote(ctx, db.UpdateNoteParams{
		ID:       noteID,
		Body:     body,
		Category: category,
	})
	if err != nil {
		return nil, err
	}

	note := convertDbNote(dbNote)
	return &note, nil
}

// DeleteContactNotepad deletes the notepad note for a contact
func (r *NoteRepository) DeleteContactNotepad(ctx context.Context, contactID uuid.UUID) error {
	category := string(NoteCategoryNotepad)
	return r.queries.DeleteContactNoteByCategory(ctx, db.DeleteContactNoteByCategoryParams{
		ContactID: contactID,
		Category:  &category,
	})
}

// GetNote retrieves a note by ID
func (r *NoteRepository) GetNote(ctx context.Context, id uuid.UUID) (*Note, error) {
	dbNote, err := r.queries.GetNote(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		return nil, err
	}

	note := convertDbNote(dbNote)
	return &note, nil
}

// DeleteNote deletes a note by ID
func (r *NoteRepository) DeleteNote(ctx context.Context, id uuid.UUID) error {
	return r.queries.DeleteNote(ctx, id)
}

// ListContactNotesPage returns at most limit of the contact's notes of every
// category, newest first with the id as tie-breaker, starting after the
// keyset position after when one is given.
func (r *NoteRepository) ListContactNotesPage(ctx context.Context, contactID uuid.UUID, after *Keyset, limit int32) ([]Note, error) {
	params := db.ListContactNotesPageParams{ContactID: contactID, RowLimit: limit}
	params.AfterCreatedAt, params.AfterID = keysetArgs(after)
	rows, err := r.queries.ListContactNotesPage(ctx, params)
	if err != nil {
		return nil, err
	}
	notes := make([]Note, len(rows))
	for i, row := range rows {
		notes[i] = convertDbNote(row)
	}
	return notes, nil
}

// CreateNoteWithSourceRef inserts a note in category with sourceRef naming
// what wrote it.
func (r *NoteRepository) CreateNoteWithSourceRef(ctx context.Context, contactID uuid.UUID, body string, category NoteCategory, sourceRef string) (*Note, error) {
	c := string(category)
	row, err := r.queries.CreateNoteWithSourceRef(ctx, db.CreateNoteWithSourceRefParams{
		ContactID: contactID, Body: body, Category: &c, SourceRef: &sourceRef,
	})
	if err != nil {
		return nil, err
	}
	note := convertDbNote(row)
	return &note, nil
}

// AppendToNotepad appends separator and text to the contact's notepad, or
// creates the notepad holding text, in one statement. It returns
// db.ErrNotFound, and changes nothing, when the notepad would hold more than
// maxChars characters. created says whether it created the notepad.
func (r *NoteRepository) AppendToNotepad(ctx context.Context, contactID uuid.UUID, separator, text string, maxChars int32) (note *Note, created bool, err error) {
	row, err := r.queries.AppendToContactNotepad(ctx, db.AppendToContactNotepadParams{
		ContactID: contactID, Text: text, Separator: separator, MaxChars: maxChars,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, db.ErrNotFound
	}
	if err != nil {
		return nil, false, err
	}
	n := convertDbNote(&db.Note{
		ID: row.ID, ContactID: row.ContactID, Body: row.Body, Category: row.Category,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, SourceRef: row.SourceRef,
	})
	return &n, row.Created, nil
}
