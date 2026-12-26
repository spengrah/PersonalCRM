package mcpknowledge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpcontacts"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
)

// maxCallNotes is how many of the notes its calls wrote list_proposals shows
// per proposal, newest first (MCP-020.list-evidence).
const maxCallNotes = 3

// Knowledge is the knowledge tools' operations over the assertion store: the
// pages list_facts and list_proposals return and the review review_proposal
// applies. Each operation checks the contact it is given and labels only
// live nodes, so no caller can leave a visibility check out (KNW-019, spec
// "Contact references").
type Knowledge struct {
	database   *db.Database
	assert     *service.AssertService
	reads      *repository.KnowledgeToolRepository
	predicates *repository.PredicateRepository
	contacts   *repository.IdentityRepository
}

// NewKnowledge returns the knowledge tools' operations. It panics when a
// dependency is nil.
func NewKnowledge(database *db.Database, assert *service.AssertService, reads *repository.KnowledgeToolRepository, predicates *repository.PredicateRepository, contacts *repository.IdentityRepository) *Knowledge {
	if database == nil || assert == nil || reads == nil || predicates == nil || contacts == nil {
		panic("mcpknowledge: NewKnowledge needs the database, the assert service, and the knowledge tool, predicate and identity repositories")
	}
	return &Knowledge{database: database, assert: assert, reads: reads, predicates: predicates, contacts: contacts}
}

// FactPage is one page of a contact's facts, with the labels of the live
// nodes its edges name.
type FactPage struct {
	Facts  []repository.PairedAssertion
	Labels map[uuid.UUID]repository.NodeLabel
	Next   *repository.Keyset
}

// ListFacts returns a page of at most size of the live contact's facts in
// the order they were recorded: the current accepted ones at now, and with
// includeHistory the superseded ones and those whose validity ended by now.
// A contact that is not live is mcpcontacts.ErrContactNotFound.
func (k *Knowledge) ListFacts(ctx context.Context, contactID uuid.UUID, now time.Time, includeHistory bool, after *repository.Keyset, size int) (FactPage, error) {
	if err := k.requireLive(ctx, contactID); err != nil {
		return FactPage{}, err
	}
	rows, err := k.reads.ListContactFacts(ctx, contactID, now, includeHistory, after, int32(size+1))
	if err != nil {
		return FactPage{}, err
	}
	rows, next := cut(rows, size, func(a repository.PairedAssertion) repository.Assertion { return a.Assertion })
	var nodes []uuid.UUID
	for i := range rows {
		nodes = append(nodes, ends(&rows[i].Assertion)...)
	}
	labels, err := k.labels(ctx, nodes)
	if err != nil {
		return FactPage{}, err
	}
	return FactPage{Facts: rows, Labels: labels, Next: next}, nil
}

// FindContactsByFactPage is one page of live contacts matching a fact search.
type FindContactsByFactPage struct {
	Contacts []repository.FactMatchedContact
	HasMore  bool
}

// FindContactsByFact returns a page of at most size live contacts holding at
// least one current accepted assertion matching query at now, optionally
// narrowed to one curated person predicate. A blank query or a predicate an
// agent may not search is refused as an *mcp.ToolError.
func (k *Knowledge) FindContactsByFact(ctx context.Context, predicate *string, query string, now time.Time, size, offset int) (FindContactsByFactPage, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return FindContactsByFactPage{}, &mcp.ToolError{
			Code:    "invalid_query",
			Message: "query must not be empty. Give a word or phrase to match against facts or entity labels.",
		}
	}
	var predKey *string
	if predicate != nil {
		key := strings.TrimSpace(*predicate)
		p, err := k.predicates.GetPredicate(ctx, key)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return FindContactsByFactPage{}, fmt.Errorf("load predicate: %w", err)
		}
		if err != nil || !Offered(p) {
			return FindContactsByFactPage{}, predicateNotOffered(ctx, k.predicates, key, "search")
		}
		predKey = &p.Key
	}
	rows, err := k.reads.FindContactsByFact(ctx, predKey, trimmed, now, int32(size+1), int32(offset))
	if err != nil {
		return FindContactsByFactPage{}, err
	}
	hasMore := len(rows) > size
	if hasMore {
		rows = rows[:size]
	}
	return FindContactsByFactPage{Contacts: rows, HasMore: hasMore}, nil
}

// Proposal is a proposed assertion, with the contact it is about, what
// accepting it would replace and its evidence.
type Proposal struct {
	repository.ContactProposal
	// Replaces holds the accepted assertions accepting the proposal would
	// supersede or bound: the set AcceptTx checks ExpectReplaces against.
	Replaces []repository.Assertion
	Evidence repository.ProposalEvidence
}

// ProposalPage is one page of proposals, with the labels of the live nodes
// their edges and replaced edges name.
type ProposalPage struct {
	Proposals []Proposal
	Labels    map[uuid.UUID]repository.NodeLabel
	Next      *repository.Keyset
}

// ListProposals returns a page of at most size of the proposed assertions
// about live contacts, oldest first: about any of contactIDs when it is not
// empty, each of which must name a live contact
// (mcpcontacts.ErrContactNotFound otherwise), as
// KnowledgeToolRepository.ListContactProposals decides.
// Each proposal's replaced assertions are read with AssertService.ReplacesTx,
// in a transaction of their own that is rolled back, so they are the set an
// acceptance would replace when they were read; a replaced edge whose other
// end was deleted stays in the set, unlabeled. A proposal accepted or
// rejected between the page's read and its own is left out.
func (k *Knowledge) ListProposals(ctx context.Context, contactIDs []uuid.UUID, after *repository.Keyset, size int) (ProposalPage, error) {
	for _, id := range contactIDs {
		if err := k.requireLive(ctx, id); err != nil {
			return ProposalPage{}, err
		}
	}
	rows, err := k.reads.ListContactProposals(ctx, contactIDs, after, int32(size+1))
	if err != nil {
		return ProposalPage{}, err
	}
	rows, next := cut(rows, size, func(p repository.ContactProposal) repository.Assertion { return p.Assertion })

	out := ProposalPage{Proposals: make([]Proposal, 0, len(rows)), Next: next}
	var nodes []uuid.UUID
	for i := range rows {
		replaces, err := k.replaces(ctx, rows[i].ID)
		if errors.Is(err, errNoLongerProposed) {
			continue
		}
		if err != nil {
			return ProposalPage{}, err
		}
		evidence, err := k.reads.GetProposalEvidence(ctx, rows[i].ID, maxCallNotes)
		if err != nil {
			return ProposalPage{}, err
		}
		out.Proposals = append(out.Proposals, Proposal{ContactProposal: rows[i], Replaces: replaces, Evidence: evidence})
		nodes = append(nodes, ends(&rows[i].Assertion)...)
		for j := range replaces {
			nodes = append(nodes, ends(&replaces[j])...)
		}
	}
	if out.Labels, err = k.labels(ctx, nodes); err != nil {
		return ProposalPage{}, err
	}
	return out, nil
}

// errNoLongerProposed reports a proposal another call accepted or rejected
// after list_proposals read it.
var errNoLongerProposed = errors.New("mcpknowledge: no longer proposed")

// replaces returns the accepted assertions accepting the proposal would
// replace now, read in a transaction of their own, rolled back.
func (k *Knowledge) replaces(ctx context.Context, proposalID uuid.UUID) ([]repository.Assertion, error) {
	tx, err := k.database.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	replaces, err := k.assert.ReplacesTx(ctx, tx, proposalID)
	if errors.Is(err, service.ErrAssertValidation) || errors.Is(err, db.ErrNotFound) {
		return nil, errNoLongerProposed
	}
	if err != nil {
		return nil, fmt.Errorf("read what %s replaces: %w", proposalID, err)
	}
	return replaces, nil
}

// errProposalNotFound answers a review of an id that names no proposal about
// a contact, such as one already accepted or rejected.
var errProposalNotFound = &mcp.ToolError{
	Code:    "proposal_not_found",
	Message: "No proposal has that proposal_id: it may have been accepted or rejected already. Call list_proposals for the proposals awaiting review.",
}

// Review accepts or rejects one proposal about a live contact in env's
// transaction and records each assertion it changed as an assertion change
// row. An acceptance must name the set of assertion ids it expects to
// replace, passed to AcceptTx as ExpectReplaces, so none applies unchecked
// (MCP-020.accept-checks-seen-current). A refusal is an *mcp.ToolError.
func (k *Knowledge) Review(ctx context.Context, env mcp.WriteEnv, proposalID uuid.UUID, accept bool, expectReplaces *[]uuid.UUID) (service.AssertOutcome, error) {
	if accept && expectReplaces == nil {
		return service.AssertOutcome{}, &mcp.ToolError{
			Code:    "replaces_required",
			Message: "To accept, pass replaces: the ids list_proposals showed under replaces for this proposal, or [] when it showed none.",
		}
	}
	if _, err := k.reads.GetContactProposalTx(ctx, env.Tx, proposalID); errors.Is(err, db.ErrNotFound) {
		return service.AssertOutcome{}, errProposalNotFound
	} else if err != nil {
		return service.AssertOutcome{}, fmt.Errorf("read proposal: %w", err)
	}

	assertions := repository.NewAssertionRepository(db.New(env.Tx))
	before, err := assertions.GetAssertionTx(ctx, env.Tx, proposalID)
	if err != nil {
		return service.AssertOutcome{}, fmt.Errorf("read proposal state: %w", err)
	}
	var out service.AssertOutcome
	if accept {
		out, err = k.assert.AcceptTx(ctx, env.Tx, proposalID, service.AcceptRequest{ExpectReplaces: expectReplaces})
	} else {
		out, err = k.assert.RejectTx(ctx, env.Tx, proposalID)
	}
	switch {
	case errors.Is(err, service.ErrReplacesChanged):
		return service.AssertOutcome{}, &mcp.ToolError{
			Code:    "replaces_changed",
			Message: "What accepting this proposal would replace has changed since list_proposals showed it, so nothing was applied. Call list_proposals again and review the proposal with the replaces it shows now.",
		}
	case errors.Is(err, service.ErrAssertValidation):
		// Another call accepted or rejected it after the read above.
		return service.AssertOutcome{}, errProposalNotFound
	case err != nil:
		return service.AssertOutcome{}, err
	}
	mcp.RecordAssertion(env, out)
	if accept {
		after, err := assertions.GetAssertionTx(ctx, env.Tx, proposalID)
		if err != nil {
			return service.AssertOutcome{}, fmt.Errorf("read accepted proposal: %w", err)
		}
		env.Record(mcp.Change{Entity: mcp.EntityAssertion, EntityID: proposalID, Field: mcp.FieldAssertionReviewed,
			Previous: mcp.AssertionRowOf(before), Current: mcp.AssertionRowOf(after)})
	}
	return out, nil
}

// requireLive refuses a contact id that names no live contact.
func (k *Knowledge) requireLive(ctx context.Context, contactID uuid.UUID) error {
	live, err := k.contacts.ContactIsLive(ctx, contactID)
	if err != nil {
		return fmt.Errorf("check contact: %w", err)
	}
	if !live {
		return mcpcontacts.ErrContactNotFound
	}
	return nil
}

// labels reads the labels of the live nodes among nodes.
func (k *Knowledge) labels(ctx context.Context, nodes []uuid.UUID) (map[uuid.UUID]repository.NodeLabel, error) {
	if len(nodes) == 0 {
		return nil, nil
	}
	labels, err := k.reads.ListNodeLabels(ctx, nodes)
	if err != nil {
		return nil, fmt.Errorf("read node labels: %w", err)
	}
	return labels, nil
}

// cut cuts a keyset read of size+1 rows to size, and returns the position
// after its last row when a row beyond it was read. of gives a row's
// assertion.
func cut[T any](rows []T, size int, of func(T) repository.Assertion) ([]T, *repository.Keyset) {
	if len(rows) <= size {
		return rows, nil
	}
	rows = rows[:size]
	last := of(rows[size-1])
	return rows, &repository.Keyset{CreatedAt: last.CreatedAt, ID: last.ID}
}

// ends returns the nodes an edge names, to label; a fact names none.
func ends(a *repository.Assertion) []uuid.UUID {
	if a.ObjectNodeID == nil {
		return nil
	}
	return []uuid.UUID{a.SubjectNodeID, *a.ObjectNodeID}
}
