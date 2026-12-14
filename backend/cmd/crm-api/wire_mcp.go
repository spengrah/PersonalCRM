package main

import (
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcpcontacts"
	"personal-crm/backend/internal/mcpknowledge"
	"personal-crm/backend/internal/mcpserver"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
)

// buildMCP is what registerRoutes mounts POST /mcp with. The contact tools
// call the services the GUI's routes call, so an agent's write takes the
// GUI's write path; the knowledge tools write through the graph's
// AssertService.
func buildMCP(database *db.Database, contactService *service.ContactService, handlersCore coreHandlers, graph graphCore) mcpserver.Deps {
	contacts := repository.NewIdentityRepository(database.Queries)
	return mcpserver.Deps{
		Database: database,
		ToolDeps: mcpserver.ToolDeps{
			Calls: repository.NewMCPRepository(database),
			Contacts: mcpcontacts.ContactToolDeps{
				Contacts:   contactService,
				Methods:    handlersCore.ContactMethods,
				Households: handlersCore.Households,
			},
			Knowledge: mcpknowledge.KnowledgeToolDeps{
				Facts: mcpknowledge.NewFacts(graph.AssertService, repository.NewPredicateRepository(database.Queries), contacts),
				Knowledge: mcpknowledge.NewKnowledge(database, graph.AssertService,
					repository.NewKnowledgeToolRepository(database.Queries), contacts),
			},
		},
	}
}
