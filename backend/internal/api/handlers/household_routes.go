package handlers

import "github.com/gin-gonic/gin"

// RegisterHouseholdRoutes wires the household and holiday card routes onto a
// group whose middleware already enforces the global API key:
//
//   - GET  /api/v1/holiday-cards/:year
//   - PUT  /api/v1/holiday-cards/:year/households/:id
//   - POST /api/v1/holiday-cards/:year/mark-all-sent
//   - POST /api/v1/holiday-cards/:year/received
//   - GET  /api/v1/holiday-cards/:year/export
//   - GET  /api/v1/households/search
//   - POST /api/v1/households
//   - GET  /api/v1/households/:id
//   - PUT  /api/v1/households/:id
//   - PUT  /api/v1/households/:id/members/:contactId/location
//   - GET  /api/v1/contacts/:id/household
//   - PUT  /api/v1/contacts/:id/mailing-address
func RegisterHouseholdRoutes(v1 *gin.RouterGroup, handler *HouseholdHandler) {
	cards := v1.Group("/holiday-cards")
	cards.GET("/:year", handler.GetYear)
	cards.PUT("/:year/households/:id", handler.SetCard)
	cards.POST("/:year/mark-all-sent", handler.MarkAllSent)
	cards.POST("/:year/received", handler.LogReceived)
	cards.GET("/:year/export", handler.Export)

	households := v1.Group("/households")
	households.GET("/search", handler.Search)
	households.POST("", handler.CreateHousehold)
	households.GET("/:id", handler.GetHousehold)
	households.PUT("/:id", handler.UpdateHousehold)
	households.PUT("/:id/members/:contactId/location", handler.AdoptAddressCity)

	contacts := v1.Group("/contacts")
	contacts.GET("/:id/household", handler.GetContactHousehold)
	contacts.PUT("/:id/mailing-address", handler.SetContactMailingAddress)
}
