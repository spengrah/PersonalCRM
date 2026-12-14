package mcpknowledge

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
)

// maxCallNotes is how many of the notes its calls wrote list_proposals shows
// per proposal, newest first (MCP-020.list-evidence).
const maxCallNotes = 3

// fact is an assertion as the knowledge tools return it, from the side of
// the contact it is about: its predicate, its value or other end, and the
// days it holds. No provenance is returned, so no quote is
// (MCP-020.no-quotes).
type fact struct {
	ID        uuid.UUID `json:"id"`
	Predicate string    `json:"predicate"`
	// Subject is set only for an edge that names neither end as the contact,
	// as a replaced partner_of of the proposed partner can.
	Subject *node `json:"subject,omitempty"`
	// Value is a text value as mcp.Text, a number, true or false, or a date
	// as YYYY-MM-DD.
	Value     any     `json:"value,omitempty"`
	Object    *node   `json:"object,omitempty"`
	ValidFrom *string `json:"valid_from,omitempty"`
	ValidTo   *string `json:"valid_to,omitempty"`
	// Status marks a fact list_facts returns only with include_history:
	// superseded, or bounded when its validity ended.
	Status string `json:"status,omitempty"`
}

// node is an edge's end: a contact, with its id, or an entity such as a
// place or an organization.
type node struct {
	Label     mcp.Text   `json:"label"`
	ContactID *uuid.UUID `json:"contact_id,omitempty"`
}

// pairing is how an edge predicate's stored form relates its ends: the store
// keeps a symmetric or inverse-paired edge in canonical form, which may hold
// the contact it is about as its object.
type pairing struct {
	symmetric bool
	inverse   *string
}

func pairingOf(a *repository.PairedAssertion) pairing {
	return pairing{symmetric: a.Symmetric, inverse: a.InversePredicate}
}

// toFact presents a from the side of contact side. An edge stored with side
// as its object is presented with the other end as its object, under the
// inverse predicate when it has one.
func toFact(side uuid.UUID, a *repository.Assertion, p pairing, labels map[uuid.UUID]repository.NodeLabel) fact {
	out := fact{ID: a.ID, Predicate: a.PredicateKey, ValidFrom: day(a.ValidFrom), ValidTo: day(a.ValidTo)}
	label := func(id uuid.UUID) *node {
		l := labels[id]
		return &node{Label: mcp.ListText(l.Label), ContactID: l.ContactID}
	}
	switch {
	case a.ObjectNodeID != nil && a.SubjectNodeID == side:
		out.Object = label(*a.ObjectNodeID)
	case a.ObjectNodeID != nil && *a.ObjectNodeID == side && (p.symmetric || p.inverse != nil):
		out.Object = label(a.SubjectNodeID)
		if !p.symmetric {
			out.Predicate = *p.inverse
		}
	case a.ObjectNodeID != nil:
		out.Subject, out.Object = label(a.SubjectNodeID), label(*a.ObjectNodeID)
	case a.ValueText != nil:
		out.Value = mcp.ListText(*a.ValueText)
	case a.ValueNum != nil:
		out.Value = *a.ValueNum
	case a.ValueBool != nil:
		out.Value = *a.ValueBool
	case a.ValueDate != nil:
		out.Value = *day(a.ValueDate)
	}
	return out
}

// ends returns the nodes an edge names, to label; a fact names none.
func ends(a *repository.Assertion) []uuid.UUID {
	if a.ObjectNodeID == nil {
		return nil
	}
	return []uuid.UUID{a.SubjectNodeID, *a.ObjectNodeID}
}

// day formats an instant as its UTC calendar day, the day AssertFact stored
// it as.
func day(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.DateOnly)
	return &s
}

func encodeCursor(k repository.Keyset) string {
	return base64.RawURLEncoding.EncodeToString([]byte(k.CreatedAt.Format(time.RFC3339Nano) + " " + k.ID.String()))
}

// decodeCursor reads a cursor; an empty cursor is the first page.
func decodeCursor(tool, cursor string) (*repository.Keyset, error) {
	if cursor == "" {
		return nil, nil
	}
	k, err := parseCursor(cursor)
	// best-effort: the parse error says nothing the agent can act on; the tool error tells it what to pass.
	if err != nil {
		return nil, &mcp.ToolError{Code: "invalid_cursor", Message: fmt.Sprintf("cursor is not a next_cursor from %s. Pass one unchanged with the same arguments, or omit cursor for the first page.", tool)}
	}
	return k, nil
}

func parseCursor(cursor string) (*repository.Keyset, error) {
	b, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return nil, err
	}
	at, id, ok := strings.Cut(string(b), " ")
	if !ok {
		return nil, errors.New("no position in cursor")
	}
	createdAt, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return nil, err
	}
	parsedID, err := uuid.Parse(id)
	if err != nil {
		return nil, err
	}
	return &repository.Keyset{CreatedAt: createdAt, ID: parsedID}, nil
}

// page cuts rows to size and sets the next cursor when a row beyond it was
// read.
func page[T any](rows []T, size int, last func(T) repository.Keyset) ([]T, string) {
	if len(rows) <= size {
		return rows, ""
	}
	rows = rows[:size]
	return rows, encodeCursor(last(rows[size-1]))
}

// labelsOf reads the labels of the nodes edges name.
func labelsOf(ctx context.Context, reads *repository.KnowledgeToolRepository, nodes []uuid.UUID) (map[uuid.UUID]repository.NodeLabel, error) {
	if len(nodes) == 0 {
		return nil, nil
	}
	labels, err := reads.ListNodeLabels(ctx, nodes)
	if err != nil {
		return nil, fmt.Errorf("read object labels: %w", err)
	}
	return labels, nil
}

type listFactsInput struct {
	mcp.Call
	mcp.PageInput
	ContactID      uuid.UUID `json:"contact_id" jsonschema:"The contact's id, from search_contacts."`
	IncludeHistory bool      `json:"include_history,omitempty" jsonschema:"true to also list superseded facts and facts whose dates ended, marked by status."`
}

// listFacts pages the contact's facts in the order they were recorded. An
// edge the store keeps with the contact as its object, as for a symmetric or
// inverse-paired predicate, is returned from the contact's side: under the
// inverse predicate, with the other contact as its object. A fact's writer
// filters nothing (MCP-031).
func listFacts(reads *repository.KnowledgeToolRepository) func(context.Context, mcp.ReadEnv, listFactsInput) (mcp.Page[fact], error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in listFactsInput) (mcp.Page[fact], error) {
		after, err := decodeCursor("list_facts", in.Cursor)
		if err != nil {
			return mcp.Page[fact]{}, err
		}
		live, err := reads.ContactIsLive(ctx, in.ContactID)
		if err != nil {
			return mcp.Page[fact]{}, fmt.Errorf("check contact: %w", err)
		}
		if !live {
			return mcp.Page[fact]{}, errContactNotFound
		}
		size, now := in.Size(), accelerated.GetCurrentTime().UTC()
		rows, err := reads.ListContactFacts(ctx, in.ContactID, now, in.IncludeHistory, after, int32(size+1))
		if err != nil {
			return mcp.Page[fact]{}, err
		}
		rows, next := page(rows, size, func(r repository.PairedAssertion) repository.Keyset {
			return repository.Keyset{CreatedAt: r.CreatedAt, ID: r.ID}
		})

		var nodes []uuid.UUID
		for i := range rows {
			nodes = append(nodes, ends(&rows[i].Assertion)...)
		}
		labels, err := labelsOf(ctx, reads, nodes)
		if err != nil {
			return mcp.Page[fact]{}, err
		}
		out := mcp.Page[fact]{Items: make([]fact, len(rows)), NextCursor: next}
		for i := range rows {
			out.Items[i] = toFact(in.ContactID, &rows[i].Assertion, pairingOf(&rows[i]), labels)
			out.Items[i].Status = historyStatus(&rows[i].Assertion, now)
		}
		return out, nil
	}
}

// historyStatus marks a fact list_facts returns at now only with
// include_history.
func historyStatus(a *repository.Assertion, now time.Time) string {
	switch {
	case a.Status == repository.AssertionStatusSuperseded:
		return repository.AssertionStatusSuperseded
	case a.ValidTo != nil && !a.ValidTo.After(now):
		return "bounded"
	default:
		return ""
	}
}

type listProposalsInput struct {
	mcp.Call
	mcp.PageInput
	ContactID *uuid.UUID `json:"contact_id,omitempty" jsonschema:"A contact's id, from search_contacts, to list only the proposals about that contact."`
}

// proposal is one proposed assertion as list_proposals returns it, from the
// side of the contact it is about: contact_id when the call names one, and
// its subject otherwise.
type proposal struct {
	fact
	ContactID uuid.UUID `json:"contact_id"`
	// Replaces holds the current assertions accepting the proposal would
	// supersede or bound: the set review_proposal's replaces names.
	Replaces  []fact     `json:"replaces"`
	Producers []string   `json:"producers"`
	Notes     []callNote `json:"notes"`
}

// callNote is a note written by a call whose locator backs a proposal.
type callNote struct {
	ID        uuid.UUID `json:"id"`
	Body      mcp.Text  `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

// listProposals pages the proposed assertions about live contacts, oldest
// first. Each proposal's replaced assertions are read with
// AssertService.ReplacesTx, in a transaction of its own that it rolls back,
// so they are what an acceptance would replace when they were read. A
// proposal accepted or rejected between the page's read and its own is left
// out.
func listProposals(database *db.Database, assert *service.AssertService, reads *repository.KnowledgeToolRepository) func(context.Context, mcp.ReadEnv, listProposalsInput) (mcp.Page[proposal], error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in listProposalsInput) (mcp.Page[proposal], error) {
		after, err := decodeCursor("list_proposals", in.Cursor)
		if err != nil {
			return mcp.Page[proposal]{}, err
		}
		size := in.Size()
		rows, err := reads.ListContactProposals(ctx, in.ContactID, after, int32(size+1))
		if err != nil {
			return mcp.Page[proposal]{}, err
		}
		rows, next := page(rows, size, func(r repository.PairedAssertion) repository.Keyset {
			return repository.Keyset{CreatedAt: r.CreatedAt, ID: r.ID}
		})

		// A proposal accepted or rejected since the page was read is left out.
		type listed struct {
			row      *repository.PairedAssertion
			replaces []repository.Assertion
			item     proposal
		}
		kept := make([]listed, 0, len(rows))
		var nodes []uuid.UUID
		for i := range rows {
			r := &rows[i]
			replaces, err := replacesOf(ctx, database, assert, r.ID)
			if errors.Is(err, errNoLongerProposed) {
				continue
			}
			if err != nil {
				return mcp.Page[proposal]{}, err
			}
			item, err := evidence(ctx, reads, &r.Assertion)
			if err != nil {
				return mcp.Page[proposal]{}, err
			}
			item.ContactID = r.SubjectNodeID
			if in.ContactID != nil {
				item.ContactID = *in.ContactID
			}
			kept = append(kept, listed{row: r, replaces: replaces, item: item})
			nodes = append(nodes, ends(&r.Assertion)...)
			for j := range replaces {
				nodes = append(nodes, ends(&replaces[j])...)
			}
		}

		labels, err := labelsOf(ctx, reads, nodes)
		if err != nil {
			return mcp.Page[proposal]{}, err
		}
		out := mcp.Page[proposal]{Items: make([]proposal, len(kept)), NextCursor: next}
		for i, k := range kept {
			// A replaced assertion shares the proposal's predicate.
			p := pairingOf(k.row)
			out.Items[i] = k.item
			out.Items[i].fact = toFact(k.item.ContactID, &k.row.Assertion, p, labels)
			out.Items[i].Replaces = make([]fact, len(k.replaces))
			for j := range k.replaces {
				out.Items[i].Replaces[j] = toFact(k.item.ContactID, &k.replaces[j], p, labels)
			}
		}
		return out, nil
	}
}

// evidence is what a proposal's provenance says of it: its producer kinds
// and the newest notes the calls behind it wrote.
func evidence(ctx context.Context, reads *repository.KnowledgeToolRepository, r *repository.Assertion) (proposal, error) {
	producers, err := reads.ListAssertionProducerKinds(ctx, r.ID)
	if err != nil {
		return proposal{}, fmt.Errorf("read producers of %s: %w", r.ID, err)
	}
	notes, err := reads.ListAssertionCallNotes(ctx, r.ID, maxCallNotes)
	if err != nil {
		return proposal{}, fmt.Errorf("read notes of %s: %w", r.ID, err)
	}
	out := proposal{Producers: producers, Notes: make([]callNote, len(notes))}
	for i, n := range notes {
		out.Notes[i] = callNote{ID: n.ID, Body: mcp.ListText(n.Body), CreatedAt: n.CreatedAt}
	}
	return out, nil
}

// errNoLongerProposed reports a proposal another call accepted or rejected
// after list_proposals read it.
var errNoLongerProposed = errors.New("mcpknowledge: no longer proposed")

// replacesOf returns the accepted assertions accepting the proposal would
// replace now, read in a transaction of their own, rolled back.
func replacesOf(ctx context.Context, database *db.Database, assert *service.AssertService, proposalID uuid.UUID) ([]repository.Assertion, error) {
	tx, err := database.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	replaces, err := assert.ReplacesTx(ctx, tx, proposalID)
	if errors.Is(err, service.ErrAssertValidation) || errors.Is(err, db.ErrNotFound) {
		return nil, errNoLongerProposed
	}
	if err != nil {
		return nil, fmt.Errorf("read what %s replaces: %w", proposalID, err)
	}
	return replaces, nil
}
