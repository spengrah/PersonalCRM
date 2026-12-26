// Package mcpknowledge holds the MCP server's knowledge tools: list_facts
// reads a contact's facts, assert_fact asserts one through the fact-resolution
// entry point Facts.AssertFact, and list_proposals and review_proposal list
// and review the assertion store's proposals (KNW-092).
package mcpknowledge

import (
	"strconv"

	"personal-crm/backend/internal/mcp"
)

// KnowledgeToolDeps are what the knowledge tools call: the fact-resolution
// entry point assert_fact writes through, and the operations the other tools
// serve.
type KnowledgeToolDeps struct {
	Facts     *Facts
	Knowledge *Knowledge
}

// KnowledgeTools is the knowledge tools' registration group (arc section 4).
// It panics when a dependency is nil.
func KnowledgeTools(deps KnowledgeToolDeps) []mcp.Tool {
	if deps.Facts == nil || deps.Knowledge == nil {
		panic("mcpknowledge: KnowledgeTools needs the fact entry point and the knowledge operations")
	}
	return []mcp.Tool{
		mcp.Read("list_facts",
			"Read what is known about a contact: its current facts and relationships (job, birthday, where it lives and works, family, interests, tags, occurrences), each with its value or the other end and the dates it holds. Proposals awaiting review are not included; see list_proposals.",
			mcp.RequiresPermission(mcp.PermissionCRMRead), listFacts(deps.Knowledge)),
		mcp.Read("find_contacts_by_fact",
			"Find live contacts who hold a current accepted fact or relationship matching query (such as who works at a company, lives in a place, shares an interest or tag, or has a matching text, date, number, or boolean fact). Optionally narrow to one predicate key (e.g. works_at, lives_in, interested_in, tagged_as, job_title, preference, job_seeking). For boolean predicates (job_seeking, on_sabbatical, traveling), pass query \"true\" or \"false\". Returns one item per contact with its matching facts; proposals and provenance quotes are never included.",
			mcp.RequiresPermission(mcp.PermissionCRMRead), findContactsByFact(deps.Knowledge)),
		mcp.Write("assert_fact",
			"Record one fact or relationship about a contact. predicate is a catalog key such as job_title, birthday, how_met, preference, occurrence, lives_in, works_at, interested_in, tagged_as, partner_of or parent_of; any other key is refused with the full list. "+
				"A fact takes value; a relationship to another contact takes object_contact_id; lives_in, works_at, interested_in and tagged_as take label; occurrence takes a value saying what happened and occurred_on. "+
				"A text value or a label holds at most "+strconv.Itoa(MaxFactText)+" characters; put any detail in a note with add_note. "+
				"The fact lands accepted, and where the predicate holds one value it replaces the value the contact holds over the same dates. The result gives the fact's id and status, and for a relationship to a contact, object_contact_predicate: the predicate list_facts shows it under for that contact, such as partner_of for partner_of or child_of for parent_of; without it, list_facts shows the relationship only for contact_id. "+mcp.UnknownDay,
			mcp.RequiresPermission(mcp.PermissionCRMWrite), true, assertFact(deps.Facts)),
		mcp.Read("list_proposals",
			"List facts proposed for review, oldest first, optionally only those about some contacts. Each shows the contact it is about, the proposed fact, the current facts accepting it would replace (an end that is a deleted contact is left out), who proposed it (extractor, agent or user), and the newest notes written by the calls that proposed it. Decide each with review_proposal.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), listProposals(deps.Knowledge)),
		mcp.Write("review_proposal",
			"Accept or reject one proposal from list_proposals. To accept, pass replaces: the ids list_proposals showed under replaces, or [] when it showed none. If what the acceptance would replace has changed since, it is refused and changes nothing: list the proposal again and decide again.",
			mcp.RequiresPermission(mcp.PermissionCRMWrite), true, reviewProposal(deps.Knowledge)),
	}
}
