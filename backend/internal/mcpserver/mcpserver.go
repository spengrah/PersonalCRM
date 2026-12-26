// Package mcpserver assembles the MCP server crm-api serves: Tools is the one
// list of registration groups, and Mount registers POST /mcp on the gin
// engine behind the bearer-token middleware.
package mcpserver

import (
	"slices"

	"personal-crm/backend/internal/auth"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpagent"
	"personal-crm/backend/internal/mcpcontacts"
	"personal-crm/backend/internal/mcphouseholds"
	"personal-crm/backend/internal/mcpimports"
	"personal-crm/backend/internal/mcpinteractions"
	"personal-crm/backend/internal/mcpknowledge"
	"personal-crm/backend/internal/mcpnotes"
	"personal-crm/backend/internal/mcpresearch"
	"personal-crm/backend/internal/mcprevert"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/gin-gonic/gin"
)

// ToolDeps is what the registration groups need.
type ToolDeps struct {
	// Calls holds the agents and the call log.
	Calls        *repository.MCPRepository
	Contacts     mcpcontacts.ContactToolDeps
	Knowledge    mcpknowledge.KnowledgeToolDeps
	Research     mcpresearch.ResearchToolDeps
	Notes        *service.NoteService
	Interactions mcpinteractions.InteractionToolDeps
	Suggestions  *service.SuggestionService
	// Corrections and Assert are what revert_call removes an interaction
	// and ends a fact through.
	Corrections *service.InteractionCorrectionService
	Assert      *service.AssertService
}

// Tools is the registry: the one list of registration groups the server
// serves (arc section 4, Registration groups). Each later group is one more
// entry. revert_call comes last, since it reads which of the other tools it
// may not revert.
func Tools(deps ToolDeps) []mcp.Tool {
	tools := slices.Concat(
		mcpagent.AgentTools(deps.Calls),
		mcpcontacts.ContactTools(deps.Contacts),
		mcpknowledge.KnowledgeTools(deps.Knowledge),
		mcpresearch.ResearchTools(deps.Research),
		mcpnotes.NoteTools(deps.Notes),
		mcpinteractions.InteractionTools(deps.Interactions),
		mcphouseholds.HouseholdTools(deps.Contacts.Households),
		mcpimports.ImportTools(deps.Suggestions),
	)
	reverser := mcprevert.New(mcprevert.Deps{
		Contacts:    deps.Contacts.Contacts,
		Methods:     deps.Contacts.Methods,
		Notes:       deps.Notes,
		Corrections: deps.Corrections,
		Assert:      deps.Assert,
		Households:  deps.Contacts.Households,
	})
	return append(tools, mcp.RevertCall(deps.Calls, reverser, tools))
}

// Deps is what Mount needs: the database the call pipeline writes in, and
// the registration groups' dependencies, whose Calls also holds the
// credentials the middleware authenticates against.
type Deps struct {
	Database *db.Database
	ToolDeps
}

// Mount registers POST /mcp on router, outside every route group, behind the
// bearer-token middleware, serving the registry Tools assembles.
func Mount(router *gin.Engine, deps Deps) {
	handler := mcp.NewHandler(mcp.HandlerDeps{Database: deps.Database, Calls: deps.Calls}, Tools(deps.ToolDeps))
	router.POST("/mcp", auth.MCPAuthMiddleware(deps.Calls), gin.WrapH(handler))
}
