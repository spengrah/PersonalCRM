package repository

import (
	"context"
	"time"

	"personal-crm/backend/internal/db"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// KnowledgeToolRepository holds the MCP knowledge tools' reads of the
// assertion store (KNW-092). None of them reads a correction or judgment
// predicate.
type KnowledgeToolRepository struct {
	queries db.Querier
}

// NewKnowledgeToolRepository creates a new KnowledgeToolRepository.
func NewKnowledgeToolRepository(queries db.Querier) *KnowledgeToolRepository {
	return &KnowledgeToolRepository{queries: queries}
}

// Keyset is the position after which a keyset page starts: the last row of
// the previous page, in (created_at, id) order.
type Keyset struct {
	CreatedAt time.Time
	ID        uuid.UUID
}

func keysetArgs(after *Keyset) (*time.Time, *uuid.UUID) {
	if after == nil {
		return nil, nil
	}
	return &after.CreatedAt, &after.ID
}

// PairedAssertion is an assertion with its predicate's pairing: a symmetric
// or inverse-paired edge is stored in canonical form, which may hold the
// contact it is about as its object.
type PairedAssertion struct {
	Assertion
	Symmetric        bool
	InversePredicate *string
}

// ListContactFacts returns a page of the contact's facts and edges in
// (created_at, id) order: the current accepted ones, and with includeHistory
// the superseded ones and the accepted ones whose validity ended by now.
func (r *KnowledgeToolRepository) ListContactFacts(ctx context.Context, contactID uuid.UUID, now time.Time, includeHistory bool, after *Keyset, limit int32) ([]PairedAssertion, error) {
	afterCreatedAt, afterID := keysetArgs(after)
	rows, err := r.queries.ListContactFacts(ctx, db.ListContactFactsParams{
		ContactID: contactID, Now: &now, IncludeHistory: includeHistory,
		AfterCreatedAt: afterCreatedAt, AfterID: afterID, RowLimit: limit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]PairedAssertion, len(rows))
	for i, row := range rows {
		out[i] = PairedAssertion{
			Assertion: Assertion{
				ID: row.ID, SubjectNodeID: row.SubjectNodeID, PredicateKey: row.PredicateKey, ObjectNodeID: row.ObjectNodeID,
				ValueText: row.ValueText, ValueNum: row.ValueNum, ValueDate: utcPtr(row.ValueDate), ValueBool: row.ValueBool,
				ValidFrom: utcPtr(row.ValidFrom), ValidTo: utcPtr(row.ValidTo), Status: row.Status, CreatedAt: row.CreatedAt.UTC(),
			},
			Symmetric:        row.Symmetric,
			InversePredicate: row.InversePredicate,
		}
	}
	return out, nil
}

// ListContactProposals returns a page of the proposed assertions about live
// contacts in (created_at, id) order: about contactID when it is set, as its
// subject or as the object of a symmetric or inverse-paired edge, and about
// their subject otherwise.
func (r *KnowledgeToolRepository) ListContactProposals(ctx context.Context, contactID *uuid.UUID, after *Keyset, limit int32) ([]PairedAssertion, error) {
	afterCreatedAt, afterID := keysetArgs(after)
	return listProposals(ctx, r.queries, db.ListContactProposalsParams{
		ContactID: contactID, AfterCreatedAt: afterCreatedAt, AfterID: afterID, RowLimit: limit,
	})
}

// GetContactProposalTx returns the proposed assertion about its live subject
// contact with the id, as ListContactProposals lists it, or db.ErrNotFound.
func (r *KnowledgeToolRepository) GetContactProposalTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*PairedAssertion, error) {
	rows, err := listProposals(ctx, db.New(tx), db.ListContactProposalsParams{ProposalID: &id, RowLimit: 1})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, db.ErrNotFound
	}
	return &rows[0], nil
}

func listProposals(ctx context.Context, q db.Querier, params db.ListContactProposalsParams) ([]PairedAssertion, error) {
	rows, err := q.ListContactProposals(ctx, params)
	if err != nil {
		return nil, err
	}
	out := make([]PairedAssertion, len(rows))
	for i, row := range rows {
		out[i] = PairedAssertion{
			Assertion: Assertion{
				ID: row.ID, SubjectNodeID: row.SubjectNodeID, PredicateKey: row.PredicateKey, ObjectNodeID: row.ObjectNodeID,
				ValueText: row.ValueText, ValueNum: row.ValueNum, ValueDate: utcPtr(row.ValueDate), ValueBool: row.ValueBool,
				ValidFrom: utcPtr(row.ValidFrom), ValidTo: utcPtr(row.ValidTo), Status: AssertionStatusProposed, CreatedAt: row.CreatedAt.UTC(),
			},
			Symmetric:        row.Symmetric,
			InversePredicate: row.InversePredicate,
		}
	}
	return out, nil
}

// NodeLabel is how a tool names a node: a live contact by its id and full
// name, any other node by its canonical label.
type NodeLabel struct {
	Label     string
	ContactID *uuid.UUID
}

// ListNodeLabels returns the label of each of the nodes, by node id.
func (r *KnowledgeToolRepository) ListNodeLabels(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]NodeLabel, error) {
	rows, err := r.queries.ListNodeLabels(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]NodeLabel, len(rows))
	for _, row := range rows {
		label := NodeLabel{Label: row.CanonicalLabel, ContactID: row.ContactID}
		if row.ContactName != nil {
			label.Label = *row.ContactName
		}
		out[row.ID] = label
	}
	return out, nil
}

// ListAssertionProducerKinds returns the producer kinds of the assertion's
// provenance, each once, in order.
func (r *KnowledgeToolRepository) ListAssertionProducerKinds(ctx context.Context, assertionID uuid.UUID) ([]string, error) {
	return r.queries.ListAssertionProducerKinds(ctx, assertionID)
}

// CallNote is a note an MCP call wrote.
type CallNote struct {
	ID        uuid.UUID
	Body      string
	CreatedAt time.Time
}

// ListAssertionCallNotes returns the newest notes, at most limit, of live
// contacts whose source_ref names a call whose agent_session locator backs
// the assertion, newest first.
func (r *KnowledgeToolRepository) ListAssertionCallNotes(ctx context.Context, assertionID uuid.UUID, limit int32) ([]CallNote, error) {
	rows, err := r.queries.ListAssertionCallNotes(ctx, db.ListAssertionCallNotesParams{AssertionID: assertionID, RowLimit: limit})
	if err != nil {
		return nil, err
	}
	out := make([]CallNote, len(rows))
	for i, row := range rows {
		out[i] = CallNote{ID: row.ID, Body: row.Body}
		if row.CreatedAt != nil {
			out[i].CreatedAt = row.CreatedAt.UTC()
		}
	}
	return out, nil
}

// ContactIsLive reports whether the contact exists and is not soft-deleted.
func (r *KnowledgeToolRepository) ContactIsLive(ctx context.Context, id uuid.UUID) (bool, error) {
	return r.queries.ContactIsLive(ctx, id)
}

// ContactIsLiveTx is the tx-bound variant of ContactIsLive.
func (r *KnowledgeToolRepository) ContactIsLiveTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (bool, error) {
	return db.New(tx).ContactIsLive(ctx, id)
}

// TestInsertCallNote inserts a note as an MCP call writes one, its
// source_ref naming the call, created at the given time. Test-only: no
// production caller references it.
func (r *KnowledgeToolRepository) TestInsertCallNote(ctx context.Context, contactID uuid.UUID, body, sourceRef string, createdAt time.Time) (uuid.UUID, error) {
	return r.queries.TestInsertCallNote(ctx, db.TestInsertCallNoteParams{
		ContactID: contactID, Body: body, SourceRef: &sourceRef, CreatedAt: &createdAt,
	})
}
