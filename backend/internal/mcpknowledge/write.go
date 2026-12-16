package mcpknowledge

import (
	"context"

	"personal-crm/backend/internal/mcp"

	"github.com/google/uuid"
)

type assertFactInput struct {
	mcp.WriteCall
	ContactID uuid.UUID `json:"contact_id" jsonschema:"The contact's id, from search_contacts."`
	FactInput
}

// assertion is the assertion a write left and its status.
type assertion struct {
	ID     uuid.UUID `json:"id"`
	Status string    `json:"status"`
}

// asserted is assert_fact's result: the assertion, and for an edge to
// another contact, the predicate list_facts returns it under for that
// contact, omitted when list_facts does not return it for that contact.
type asserted struct {
	assertion
	ObjectContactPredicate *string `json:"object_contact_predicate,omitempty"`
}

// assertFact asserts one fact as a writer that reviews proposals: the tool
// requires crm:write, which carries review_proposal, so a proposal would
// await only the caller's own review.
func assertFact(facts *Facts) func(context.Context, mcp.WriteEnv, assertFactInput) (asserted, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in assertFactInput) (asserted, error) {
		out, err := facts.AssertFact(ctx, env, in.ContactID, in.FactInput, AssertFactOptions{reviewer: true})
		if err != nil {
			return asserted{}, err
		}
		result := asserted{assertion: assertion{ID: out.Assertion.ID, Status: out.Assertion.Status}}
		if in.ObjectContactID != nil {
			p := pairing{symmetric: out.Predicate.Symmetric, inverse: out.Predicate.InversePredicate}
			if predicate, ok := p.fromObject(out.Predicate.Key); ok {
				result.ObjectContactPredicate = &predicate
			}
		}
		return result, nil
	}
}

type reviewProposalInput struct {
	mcp.WriteCall
	ProposalID uuid.UUID `json:"proposal_id" jsonschema:"The proposal's id, from list_proposals."`
	Accept     bool      `json:"accept" jsonschema:"true to accept the proposal, false to reject it."`
	// Replaces is nil when the call names no set, which an acceptance must.
	Replaces *[]uuid.UUID `json:"replaces,omitempty" jsonschema:"Required to accept: the ids list_proposals showed under replaces, or [] when it showed none."`
}

// reviewProposal accepts or rejects one proposal in the call's transaction
// (Knowledge.Review).
func reviewProposal(knowledge *Knowledge) func(context.Context, mcp.WriteEnv, reviewProposalInput) (assertion, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in reviewProposalInput) (assertion, error) {
		out, err := knowledge.Review(ctx, env, in.ProposalID, in.Accept, in.Replaces)
		if err != nil {
			return assertion{}, err
		}
		return assertion{ID: out.Assertion.ID, Status: out.Assertion.Status}, nil
	}
}
