// Package mcpknowledge holds the MCP server's knowledge tools: list_facts
// reads a contact's facts, assert_fact asserts one through the fact-resolution
// entry point Facts.AssertFact, and list_proposals and review_proposal list
// and review the assertion store's proposals (KNW-092).
package mcpknowledge

import (
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
)

// errContactNotFound answers a call naming a contact that does not exist,
// was deleted, or was merged into another.
var errContactNotFound = &mcp.ToolError{
	Code:    "contact_not_found",
	Message: "No contact has that contact_id: it may have been deleted or merged into another contact. Find the contact with search_contacts and use the id it returns.",
}

// KnowledgeToolDeps are what the knowledge tools call.
type KnowledgeToolDeps struct {
	// Database opens the transaction list_proposals reads each proposal's
	// replaced assertions in.
	Database *db.Database
	Facts    *Facts
	Assert   *service.AssertService
	Reads    *repository.KnowledgeToolRepository
}

// KnowledgeTools is the knowledge tools' registration group (arc section 4).
// It panics when a dependency is nil.
func KnowledgeTools(deps KnowledgeToolDeps) []mcp.Tool {
	if deps.Database == nil || deps.Facts == nil || deps.Assert == nil || deps.Reads == nil {
		panic("mcpknowledge: KnowledgeTools needs the database, the fact entry point, the assert service and the knowledge tool repository")
	}
	return []mcp.Tool{
		mcp.Read("list_facts",
			"Read what is known about a contact: its current facts and relationships (job, birthday, where it lives and works, family, interests, tags, occurrences), each with its value or the other end and the dates it holds. Proposals awaiting review are not included; see list_proposals.",
			mcp.RequiresPermission(mcp.PermissionCRMRead), listFacts(deps.Reads)),
		mcp.Write("assert_fact",
			"Record one fact or relationship about a contact. predicate is a catalog key such as job_title, birthday, how_met, preference, occurrence, lives_in, works_at, interested_in, tagged_as, partner_of or parent_of; any other key is refused with the full list. "+
				"A fact takes value; a relationship to another contact takes object_contact_id; lives_in, works_at, interested_in and tagged_as take label; occurrence takes a value saying what happened and occurred_on. "+
				"The fact replaces the contact's current value where the predicate holds one value, or lands as a proposal for review where the catalog requires it, as for partner_of; the result's status says which.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), true, assertFact(deps.Facts)),
		mcp.Read("list_proposals",
			"List facts proposed for review, oldest first, optionally about one contact. Each shows the proposed fact, the current facts accepting it would replace, who proposed it (extractor, agent or user), and the newest notes written by the calls that proposed it. Decide each with review_proposal.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), listProposals(deps.Database, deps.Assert, deps.Reads)),
		mcp.Write("review_proposal",
			"Accept or reject one proposal from list_proposals. To accept, pass replaces: the ids list_proposals showed under replaces, or [] when it showed none. If what the acceptance would replace has changed since, it is refused and changes nothing: list the proposal again and decide again.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), true, reviewProposal(deps.Assert, deps.Reads)),
	}
}
