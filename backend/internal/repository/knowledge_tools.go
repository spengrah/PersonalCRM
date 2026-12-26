package repository

import (
	"context"
	"fmt"
	"strings"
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

// ContactProposal is a proposed assertion with the live contact it is
// about.
type ContactProposal struct {
	PairedAssertion
	ContactID uuid.UUID
}

// ListContactProposals returns a page of the proposed assertions about live
// contacts in (created_at, id) order. When contactIDs is empty, each is about
// its subject. Otherwise each is about one of contactIDs, as its subject or as
// the object of a symmetric or inverse-paired edge, and a proposal about two
// of them is about its subject.
func (r *KnowledgeToolRepository) ListContactProposals(ctx context.Context, contactIDs []uuid.UUID, after *Keyset, limit int32) ([]ContactProposal, error) {
	afterCreatedAt, afterID := keysetArgs(after)
	return listProposals(ctx, r.queries, db.ListContactProposalsParams{
		ContactIds: contactIDs, AfterCreatedAt: afterCreatedAt, AfterID: afterID, RowLimit: limit,
	})
}

// GetContactProposalTx returns the proposed assertion about its live subject
// contact with the id, as ListContactProposals lists it, or db.ErrNotFound.
func (r *KnowledgeToolRepository) GetContactProposalTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*ContactProposal, error) {
	rows, err := listProposals(ctx, db.New(tx), db.ListContactProposalsParams{ProposalID: &id, RowLimit: 1})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, db.ErrNotFound
	}
	return &rows[0], nil
}

func listProposals(ctx context.Context, q db.Querier, params db.ListContactProposalsParams) ([]ContactProposal, error) {
	rows, err := q.ListContactProposals(ctx, params)
	if err != nil {
		return nil, err
	}
	out := make([]ContactProposal, len(rows))
	for i, row := range rows {
		out[i] = ContactProposal{
			PairedAssertion: PairedAssertion{
				Assertion: Assertion{
					ID: row.ID, SubjectNodeID: row.SubjectNodeID, PredicateKey: row.PredicateKey, ObjectNodeID: row.ObjectNodeID,
					ValueText: row.ValueText, ValueNum: row.ValueNum, ValueDate: utcPtr(row.ValueDate), ValueBool: row.ValueBool,
					ValidFrom: utcPtr(row.ValidFrom), ValidTo: utcPtr(row.ValidTo), Status: AssertionStatusProposed, CreatedAt: row.CreatedAt.UTC(),
				},
				Symmetric:        row.Symmetric,
				InversePredicate: row.InversePredicate,
			},
			ContactID: row.SideID,
		}
	}
	return out, nil
}

// NodeLabel is how a tool names a node: a live contact by its id and full
// name, any other live node by its canonical label.
type NodeLabel struct {
	Label     string
	ContactID *uuid.UUID
}

// ListNodeLabels returns the label of each live node among ids, by node id.
// A deleted node, or a person node whose contact is not live, has no label
// (KNW-019).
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

// CallNote is a note an MCP call wrote.
type CallNote struct {
	ID        uuid.UUID
	Body      string
	CreatedAt time.Time
}

// ProposalEvidence is what an assertion's provenance says of it: its
// producer kinds, each once, in order, and the newest notes of live contacts
// whose source_ref names a call whose agent_session locator backs it, newest
// first.
type ProposalEvidence struct {
	Producers []string
	Notes     []CallNote
}

// GetProposalEvidence returns the assertion's evidence, with at most
// noteLimit notes.
func (r *KnowledgeToolRepository) GetProposalEvidence(ctx context.Context, assertionID uuid.UUID, noteLimit int32) (ProposalEvidence, error) {
	producers, err := r.queries.ListAssertionProducerKinds(ctx, assertionID)
	if err != nil {
		return ProposalEvidence{}, fmt.Errorf("read producers of %s: %w", assertionID, err)
	}
	rows, err := r.queries.ListAssertionCallNotes(ctx, db.ListAssertionCallNotesParams{AssertionID: assertionID, RowLimit: noteLimit})
	if err != nil {
		return ProposalEvidence{}, fmt.Errorf("read notes of %s: %w", assertionID, err)
	}
	out := ProposalEvidence{Producers: producers, Notes: make([]CallNote, len(rows))}
	for i, row := range rows {
		out.Notes[i] = CallNote{ID: row.ID, Body: row.Body}
		if row.CreatedAt != nil {
			out.Notes[i].CreatedAt = row.CreatedAt.UTC()
		}
	}
	return out, nil
}

// TestInsertCallNote inserts a note as an MCP call writes one, its
// source_ref naming the call, created at the given time. Test-only: no
// production caller references it.
func (r *KnowledgeToolRepository) TestInsertCallNote(ctx context.Context, contactID uuid.UUID, body, sourceRef string, createdAt time.Time) (uuid.UUID, error) {
	return r.queries.TestInsertCallNote(ctx, db.TestInsertCallNoteParams{
		ContactID: contactID, Body: body, SourceRef: &sourceRef, CreatedAt: &createdAt,
	})
}

// ContactFactMatch is one current accepted assertion that matched a
// FindContactsByFact search for a contact, presented from that contact's side.
type ContactFactMatch struct {
	ID              uuid.UUID
	PredicateKey    string
	ObjectNodeID    *uuid.UUID
	ObjectLabel     string
	ObjectContactID *uuid.UUID
	ValueText       *string
	ValueNum        *float64
	ValueDate       *time.Time
	ValueBool       *bool
	ValidFrom       *time.Time
	ValidTo         *time.Time
}

// FactMatchedContact is one live contact returned by FindContactsByFact,
// with its primary contact method, derived location, and every matching
// current accepted assertion.
type FactMatchedContact struct {
	ContactID     uuid.UUID
	FullName      string
	Location      *string
	PrimaryMethod *ContactMethod
	Matches       []ContactFactMatch
}

// likeEscaper escapes PostgreSQL LIKE/ILIKE metacharacters so user queries
// match literally inside ILIKE '%...%' ESCAPE '\'.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// FindContactsByFact returns a page of live contacts holding at least one
// current accepted curated person assertion matching query (case-insensitive
// substring, LIKE metacharacters escaped), optionally narrowed to predicate,
// ordered deterministically by LOWER(full_name), full_name, contact_id.
func (r *KnowledgeToolRepository) FindContactsByFact(ctx context.Context, predicate *string, query string, now time.Time, limit, offset int32) ([]FactMatchedContact, error) {
	trimmed := strings.TrimSpace(query)
	pattern := "%" + likeEscaper.Replace(trimmed) + "%"
	rows, err := r.queries.FindContactsByFact(ctx, db.FindContactsByFactParams{
		Now:       &now,
		Predicate: predicate,
		Pattern:   pattern,
		RawQuery:  trimmed,
		RowLimit:  limit,
		RowOffset: offset,
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return []FactMatchedContact{}, nil
	}

	out := make([]FactMatchedContact, len(rows))
	ids := make([]uuid.UUID, len(rows))
	byID := make(map[uuid.UUID]int, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
		byID[row.ID] = i
		item := FactMatchedContact{
			ContactID: row.ID,
			FullName:  row.FullName,
			Location:  row.Location,
		}
		if row.PrimaryMethodID != nil && row.PrimaryMethodType != nil && row.PrimaryMethodValue != nil && row.PrimaryMethodIsPrimary != nil {
			item.PrimaryMethod = &ContactMethod{
				ID:        *row.PrimaryMethodID,
				ContactID: row.ID,
				Type:      *row.PrimaryMethodType,
				Value:     *row.PrimaryMethodValue,
				IsPrimary: *row.PrimaryMethodIsPrimary,
			}
		}
		out[i] = item
	}

	matchRows, err := r.queries.ListMatchingContactFacts(ctx, db.ListMatchingContactFactsParams{
		ContactIds: ids,
		Now:        &now,
		Predicate:  predicate,
		Pattern:    pattern,
		RawQuery:   trimmed,
	})
	if err != nil {
		return nil, err
	}
	for _, m := range matchRows {
		idx, ok := byID[m.ContactID]
		if !ok {
			continue
		}
		out[idx].Matches = append(out[idx].Matches, ContactFactMatch{
			ID:              m.ID,
			PredicateKey:    m.PredicateKey,
			ObjectNodeID:    m.ObjectNodeID,
			ObjectLabel:     m.ObjectLabel,
			ObjectContactID: m.ObjectContactID,
			ValueText:       m.ValueText,
			ValueNum:        m.ValueNum,
			ValueDate:       utcPtr(m.ValueDate),
			ValueBool:       m.ValueBool,
			ValidFrom:       utcPtr(m.ValidFrom),
			ValidTo:         utcPtr(m.ValidTo),
		})
	}
	return out, nil
}
