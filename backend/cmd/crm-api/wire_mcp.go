package main

import (
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcpcontacts"
	"personal-crm/backend/internal/mcpinteractions"
	"personal-crm/backend/internal/mcpknowledge"
	"personal-crm/backend/internal/mcpresearch"
	"personal-crm/backend/internal/mcpserver"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
)

// buildMCP is what registerRoutes mounts POST /mcp with. The tools call the
// services the GUI's routes call, so an agent's write takes the GUI's write
// path; the knowledge tools write through the graph's AssertService, and
// research writes through both; revert_call reverses a write through the
// same services and the correction routes' service. In interaction-mode
// off, which builds no manual interaction handler, log_interaction refuses
// every call.
func buildMCP(database *db.Database, contactService *service.ContactService, handlersCore coreHandlers, graph graphCore, suggestions *service.SuggestionService) mcpserver.Deps {
	contacts := repository.NewIdentityRepository(database.Queries)
	calls := repository.NewMCPRepository(database)
	predicates := repository.NewPredicateRepository(database.Queries)
	facts := mcpknowledge.NewFacts(graph.AssertService, predicates, contacts)
	var logInteraction mcpinteractions.Logger = mcpinteractions.LoggingDisabled{}
	if handlersCore.ManualInteractions != nil {
		logInteraction = handlersCore.ManualInteractions
	}
	return mcpserver.Deps{
		Database: database,
		ToolDeps: mcpserver.ToolDeps{
			Calls: calls,
			Contacts: mcpcontacts.ContactToolDeps{
				Contacts:   contactService,
				Methods:    handlersCore.ContactMethods,
				Households: handlersCore.Households,
			},
			Knowledge: mcpknowledge.KnowledgeToolDeps{
				Facts: facts,
				Knowledge: mcpknowledge.NewKnowledge(database, graph.AssertService,
					repository.NewKnowledgeToolRepository(database.Queries), predicates, contacts),
			},
			Research: mcpresearch.ResearchToolDeps{
				Calls:      calls,
				Identity:   contacts,
				Predicates: predicates,
				Facts:      facts,
				Contacts:   contactService,
				Methods:    handlersCore.ContactMethods,
				Notes:      handlersCore.Notes,
			},
			Notes: handlersCore.Notes,
			Interactions: mcpinteractions.InteractionToolDeps{
				Contacts: contactService,
				Content:  handlersCore.InteractionContent,
				Log:      logInteraction,
			},
			Suggestions: suggestions,
			Corrections: handlersCore.Corrections,
			Assert:      graph.AssertService,
		},
	}
}
