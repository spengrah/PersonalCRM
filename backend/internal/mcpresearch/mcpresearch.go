// Package mcpresearch holds submit_research, the one tool of an agent that
// writes without reading (spec "Write without read"): it resolves the person
// a submission is about only by its identifiers and an equal name, adds what
// it may to that contact or to a new one, and answers received or dropped,
// whatever the CRM holds.
package mcpresearch

import (
	"strconv"
	"strings"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpknowledge"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
)

// ResearchToolDeps are what submit_research calls.
type ResearchToolDeps struct {
	// Calls takes the research lock.
	Calls *repository.MCPRepository
	// Identity looks identifiers up and reads live contacts' names.
	Identity *repository.IdentityRepository
	// Predicates tells the research fact set's predicates from the others.
	Predicates *repository.PredicateRepository
	// Facts checks and asserts each fact (arc seam S3).
	Facts    *mcpknowledge.Facts
	Contacts *service.ContactService
	Methods  *service.ContactMethodService
	// Notes inserts the submission's note.
	Notes *service.NoteService
}

// ResearchTools is the research tools' registration group (arc section 4).
// It panics when a dependency is nil.
func ResearchTools(deps ResearchToolDeps) []mcp.Tool {
	if deps.Calls == nil || deps.Identity == nil || deps.Predicates == nil || deps.Facts == nil || deps.Contacts == nil || deps.Methods == nil || deps.Notes == nil {
		panic("mcpresearch: ResearchTools needs the call and identity repositories, the predicate catalog, the fact entry point, and the contact, contact method and note services")
	}
	r := &research{deps: deps}
	return []mcp.Tool{
		mcp.NotRevertible(mcp.WriteShaped("submit_research", description,
			mcp.RequiresPermission(mcp.PermissionResearchSubmit), false, r.shape, r.submit),
			"Research is matched to a contact by the CRM, and what it stored is not shown to you. Tell Spencer what to undo."),
	}
}

// description is submit_research's description. The handle types, the
// label predicates and the limits it names derive from lookupTypes,
// labelPredicates, maxFacts and mcpknowledge.MaxFactText.
var description = "Submit what you found about one person. You cannot read the CRM, and the result never says what it holds. " +
	"Give the person's name and at least one verified identifier: emails, phones, or handles of type " + orList(handleTypes) + ". " +
	"The CRM adds the research to the one contact whose identifiers and name both fit, or to a new contact when no contact has those identifiers or that name. " +
	"facts takes up to " + strconv.Itoa(maxFacts) + " facts. A fact for " + orList(labelPredicates) + " takes label and no value. occurrence takes value, saying what happened, and occurred_on. Every other predicate this tool accepts, such as job_title or birthday, takes value alone. " +
	"A text value or a label holds at most " + strconv.Itoa(mcpknowledge.MaxFactText) + " characters. " + mcp.UnknownDay + " " +
	"A fact that would change a stored value waits for review. Put everything else, sources and links among it, in note. " +
	"The result is received, which says nothing about what was stored, or dropped, which means nothing was applied: follow its message."

// orList lists names as tool text does: "a, b or c".
func orList(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}

// droppedMessage is the dropped result's message, the spec's text verbatim
// (spec "Results").
const droppedMessage = "Not applied: these details fit more than one person, someone with a different name, or someone with the same name and none of these identifiers. If you have another verified identifier, resubmit with only verified identifiers and a new request_id. Otherwise tell the user this research was dropped."

// result is submit_research's result: exactly received, or dropped with its
// message. It carries nothing else, so it says nothing about what the CRM
// holds beyond an ambiguity (MCP-025).
type result struct {
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

var (
	received = result{Status: "received"}
	dropped  = result{Status: "dropped", Message: droppedMessage}
)
