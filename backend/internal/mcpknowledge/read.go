package mcpknowledge

import (
	"context"
	"slices"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
)

// fact is an assertion as the knowledge tools return it, from the side of
// the contact it is about: its predicate, its value or other end, and the
// days it holds. No provenance is returned, so no quote is
// (MCP-020.no-quotes).
type fact struct {
	ID        uuid.UUID `json:"id"`
	Predicate string    `json:"predicate"`
	// Subject is set only for an edge that names neither end as the contact,
	// as a replaced partner_of of the proposed partner can. An omitted
	// subject means the contact, so a deleted end is left out only as the
	// object.
	Subject *node `json:"subject,omitempty"`
	// Value is a text value as mcp.Text, a number, true or false, or a date
	// as YYYY-MM-DD.
	Value any `json:"value,omitempty"`
	// Object is an edge's other end, nil when that end was deleted, which no
	// tool names (KNW-019).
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

// fromObject is the predicate an edge of predicate key is presented under
// from the side of its object: key itself when the predicate is symmetric,
// and its inverse when it has one. ok is false when the predicate is
// neither: list_facts does not return the edge for its object, as
// ListContactFacts reads it.
func (p pairing) fromObject(key string) (predicate string, ok bool) {
	switch {
	case p.symmetric:
		return key, true
	case p.inverse != nil:
		return *p.inverse, true
	default:
		return "", false
	}
}

// toFact presents a from the side of contact side. An edge stored with side
// as its object is presented with the other end as its object, under the
// inverse predicate when it has one. An end with no label in labels, a
// deleted node, is left out.
func toFact(side uuid.UUID, a *repository.Assertion, p pairing, labels map[uuid.UUID]repository.NodeLabel) fact {
	out := fact{ID: a.ID, Predicate: a.PredicateKey, ValidFrom: day(a.ValidFrom), ValidTo: day(a.ValidTo)}
	label := func(id uuid.UUID) *node {
		l, ok := labels[id]
		if !ok {
			return nil
		}
		return &node{Label: mcp.ListText(l.Label), ContactID: l.ContactID}
	}
	fromObject, shown := p.fromObject(a.PredicateKey)
	switch {
	case a.ObjectNodeID != nil && a.SubjectNodeID == side:
		out.Object = label(*a.ObjectNodeID)
	case a.ObjectNodeID != nil && *a.ObjectNodeID == side && shown:
		out.Object = label(a.SubjectNodeID)
		out.Predicate = fromObject
	case a.ObjectNodeID != nil:
		out.Subject, out.Object = label(a.SubjectNodeID), label(*a.ObjectNodeID)
		// A symmetric edge's ends are unordered, so its live end is the
		// subject: an omitted subject reads as the contact.
		if p.symmetric && out.Subject == nil {
			out.Subject, out.Object = out.Object, nil
		}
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

// day formats an instant as its UTC calendar day, the day AssertFact stored
// it as.
func day(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.DateOnly)
	return &s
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
func listFacts(knowledge *Knowledge) func(context.Context, mcp.ReadEnv, listFactsInput) (mcp.Page[fact], error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in listFactsInput) (mcp.Page[fact], error) {
		after, err := in.After("list_facts")
		if err != nil {
			return mcp.Page[fact]{}, err
		}
		now := accelerated.GetCurrentTime().UTC()
		page, err := knowledge.ListFacts(ctx, in.ContactID, now, in.IncludeHistory, after, in.Size())
		if err != nil {
			return mcp.Page[fact]{}, err
		}
		out := mcp.Page[fact]{Items: make([]fact, len(page.Facts)), NextCursor: cursorOf(page.Next)}
		for i := range page.Facts {
			out.Items[i] = toFact(in.ContactID, &page.Facts[i].Assertion, pairingOf(&page.Facts[i]), page.Labels)
			out.Items[i].Status = historyStatus(&page.Facts[i].Assertion, now)
		}
		return out, nil
	}
}

// cursorOf is a page's next_cursor: empty on the last page.
func cursorOf(next *repository.Keyset) string {
	if next == nil {
		return ""
	}
	return mcp.KeysetCursor(*next)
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

type findContactsByFactInput struct {
	mcp.Call
	mcp.PageInput
	Predicate *string `json:"predicate,omitempty" jsonschema:"Optional curated person predicate key to narrow the search, such as works_at, lives_in, interested_in, tagged_as, job_title, preference or job_seeking."`
	Query     string  `json:"query" jsonschema:"Required non-empty substring to match case-insensitively against a fact's text, date (YYYY-MM-DD), or numeric value, entity label, or related contact name; for boolean predicates (job_seeking, on_sabbatical, traveling), pass \"true\" or \"false\"."`
}

// contactByFact is one find_contacts_by_fact item: a live contact with its
// primary method, location, and every matching current accepted fact.
type contactByFact struct {
	ContactID     uuid.UUID      `json:"contact_id"`
	FullName      mcp.Text       `json:"full_name"`
	PrimaryMethod *contactMethod `json:"primary_method,omitempty"`
	Location      *mcp.Text      `json:"location,omitempty"`
	Matches       []factMatch    `json:"matches"`
}

// contactMethod is a contact's primary method as find_contacts_by_fact returns it.
type contactMethod struct {
	ID        uuid.UUID `json:"id"`
	Type      string    `json:"type"`
	Value     mcp.Text  `json:"value"`
	IsPrimary bool      `json:"is_primary"`
}

// factMatch is one current accepted assertion that matched find_contacts_by_fact.
type factMatch struct {
	Predicate       string     `json:"predicate"`
	Value           any        `json:"value,omitempty"`
	ObjectLabel     *mcp.Text  `json:"object_label,omitempty"`
	ObjectContactID *uuid.UUID `json:"object_contact_id,omitempty"`
	ValidFrom       *string    `json:"valid_from,omitempty"`
	ValidTo         *string    `json:"valid_to,omitempty"`
}

// findContactsByFact pages live contacts holding at least one current accepted
// assertion matching query, optionally restricted to one curated person
// predicate. Every contact appears at most once with all of its matching facts.
func findContactsByFact(knowledge *Knowledge) func(context.Context, mcp.ReadEnv, findContactsByFactInput) (mcp.Page[contactByFact], error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in findContactsByFactInput) (mcp.Page[contactByFact], error) {
		offset := 0
		if in.Cursor != "" {
			var err error
			// best-effort: the decode error says nothing the agent can act on; the tool error tells it what to pass.
			if offset, err = mcp.DecodeOffset(in.Cursor); err != nil {
				return mcp.Page[contactByFact]{}, &mcp.ToolError{
					Code:    "invalid_cursor",
					Message: "cursor is not a next_cursor from find_contacts_by_fact. Pass one unchanged with the same arguments, or omit cursor for the first page.",
				}
			}
		}
		size := in.Size()
		now := accelerated.GetCurrentTime().UTC()
		page, err := knowledge.FindContactsByFact(ctx, in.Predicate, in.Query, now, size, offset)
		if err != nil {
			return mcp.Page[contactByFact]{}, err
		}
		out := mcp.Page[contactByFact]{Items: make([]contactByFact, 0, len(page.Contacts))}
		if page.HasMore {
			out.NextCursor = mcp.EncodeOffset(offset + size)
		}
		for _, c := range page.Contacts {
			item := contactByFact{
				ContactID: c.ContactID,
				FullName:  mcp.ListText(c.FullName),
				Matches:   make([]factMatch, 0, len(c.Matches)),
			}
			if c.Location != nil && *c.Location != "" {
				loc := mcp.ListText(*c.Location)
				item.Location = &loc
			}
			if m := c.PrimaryMethod; m != nil {
				item.PrimaryMethod = &contactMethod{
					ID:        m.ID,
					Type:      m.Type,
					Value:     mcp.ListText(m.Value),
					IsPrimary: m.IsPrimary,
				}
			}
			for i := range c.Matches {
				m := &c.Matches[i]
				fm := factMatch{
					Predicate: m.PredicateKey,
					ValidFrom: day(m.ValidFrom),
					ValidTo:   day(m.ValidTo),
				}
				switch {
				case m.ObjectNodeID != nil:
					label := mcp.ListText(m.ObjectLabel)
					fm.ObjectLabel = &label
					fm.ObjectContactID = m.ObjectContactID
				case m.ValueText != nil:
					fm.Value = mcp.ListText(*m.ValueText)
				case m.ValueNum != nil:
					fm.Value = *m.ValueNum
				case m.ValueBool != nil:
					fm.Value = *m.ValueBool
				case m.ValueDate != nil:
					fm.Value = *day(m.ValueDate)
				}
				item.Matches = append(item.Matches, fm)
			}
			out.Items = append(out.Items, item)
		}
		return out, nil
	}
}

type listProposalsInput struct {
	mcp.Call
	mcp.PageInput
	ContactIDs []uuid.UUID `json:"contact_ids,omitempty" jsonschema:"Contacts' ids, from search_contacts, to list only the proposals about any of them, such as a contact and their partner."`
	ContactID  *uuid.UUID  `json:"contact_id,omitempty" jsonschema:"One contact's id, as one more of contact_ids."`
}

// contacts is the set of contacts the call names, contact_id among them.
func (in listProposalsInput) contacts() []uuid.UUID {
	if in.ContactID == nil {
		return in.ContactIDs
	}
	return append(slices.Clone(in.ContactIDs), *in.ContactID)
}

// proposal is one proposed assertion as list_proposals returns it, from the
// side of the contact it is about, as Knowledge.ListProposals decides it.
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
// first, each from the side of the contact it is about, with the current
// assertions accepting it would replace (Knowledge.ListProposals).
func listProposals(knowledge *Knowledge) func(context.Context, mcp.ReadEnv, listProposalsInput) (mcp.Page[proposal], error) {
	return func(ctx context.Context, _ mcp.ReadEnv, in listProposalsInput) (mcp.Page[proposal], error) {
		after, err := in.After("list_proposals")
		if err != nil {
			return mcp.Page[proposal]{}, err
		}
		page, err := knowledge.ListProposals(ctx, in.contacts(), after, in.Size())
		if err != nil {
			return mcp.Page[proposal]{}, err
		}
		out := mcp.Page[proposal]{Items: make([]proposal, len(page.Proposals)), NextCursor: cursorOf(page.Next)}
		for i := range page.Proposals {
			p := &page.Proposals[i]
			side := p.ContactID
			// A replaced assertion shares the proposal's predicate.
			pairing := pairingOf(&p.PairedAssertion)
			item := proposal{
				fact:      toFact(side, &p.Assertion, pairing, page.Labels),
				ContactID: side,
				Replaces:  make([]fact, len(p.Replaces)),
				Producers: p.Evidence.Producers,
				Notes:     make([]callNote, len(p.Evidence.Notes)),
			}
			for j := range p.Replaces {
				item.Replaces[j] = toFact(side, &p.Replaces[j], pairing, page.Labels)
			}
			for j, n := range p.Evidence.Notes {
				item.Notes[j] = callNote{ID: n.ID, Body: mcp.ListText(n.Body), CreatedAt: n.CreatedAt}
			}
			out.Items[i] = item
		}
		return out, nil
	}
}
