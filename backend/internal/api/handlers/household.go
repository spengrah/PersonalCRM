package handlers

import (
	"errors"
	"net/http"

	"personal-crm/backend/internal/api"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/service"

	"github.com/gin-gonic/gin"
	"github.com/go-playground/validator/v10"
	"github.com/google/uuid"
)

// HouseholdHandler serves households, the contact page's mailing address,
// and the Holiday Cards tab.
type HouseholdHandler struct {
	households *service.HouseholdService
	validator  *validator.Validate
}

// NewHouseholdHandler constructs the handler.
func NewHouseholdHandler(households *service.HouseholdService) *HouseholdHandler {
	if households == nil {
		panic("NewHouseholdHandler: households is required")
	}
	return &HouseholdHandler{households: households, validator: sharedValidator}
}

// respondHouseholdError maps the household service's errors to statuses.
func respondHouseholdError(c *gin.Context, err error, resource string) {
	switch {
	case errors.Is(err, db.ErrNotFound):
		api.SendNotFound(c, resource)
	case errors.Is(err, service.ErrHolidayCardYearOutOfRange),
		errors.Is(err, service.ErrEnvelopeNameRequired),
		errors.Is(err, service.ErrHouseholdUnknownContacts),
		errors.Is(err, service.ErrHouseholdNoCity),
		errors.Is(err, service.ErrLogCardTarget):
		api.SendValidationError(c, "Validation failed", err.Error())
	case errors.Is(err, service.ErrHolidayCardNotSending),
		errors.Is(err, service.ErrLocationOfferChanged):
		api.SendConflict(c, err.Error())
	case errors.Is(err, service.ErrNotHouseholdMember):
		api.SendNotFound(c, "Household member")
	default:
		api.RespondInternal(c, err)
	}
}

func bindValid(c *gin.Context, h *HouseholdHandler, req any) bool {
	if err := c.ShouldBindJSON(req); err != nil {
		api.SendValidationError(c, "Invalid request body", err.Error())
		return false
	}
	if err := h.validator.Struct(req); err != nil {
		api.SendValidationError(c, "Validation failed", err.Error())
		return false
	}
	return true
}

func addressFromRequest(a MailingAddress) service.Address {
	return service.Address{Address1: a.Address1, Address2: a.Address2, City: a.City, State: a.State, Zip: a.Zip, Country: a.Country}
}

func addressToResponse(a service.Address) MailingAddress {
	return MailingAddress{Address1: a.Address1, Address2: a.Address2, City: a.City, State: a.State, Zip: a.Zip, Country: a.Country}
}

func membersToResponse(members []service.HouseholdMember) []HouseholdMemberResponse {
	out := make([]HouseholdMemberResponse, 0, len(members))
	for _, m := range members {
		out = append(out, HouseholdMemberResponse{ContactID: m.ContactID.String(), FullName: m.FullName, Location: m.Location})
	}
	return out
}

func staleToResponse(stale []service.StaleLocation) []StaleLocationResponse {
	out := make([]StaleLocationResponse, 0, len(stale))
	for _, s := range stale {
		out = append(out, StaleLocationResponse{ContactID: s.ContactID.String(), FullName: s.FullName, Location: s.Location})
	}
	return out
}

func householdToResponse(d *service.HouseholdDetail) *HouseholdResponse {
	if d == nil {
		return nil
	}
	out := &HouseholdResponse{
		ID: d.ID.String(), EnvelopeName: d.EnvelopeName, Address: addressToResponse(d.Address), HasAddress: d.HasAddress,
		Contacts: membersToResponse(d.Members), Stale: staleToResponse(d.Stale), LocationLabel: d.LocationLabel,
		Suggestions: make([]RelatedContactResponse, 0, len(d.Suggestions)), History: make([]HolidayCardStateResponse, 0, len(d.History)),
	}
	for _, s := range d.Suggestions {
		out.Suggestions = append(out.Suggestions, RelatedContactResponse{
			ContactID: s.ContactID.String(), FullName: s.FullName, Relation: s.Relation, MemberID: s.MemberID.String(), MemberName: s.MemberName,
			EnvelopeName: s.HouseholdEnvelopeName,
		})
	}
	for _, y := range d.History {
		out.History = append(out.History, cardToResponse(y))
	}
	return out
}

func cardToResponse(c service.CardYear) HolidayCardStateResponse {
	return HolidayCardStateResponse{Year: c.Year, Sending: c.Sending, Sent: c.Sent, Received: c.Received}
}

func contactHouseholdToResponse(d *service.ContactHousehold) ContactHouseholdResponse {
	return ContactHouseholdResponse{Household: householdToResponse(d.Household), Card: cardToResponse(d.Card)}
}

func householdInput(req HouseholdRequest) (service.HouseholdInput, error) {
	ids := make([]uuid.UUID, 0, len(req.ContactIDs))
	for _, raw := range req.ContactIDs {
		id, err := uuid.Parse(raw)
		if err != nil {
			return service.HouseholdInput{}, err
		}
		ids = append(ids, id)
	}
	return service.HouseholdInput{EnvelopeName: req.EnvelopeName, Address: addressFromRequest(req.Address), ContactIDs: ids, SendingYear: req.SendingYear}, nil
}

// GetYear returns one year's holiday card list.
// @Summary Holiday card list for a year
// @Tags holiday-cards
// @Produce json
// @Param year path int true "Year"
// @Success 200 {object} api.APIResponse{data=HolidayCardYearResponse}
// @Failure 400 {object} api.APIResponse{error=api.APIError}
// @Router /holiday-cards/{year} [get]
func (h *HouseholdHandler) GetYear(c *gin.Context) {
	year, ok := api.ParseIntParam(c, "year")
	if !ok {
		return
	}
	list, err := h.households.GetYear(c.Request.Context(), year)
	if err != nil {
		respondHouseholdError(c, err, "Holiday card year")
		return
	}
	resp := HolidayCardYearResponse{
		Year: list.Year, CurrentYear: list.CurrentYear,
		Totals: HolidayCardTotalsResponse{Sending: list.Totals.Sending, Addressed: list.Totals.Addressed, Sent: list.Totals.Sent, Received: list.Totals.Received},
		Rows:   make([]HolidayCardRowResponse, 0, len(list.Rows)),
	}
	for _, r := range list.Rows {
		resp.Rows = append(resp.Rows, HolidayCardRowResponse{
			HouseholdID: r.HouseholdID.String(), EnvelopeName: r.EnvelopeName, Contacts: membersToResponse(r.Members),
			Address: addressToResponse(r.Address), HasAddress: r.HasAddress, Stale: staleToResponse(r.Stale),
			LastYearSent: r.LastYearSent, LastYearReceived: r.LastYearReceived,
			Sending: r.Sending, Sent: r.Sent, Received: r.Received,
		})
	}
	api.SendSuccess(c, http.StatusOK, resp, nil)
}

// SetCard changes a household's card state for a year.
// @Summary Set a household's holiday card state
// @Tags holiday-cards
// @Accept json
// @Produce json
// @Param year path int true "Year"
// @Param id path string true "Household ID"
// @Param request body HolidayCardPatchRequest true "Fields to change"
// @Success 200 {object} api.APIResponse{data=HolidayCardStateResponse}
// @Failure 400 {object} api.APIResponse{error=api.APIError}
// @Failure 404 {object} api.APIResponse{error=api.APIError}
// @Failure 409 {object} api.APIResponse{error=api.APIError}
// @Router /holiday-cards/{year}/households/{id} [put]
func (h *HouseholdHandler) SetCard(c *gin.Context) {
	year, ok := api.ParseIntParam(c, "year")
	if !ok {
		return
	}
	id, ok := api.ParseUUIDParam(c, "id", "household")
	if !ok {
		return
	}
	var req HolidayCardPatchRequest
	if !bindValid(c, h, &req) {
		return
	}
	state, err := h.households.SetCard(c.Request.Context(), id, year, service.CardPatch{Sending: req.Sending, Sent: req.Sent, Received: req.Received})
	if err != nil {
		respondHouseholdError(c, err, "Household")
		return
	}
	api.SendSuccess(c, http.StatusOK, cardToResponse(state), nil)
}

// MarkAllSent marks I sent on every Sending household with an address.
// @Summary Mark every addressed Sending household sent
// @Tags holiday-cards
// @Produce json
// @Param year path int true "Year"
// @Success 200 {object} api.APIResponse{data=HolidayCardMarkAllSentResponse}
// @Failure 400 {object} api.APIResponse{error=api.APIError}
// @Router /holiday-cards/{year}/mark-all-sent [post]
func (h *HouseholdHandler) MarkAllSent(c *gin.Context) {
	year, ok := api.ParseIntParam(c, "year")
	if !ok {
		return
	}
	marked, err := h.households.MarkAllSent(c.Request.Context(), year)
	if err != nil {
		respondHouseholdError(c, err, "Holiday card year")
		return
	}
	api.SendSuccess(c, http.StatusOK, HolidayCardMarkAllSentResponse{Marked: marked}, nil)
}

// LogReceived marks They sent on a household, or on a contact's household.
// @Summary Log a card someone sent
// @Tags holiday-cards
// @Accept json
// @Produce json
// @Param year path int true "Year"
// @Param request body HolidayCardLogReceivedRequest true "Household or contact"
// @Success 200 {object} api.APIResponse{data=HolidayCardLogReceivedResponse}
// @Failure 400 {object} api.APIResponse{error=api.APIError}
// @Failure 404 {object} api.APIResponse{error=api.APIError}
// @Router /holiday-cards/{year}/received [post]
func (h *HouseholdHandler) LogReceived(c *gin.Context) {
	year, ok := api.ParseIntParam(c, "year")
	if !ok {
		return
	}
	var req HolidayCardLogReceivedRequest
	if !bindValid(c, h, &req) {
		return
	}
	parse := func(raw *string) *uuid.UUID {
		if raw == nil {
			return nil
		}
		id := uuid.MustParse(*raw) // validated as a uuid above
		return &id
	}
	householdID, err := h.households.LogReceived(c.Request.Context(), year, parse(req.HouseholdID), parse(req.ContactID))
	if err != nil {
		respondHouseholdError(c, err, "Household or contact")
		return
	}
	api.SendSuccess(c, http.StatusOK, HolidayCardLogReceivedResponse{HouseholdID: householdID.String()}, nil)
}

// Export returns the year's mailing list as CSV with the export report.
// @Summary Export the year's mailing list
// @Tags holiday-cards
// @Produce json
// @Param year path int true "Year"
// @Success 200 {object} api.APIResponse{data=HolidayCardExportResponse}
// @Failure 400 {object} api.APIResponse{error=api.APIError}
// @Router /holiday-cards/{year}/export [get]
func (h *HouseholdHandler) Export(c *gin.Context) {
	year, ok := api.ParseIntParam(c, "year")
	if !ok {
		return
	}
	exp, err := h.households.Export(c.Request.Context(), year)
	if err != nil {
		respondHouseholdError(c, err, "Holiday card year")
		return
	}
	resp := HolidayCardExportResponse{
		Filename: exp.Filename, CSV: exp.CSV, Exported: exp.Exported,
		LeftOut:  make([]HolidayCardExportOmissionResponse, 0, len(exp.LeftOut)),
		Warnings: make([]HolidayCardExportWarningResponse, 0, len(exp.Warnings)),
	}
	for _, o := range exp.LeftOut {
		resp.LeftOut = append(resp.LeftOut, HolidayCardExportOmissionResponse{HouseholdID: o.HouseholdID.String(), EnvelopeName: o.EnvelopeName, Reason: o.Reason})
	}
	for _, w := range exp.Warnings {
		resp.Warnings = append(resp.Warnings, HolidayCardExportWarningResponse{HouseholdID: w.HouseholdID.String(), EnvelopeName: w.EnvelopeName, Stale: staleToResponse(w.Stale)})
	}
	api.SendSuccess(c, http.StatusOK, resp, nil)
}

// Search finds households and contacts by name.
// @Summary Search households and contacts
// @Tags households
// @Produce json
// @Param q query string true "Name or part of one"
// @Success 200 {object} api.APIResponse{data=HouseholdSearchResponse}
// @Router /households/search [get]
func (h *HouseholdHandler) Search(c *gin.Context) {
	res, err := h.households.Search(c.Request.Context(), c.Query("q"))
	if err != nil {
		api.RespondInternal(c, err)
		return
	}
	resp := HouseholdSearchResponse{
		Households: make([]HouseholdMatchResponse, 0, len(res.Households)),
		Contacts:   make([]ContactHouseholdMatchResponse, 0, len(res.Contacts)),
	}
	for _, m := range res.Households {
		resp.Households = append(resp.Households, HouseholdMatchResponse{
			ID: m.ID.String(), EnvelopeName: m.EnvelopeName, LocationLabel: m.LocationLabel, Contacts: membersToResponse(m.Members),
		})
	}
	for _, m := range res.Contacts {
		var householdID *string
		if m.HouseholdID != nil {
			s := m.HouseholdID.String()
			householdID = &s
		}
		resp.Contacts = append(resp.Contacts, ContactHouseholdMatchResponse{ID: m.ID.String(), FullName: m.FullName, HouseholdID: householdID, EnvelopeName: m.EnvelopeName})
	}
	api.SendSuccess(c, http.StatusOK, resp, nil)
}

// GetHousehold returns one household.
// @Summary Get a household
// @Tags households
// @Produce json
// @Param id path string true "Household ID"
// @Success 200 {object} api.APIResponse{data=HouseholdResponse}
// @Failure 404 {object} api.APIResponse{error=api.APIError}
// @Router /households/{id} [get]
func (h *HouseholdHandler) GetHousehold(c *gin.Context) {
	id, ok := api.ParseUUIDParam(c, "id", "household")
	if !ok {
		return
	}
	d, err := h.households.GetHousehold(c.Request.Context(), id)
	if err != nil {
		respondHouseholdError(c, err, "Household")
		return
	}
	api.SendSuccess(c, http.StatusOK, householdToResponse(d), nil)
}

// CreateHousehold creates a household.
// @Summary Create a household
// @Tags households
// @Accept json
// @Produce json
// @Param request body HouseholdRequest true "Household"
// @Success 201 {object} api.APIResponse{data=HouseholdResponse}
// @Failure 400 {object} api.APIResponse{error=api.APIError}
// @Router /households [post]
func (h *HouseholdHandler) CreateHousehold(c *gin.Context) {
	var req HouseholdRequest
	if !bindValid(c, h, &req) {
		return
	}
	in, err := householdInput(req)
	if err != nil {
		api.SendValidationError(c, "Validation failed", err.Error())
		return
	}
	d, err := h.households.CreateHousehold(c.Request.Context(), in)
	if err != nil {
		respondHouseholdError(c, err, "Household")
		return
	}
	api.SendSuccess(c, http.StatusCreated, householdToResponse(d), nil)
}

// UpdateHousehold rewrites a household's envelope name, address and members.
// @Summary Update a household
// @Tags households
// @Accept json
// @Produce json
// @Param id path string true "Household ID"
// @Param request body HouseholdRequest true "Household"
// @Success 200 {object} api.APIResponse{data=HouseholdResponse}
// @Failure 400 {object} api.APIResponse{error=api.APIError}
// @Failure 404 {object} api.APIResponse{error=api.APIError}
// @Router /households/{id} [put]
func (h *HouseholdHandler) UpdateHousehold(c *gin.Context) {
	id, ok := api.ParseUUIDParam(c, "id", "household")
	if !ok {
		return
	}
	var req HouseholdRequest
	if !bindValid(c, h, &req) {
		return
	}
	in, err := householdInput(req)
	if err != nil {
		api.SendValidationError(c, "Validation failed", err.Error())
		return
	}
	d, err := h.households.UpdateHousehold(c.Request.Context(), id, in)
	if err != nil {
		respondHouseholdError(c, err, "Household")
		return
	}
	api.SendSuccess(c, http.StatusOK, householdToResponse(d), nil)
}

// AdoptAddressCity sets a member's Location to the household address's city.
// @Summary Set a member's Location to the household's city
// @Tags households
// @Produce json
// @Param id path string true "Household ID"
// @Accept json
// @Param contactId path string true "Contact ID"
// @Param request body AdoptLocationRequest true "The Location the editor offered"
// @Success 200 {object} api.APIResponse{data=HouseholdResponse}
// @Failure 400 {object} api.APIResponse{error=api.APIError}
// @Failure 404 {object} api.APIResponse{error=api.APIError}
// @Failure 409 {object} api.APIResponse{error=api.APIError}
// @Router /households/{id}/members/{contactId}/location [put]
func (h *HouseholdHandler) AdoptAddressCity(c *gin.Context) {
	id, ok := api.ParseUUIDParam(c, "id", "household")
	if !ok {
		return
	}
	contactID, ok := api.ParseUUIDParam(c, "contactId", "contact")
	if !ok {
		return
	}
	var req AdoptLocationRequest
	if !bindValid(c, h, &req) {
		return
	}
	d, err := h.households.AdoptAddressCity(c.Request.Context(), id, contactID, req.Location)
	if err != nil {
		respondHouseholdError(c, err, "Household")
		return
	}
	api.SendSuccess(c, http.StatusOK, householdToResponse(d), nil)
}

// GetContactHousehold returns the household a contact belongs to.
// @Summary Get a contact's household
// @Tags households
// @Produce json
// @Param id path string true "Contact ID"
// @Success 200 {object} api.APIResponse{data=ContactHouseholdResponse}
// @Failure 404 {object} api.APIResponse{error=api.APIError}
// @Router /contacts/{id}/household [get]
func (h *HouseholdHandler) GetContactHousehold(c *gin.Context) {
	id, ok := api.ParseUUIDParam(c, "id", "contact")
	if !ok {
		return
	}
	d, err := h.households.GetContactHousehold(c.Request.Context(), id)
	if err != nil {
		respondHouseholdError(c, err, "Contact")
		return
	}
	api.SendSuccess(c, http.StatusOK, contactHouseholdToResponse(d), nil)
}

// SetContactMailingAddress writes a contact's mailing address.
// @Summary Set a contact's mailing address
// @Description Writes the address of the contact's household. A contact in no household gets a one-person household named for the contact.
// @Tags households
// @Accept json
// @Produce json
// @Param id path string true "Contact ID"
// @Param request body MailingAddress true "Address"
// @Success 200 {object} api.APIResponse{data=ContactHouseholdResponse}
// @Failure 400 {object} api.APIResponse{error=api.APIError}
// @Failure 404 {object} api.APIResponse{error=api.APIError}
// @Router /contacts/{id}/mailing-address [put]
func (h *HouseholdHandler) SetContactMailingAddress(c *gin.Context) {
	id, ok := api.ParseUUIDParam(c, "id", "contact")
	if !ok {
		return
	}
	var req MailingAddress
	if !bindValid(c, h, &req) {
		return
	}
	d, err := h.households.SetContactMailingAddress(c.Request.Context(), id, addressFromRequest(req))
	if err != nil {
		respondHouseholdError(c, err, "Contact")
		return
	}
	api.SendSuccess(c, http.StatusOK, contactHouseholdToResponse(d), nil)
}
