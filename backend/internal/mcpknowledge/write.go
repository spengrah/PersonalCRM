package mcpknowledge

import (
	"context"
	"errors"
	"fmt"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
)

type assertFactInput struct {
	mcp.WriteCall
	ContactID uuid.UUID `json:"contact_id" jsonschema:"The contact's id, from search_contacts."`
	FactInput
}

// assertion is the assertion a write left: accepted, or proposed for review.
type assertion struct {
	ID     uuid.UUID `json:"id"`
	Status string    `json:"status"`
}

func assertFact(facts *Facts) func(context.Context, mcp.WriteEnv, assertFactInput) (assertion, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in assertFactInput) (assertion, error) {
		out, err := facts.AssertFact(ctx, env, in.ContactID, in.FactInput, AssertFactOptions{})
		if err != nil {
			return assertion{}, err
		}
		return assertion{ID: out.Assertion.ID, Status: out.Assertion.Status}, nil
	}
}

type reviewProposalInput struct {
	mcp.WriteCall
	ProposalID uuid.UUID `json:"proposal_id" jsonschema:"The proposal's id, from list_proposals."`
	Accept     bool      `json:"accept" jsonschema:"true to accept the proposal, false to reject it."`
	// Replaces is nil when the call names no set, which an acceptance must.
	Replaces *[]uuid.UUID `json:"replaces,omitempty" jsonschema:"Required to accept: the ids list_proposals showed under replaces, or [] when it showed none."`
}

// errProposalNotFound answers a review of an id that names no proposal about
// a contact, such as one already accepted or rejected.
var errProposalNotFound = &mcp.ToolError{
	Code:    "proposal_not_found",
	Message: "No proposal has that proposal_id: it may have been accepted or rejected already. Call list_proposals for the proposals awaiting review.",
}

// reviewProposal accepts or rejects one proposal in the call's transaction.
// An acceptance always passes the set the agent names as ExpectReplaces, so
// none applies unchecked (MCP-020.accept-checks-seen-current).
func reviewProposal(assert *service.AssertService, reads *repository.KnowledgeToolRepository) func(context.Context, mcp.WriteEnv, reviewProposalInput) (assertion, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in reviewProposalInput) (assertion, error) {
		if in.Accept && in.Replaces == nil {
			return assertion{}, &mcp.ToolError{
				Code:    "replaces_required",
				Message: "To accept, pass replaces: the ids list_proposals showed under replaces for this proposal, or [] when it showed none.",
			}
		}
		if _, err := reads.GetContactProposalTx(ctx, env.Tx, in.ProposalID); errors.Is(err, db.ErrNotFound) {
			return assertion{}, errProposalNotFound
		} else if err != nil {
			return assertion{}, fmt.Errorf("read proposal: %w", err)
		}

		var out service.AssertOutcome
		var err error
		if in.Accept {
			out, err = assert.AcceptTx(ctx, env.Tx, in.ProposalID, service.AcceptRequest{ExpectReplaces: in.Replaces})
		} else {
			out, err = assert.RejectTx(ctx, env.Tx, in.ProposalID)
		}
		switch {
		case errors.Is(err, service.ErrReplacesChanged):
			return assertion{}, &mcp.ToolError{
				Code:    "replaces_changed",
				Message: "What accepting this proposal would replace has changed since list_proposals showed it, so nothing was applied. Call list_proposals again and review the proposal with the replaces it shows now.",
			}
		case errors.Is(err, service.ErrAssertValidation):
			// Another call accepted or rejected it after the read above.
			return assertion{}, errProposalNotFound
		case err != nil:
			return assertion{}, err
		}
		recordAssertionChanges(env, out.Changed)
		return assertion{ID: out.Assertion.ID, Status: out.Assertion.Status}, nil
	}
}
