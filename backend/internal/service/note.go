package service

import (
	"context"
	"errors"
	"strings"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// MaxNotepadChars is the most characters an append leaves in a notepad.
const MaxNotepadChars = 50000

var (
	// ErrEmptyNoteText: the text to add or append is empty once trimmed.
	ErrEmptyNoteText = errors.New("note text is empty")
	// ErrNotepadTooLong: the append would leave the notepad over
	// MaxNotepadChars characters.
	ErrNotepadTooLong = errors.New("notepad would exceed its length limit")
)

// NoteService handles note business logic
type NoteService struct {
	noteRepo    *repository.NoteRepository
	contactRepo *repository.ContactRepository
}

// NewNoteService creates a new note service
func NewNoteService(noteRepo *repository.NoteRepository, contactRepo *repository.ContactRepository) *NoteService {
	return &NoteService{
		noteRepo:    noteRepo,
		contactRepo: contactRepo,
	}
}

// GetContactNotepad retrieves the notepad note for a contact
// Returns nil if no notepad note exists (not an error)
func (s *NoteService) GetContactNotepad(ctx context.Context, contactID uuid.UUID) (*repository.Note, error) {
	// Verify the contact exists
	_, err := s.contactRepo.GetContact(ctx, contactID)
	if err != nil {
		return nil, err
	}

	return s.noteRepo.GetContactNotepad(ctx, contactID)
}

// SaveContactNotepad saves the notepad note for a contact
// If body is empty or whitespace-only, deletes the note and returns nil
// Otherwise, creates or updates the note atomically and returns the note
func (s *NoteService) SaveContactNotepad(ctx context.Context, contactID uuid.UUID, body string) (*repository.Note, error) {
	// Normalize the body - treat whitespace-only as empty, which deletes the
	// notepad (NTS-002)
	var saved *string
	if trimmed := strings.TrimSpace(body); trimmed != "" {
		saved = &trimmed
	}
	return saveNotepad(ctx, s.contactRepo.GetContact, s.noteRepo, contactID, saved)
}

// saveNotepad stores body as a live contact's notepad, verbatim, an empty
// body included, or deletes the notepad when body is nil: the one
// persistence of a notepad save, which SaveContactNotepad and
// RestoreNotepadTx share. The GUI's rule that an empty save deletes is
// SaveContactNotepad's, so a restore keeps an empty notepad an earlier merge
// left.
func saveNotepad(ctx context.Context, getContact func(context.Context, uuid.UUID) (*repository.Contact, error), notes *repository.NoteRepository, contactID uuid.UUID, body *string) (*repository.Note, error) {
	if _, err := getContact(ctx, contactID); err != nil {
		return nil, err
	}
	if body == nil {
		// Delete any existing note (safe to call even if none exists)
		return nil, notes.DeleteContactNotepad(ctx, contactID)
	}
	// Use atomic upsert to create or update the note
	// This prevents race conditions where concurrent requests could create duplicates
	return notes.UpsertNotepad(ctx, contactID, *body)
}

// ListContactNotesPage returns at most limit of a live contact's notes of
// every category, the notepad among them, newest first, starting after the
// keyset position after when one is given. It returns db.ErrNotFound when the
// contact is not live.
func (s *NoteService) ListContactNotesPage(ctx context.Context, contactID uuid.UUID, after *repository.Keyset, limit int32) ([]repository.Note, error) {
	if _, err := s.contactRepo.GetContact(ctx, contactID); err != nil {
		return nil, err
	}
	return s.noteRepo.ListContactNotesPage(ctx, contactID, after, limit)
}

// GetNote returns one note of a live contact, or db.ErrNotFound.
func (s *NoteService) GetNote(ctx context.Context, id uuid.UUID) (*repository.Note, error) {
	note, err := s.noteRepo.GetNote(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := s.contactRepo.GetContact(ctx, note.ContactID); err != nil {
		return nil, err
	}
	return note, nil
}

// AddNoteTx inserts a note in category note for a live contact, inside tx,
// with sourceRef naming what wrote it. The text is trimmed; empty text is
// ErrEmptyNoteText. The notepad is not touched.
func (s *NoteService) AddNoteTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, text, sourceRef string) (*repository.Note, error) {
	body := strings.TrimSpace(text)
	if body == "" {
		return nil, ErrEmptyNoteText
	}
	if _, err := s.contactRepo.GetContactTx(ctx, tx, contactID); err != nil {
		return nil, err
	}
	return repository.NewNoteRepository(db.New(tx)).CreateNoteWithSourceRef(ctx, contactID, body, repository.NoteCategoryNote, sourceRef)
}

// AppendToNotepadTx appends text, trimmed, to a live contact's notepad as a
// new paragraph inside tx, creating the notepad when the contact has none.
// The append is one statement under the notepad row's lock, so it keeps an
// edit saved since the caller read the notepad. Empty text is
// ErrEmptyNoteText; an append that would leave the notepad over
// MaxNotepadChars characters is ErrNotepadTooLong; neither changes anything.
// It never replaces or deletes the notepad. It returns the notepad and its
// body before the append, nil when the append created the notepad.
func (s *NoteService) AppendToNotepadTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, text string) (*repository.Note, *string, error) {
	body := strings.TrimSpace(text)
	if body == "" {
		return nil, nil, ErrEmptyNoteText
	}
	if _, err := s.contactRepo.GetContactTx(ctx, tx, contactID); err != nil {
		return nil, nil, err
	}
	note, created, err := repository.NewNoteRepository(db.New(tx)).AppendToNotepad(ctx, contactID, notepadSeparator, body, MaxNotepadChars)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil, ErrNotepadTooLong
	}
	if err != nil || created {
		return note, nil, err
	}
	// The statement appended the separator and body to the body it found.
	previous := strings.TrimSuffix(note.Body, notepadSeparator+body)
	return note, &previous, nil
}

// notepadSeparator is what an append puts between the notepad's body and the
// appended paragraph.
const notepadSeparator = "\n\n"

// RestoreNotepadTx sets a live contact's notepad body to body inside tx, as
// the GUI's notepad save stores it, or deletes the notepad when body is nil,
// as the save of an empty body does (NTS-002). It restores a body an append
// changed, so it neither trims body nor refuses it, and keeps an empty body
// an earlier merge left. It returns db.ErrNotFound
// for a contact that is not live, as the save does.
func (s *NoteService) RestoreNotepadTx(ctx context.Context, tx pgx.Tx, contactID uuid.UUID, body *string) error {
	getContact := func(ctx context.Context, id uuid.UUID) (*repository.Contact, error) {
		return s.contactRepo.GetContactTx(ctx, tx, id)
	}
	_, err := saveNotepad(ctx, getContact, repository.NewNoteRepository(db.New(tx)), contactID, body)
	return err
}
