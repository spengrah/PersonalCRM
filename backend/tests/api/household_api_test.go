//go:build integration_testdb

package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/api"
	"personal-crm/backend/internal/api/handlers"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/internal/synthetic/factory"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type householdAPI struct {
	t      *testing.T
	router *gin.Engine
}

func (a householdAPI) do(method, path string, body any) (int, map[string]any) {
	a.t.Helper()
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		raw, err := json.Marshal(body)
		require.NoError(a.t, err)
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	a.router.ServeHTTP(rec, req)
	var envelope map[string]any
	require.NoError(a.t, json.Unmarshal(rec.Body.Bytes(), &envelope), rec.Body.String())
	return rec.Code, envelope
}

func errorCode(envelope map[string]any) string {
	e, _ := envelope["error"].(map[string]any)
	code, _ := e["code"].(string)
	return code
}

func data(envelope map[string]any) map[string]any {
	d, _ := envelope["data"].(map[string]any)
	return d
}

// The household and holiday card routes through the production registration
// seam, on the real service, repositories and PostgreSQL.
func TestHouseholdAPI(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h := synthetic.NewHarnessForNamespace(t, ctx, "hhapi-"+uuid.NewString()[:8], factory.DefaultSeed)
	gen := h.Generator()
	svc := service.NewHouseholdService(h.Database(), h.ContactService(), accelerated.GetCurrentTime)
	router := gin.New()
	router.Use(api.RequestIDMiddleware())
	handlers.RegisterHouseholdRoutes(router.Group("/api/v1"), handlers.NewHouseholdHandler(svc))
	a := householdAPI{t: t, router: router}
	cur := accelerated.GetCurrentTime().Year()
	year := strconv.Itoa(cur - 5)

	contact, err := h.SeedContact(ctx, gen.Contact(factory.WithLocation("Denver, CO")))
	require.NoError(t, err)
	address := map[string]any{"address_1": "PO Box 88", "city": "Taos", "state": "NM", "zip": "87571", "country": "United States"}

	t.Run("year bounds", func(t *testing.T) {
		// spec: OCC-006.future-year-refused
		code, env := a.do(http.MethodGet, "/api/v1/holiday-cards/"+strconv.Itoa(cur+1), nil)
		assert.Equal(t, http.StatusBadRequest, code)
		assert.Equal(t, api.ErrCodeValidation, errorCode(env))
		// spec: OCC-006.past-year-writable
		code, env = a.do(http.MethodGet, "/api/v1/holiday-cards/"+year, nil)
		require.Equal(t, http.StatusOK, code)
		assert.EqualValues(t, cur, data(env)["current_year"])
	})

	var householdID string
	t.Run("households are created with members and refused when invalid", func(t *testing.T) {
		// spec: OCC-017.blank-envelope-refused
		code, env := a.do(http.MethodPost, "/api/v1/households", map[string]any{"envelope_name": "  ", "address": address, "contact_ids": []string{}})
		assert.Equal(t, http.StatusBadRequest, code)
		assert.Equal(t, api.ErrCodeValidation, errorCode(env))
		// spec: OCC-017.unknown-contact-refused
		code, _ = a.do(http.MethodPost, "/api/v1/households", map[string]any{"envelope_name": gen.Prefix() + "api", "contact_ids": []string{uuid.NewString()}})
		assert.Equal(t, http.StatusBadRequest, code)

		code, env = a.do(http.MethodPost, "/api/v1/households", map[string]any{"envelope_name": gen.Prefix() + "api", "address": address, "contact_ids": []string{contact.ID.String()}})
		require.Equal(t, http.StatusCreated, code)
		d := data(env)
		householdID, _ = d["id"].(string)
		assert.Equal(t, true, d["has_address"])
		assert.Equal(t, "Taos, NM", d["location_label"])
		require.Len(t, d["stale"], 1, "the member's Location names another city")

		code, _ = a.do(http.MethodGet, "/api/v1/households/"+uuid.NewString(), nil)
		assert.Equal(t, http.StatusNotFound, code)
	})

	t.Run("card state", func(t *testing.T) {
		// spec: OCC-017.sent-when-not-sending-conflicts
		code, env := a.do(http.MethodPut, "/api/v1/holiday-cards/"+year+"/households/"+householdID, map[string]any{"sent": true})
		assert.Equal(t, http.StatusConflict, code)
		assert.Equal(t, api.ErrCodeConflict, errorCode(env))

		code, env = a.do(http.MethodPut, "/api/v1/holiday-cards/"+year+"/households/"+householdID, map[string]any{"sending": true})
		require.Equal(t, http.StatusOK, code)
		assert.Equal(t, true, data(env)["sending"])

		code, env = a.do(http.MethodGet, "/api/v1/holiday-cards/"+year, nil)
		require.Equal(t, http.StatusOK, code)
		totals, _ := data(env)["totals"].(map[string]any)
		assert.EqualValues(t, 1, totals["sending"])
		assert.EqualValues(t, 1, totals["addressed"])

		code, env = a.do(http.MethodPost, "/api/v1/holiday-cards/"+year+"/mark-all-sent", nil)
		require.Equal(t, http.StatusOK, code)
		assert.EqualValues(t, 1, data(env)["marked"])
	})

	t.Run("export", func(t *testing.T) {
		// spec: OCC-009.exact-header, OCC-009.filename-names-year
		code, env := a.do(http.MethodGet, "/api/v1/holiday-cards/"+year+"/export", nil)
		require.Equal(t, http.StatusOK, code)
		d := data(env)
		assert.Equal(t, "holiday-cards-"+year+".csv", d["filename"])
		csvText, _ := d["csv"].(string)
		assert.True(t, strings.HasPrefix(csvText, "Name on Envelope,Address 1,Address 2,City,State,Zip,Country,Email,Phone\n"), csvText)
		assert.EqualValues(t, 1, d["exported"])
		require.Len(t, d["warnings"], 1)
	})

	t.Run("logging a received card", func(t *testing.T) {
		// spec: OCC-017.log-card-needs-one-target
		code, _ := a.do(http.MethodPost, "/api/v1/holiday-cards/"+year+"/received", map[string]any{})
		assert.Equal(t, http.StatusBadRequest, code)
		code, env := a.do(http.MethodPost, "/api/v1/holiday-cards/"+year+"/received", map[string]any{"contact_id": contact.ID.String()})
		require.Equal(t, http.StatusOK, code)
		assert.Equal(t, householdID, data(env)["household_id"])
	})

	t.Run("search", func(t *testing.T) {
		code, env := a.do(http.MethodGet, "/api/v1/households/search?q="+gen.Prefix()+"api", nil)
		require.Equal(t, http.StatusOK, code)
		matches, _ := data(env)["households"].([]any)
		require.Len(t, matches, 1)
		// spec: OCC-027.search-names-city
		match, _ := matches[0].(map[string]any)
		assert.Equal(t, "Taos, NM", match["location_label"])

		code, _ = a.do(http.MethodPost, "/api/v1/households", map[string]any{"envelope_name": gen.Prefix() + "stateonly", "address": map[string]any{"state": "NM"}, "contact_ids": []string{}})
		require.Equal(t, http.StatusCreated, code)
		code, env = a.do(http.MethodGet, "/api/v1/households/search?q="+gen.Prefix()+"stateonly", nil)
		require.Equal(t, http.StatusOK, code)
		matches, _ = data(env)["households"].([]any)
		require.Len(t, matches, 1)
		match, _ = matches[0].(map[string]any)
		assert.Empty(t, match["location_label"], "an address with no city has no label")
	})

	t.Run("the contact's household carries the current year's card", func(t *testing.T) {
		// spec: OCC-027.card-is-current-year
		code, env := a.do(http.MethodGet, "/api/v1/contacts/"+contact.ID.String()+"/household", nil)
		require.Equal(t, http.StatusOK, code)
		card, _ := data(env)["card"].(map[string]any)
		assert.EqualValues(t, cur, card["year"])
		assert.Equal(t, false, card["sending"])

		// spec: OCC-005.save-with-year-sending
		joiner, err := h.SeedContact(ctx, gen.Contact())
		require.NoError(t, err)
		code, _ = a.do(http.MethodPut, "/api/v1/households/"+householdID, map[string]any{
			"envelope_name": gen.Prefix() + "api", "address": address,
			"contact_ids": []string{contact.ID.String(), joiner.ID.String()}, "sending_year": cur,
		})
		require.Equal(t, http.StatusOK, code)
		code, env = a.do(http.MethodGet, "/api/v1/contacts/"+joiner.ID.String()+"/household", nil)
		require.Equal(t, http.StatusOK, code)
		card, _ = data(env)["card"].(map[string]any)
		assert.Equal(t, true, card["sending"], "the save put the household on this year's list as Sending")
		joined, _ := data(env)["household"].(map[string]any)
		assert.Equal(t, householdID, joined["id"])
	})

	t.Run("contact mailing address and the Location offer", func(t *testing.T) {
		loner, err := h.SeedContact(ctx, gen.Contact())
		require.NoError(t, err)
		code, env := a.do(http.MethodGet, "/api/v1/contacts/"+loner.ID.String()+"/household", nil)
		require.Equal(t, http.StatusOK, code)
		assert.Nil(t, data(env)["household"])

		code, env = a.do(http.MethodPut, "/api/v1/contacts/"+loner.ID.String()+"/mailing-address", address)
		require.Equal(t, http.StatusOK, code)
		created, _ := data(env)["household"].(map[string]any)
		require.NotNil(t, created)
		assert.Equal(t, loner.FullName, created["envelope_name"])

		// spec: OCC-017.location-offer-member-only
		offer := map[string]any{"location": "Taos, NM"}
		code, _ = a.do(http.MethodPut, "/api/v1/households/"+householdID+"/members/"+loner.ID.String()+"/location", offer)
		assert.Equal(t, http.StatusNotFound, code)
		// spec: OCC-017.stale-location-offer-conflicts
		code, env = a.do(http.MethodPut, "/api/v1/households/"+householdID+"/members/"+contact.ID.String()+"/location", map[string]any{"location": "Santa Fe, NM"})
		assert.Equal(t, http.StatusConflict, code)
		assert.Equal(t, api.ErrCodeConflict, errorCode(env))
		code, env = a.do(http.MethodPut, "/api/v1/households/"+householdID+"/members/"+contact.ID.String()+"/location", offer)
		require.Equal(t, http.StatusOK, code)
		assert.Empty(t, data(env)["stale"])
	})
}
