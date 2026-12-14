package main

import (
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcpcontacts"
	"personal-crm/backend/internal/mcpinteractions"
	"personal-crm/backend/internal/mcpserver"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
)

// buildMCP is what registerRoutes mounts POST /mcp with. The tools call the
// services the GUI's routes call, so an agent's write takes the GUI's write
// path. In interaction-mode off, which builds no manual interaction handler,
// log_interaction refuses every call.
func buildMCP(database *db.Database, contactService *service.ContactService, handlersCore coreHandlers) mcpserver.Deps {
	var logInteraction mcpinteractions.Logger = mcpinteractions.LoggingDisabled{}
	if handlersCore.ManualInteractions != nil {
		logInteraction = handlersCore.ManualInteractions
	}
	return mcpserver.Deps{
		Database: database,
		ToolDeps: mcpserver.ToolDeps{
			Calls: repository.NewMCPRepository(database),
			Contacts: mcpcontacts.ContactToolDeps{
				Contacts:   contactService,
				Methods:    handlersCore.ContactMethods,
				Households: handlersCore.Households,
			},
			Notes: handlersCore.Notes,
			Interactions: mcpinteractions.InteractionToolDeps{
				Contacts: contactService,
				Content:  handlersCore.InteractionContent,
				Log:      logInteraction,
			},
		},
	}
}
