//go:build integration_testdb

package mcphouseholds

import (
	"fmt"
	"regexp"
	"testing"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gotCard is one year's card state as the agent receives it.
type gotCard struct {
	Year          int   `json:"year"`
	SendingChoice *bool `json:"sending_choice"`
	Sending       bool  `json:"sending"`
	Sent          bool  `json:"sent"`
	Received      bool  `json:"received"`
}

// gotCards is get_holiday_cards' result as the agent receives it.
type gotCards struct {
	Household *struct {
		ID           uuid.UUID         `json:"id"`
		EnvelopeName string            `json:"envelope_name"`
		Address      map[string]string `json:"address"`
	} `json:"household"`
	Cards []gotCard `json:"cards"`
}

// TestGetHolidayCards observes get_holiday_cards naming a household, its
// envelope name and address, and its stored Sending choice, effective
// Sending, I sent and They sent for a year or the last three years.
func TestGetHolidayCards(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	year := thisYear()
	c := f.seed(t)
	hid := f.household(t, "The Card Family", service.Address{Address1: "1 Example Way", City: "Springfield", Zip: "00001"}, c.ID)
	// Last year Spencer sent a card and received one; this year he has
	// chosen nothing, so Sending follows last year's I sent.
	_, err := f.gui.SetCard(f.ctx, hid, year-1, service.CardPatch{Sending: ptr(true), Sent: ptr(true), Received: ptr(true)})
	require.NoError(t, err)
	wantRecent := []gotCard{
		{Year: year, Sending: true},
		{Year: year - 1, SendingChoice: ptr(true), Sending: true, Sent: true, Received: true},
		{Year: year - 2},
	}
	wantAddress := map[string]string{"address_1": "1 Example Way", "city": "Springfield", "zip": "00001"}

	t.Run("by contact, with no year", func(t *testing.T) {
		// spec: MCP-013.household-and-address, MCP-013.card-state
		var got gotCards
		f.OK(t, "get_holiday_cards", `{"intent":"plan cards","contact_id":"`+c.ID.String()+`"}`, &got)
		require.NotNil(t, got.Household)
		assert.Equal(t, hid, got.Household.ID)
		assert.Equal(t, "The Card Family", got.Household.EnvelopeName)
		assert.Equal(t, wantAddress, got.Household.Address)
		assert.Equal(t, wantRecent, got.Cards)
	})

	t.Run("by household, for one year", func(t *testing.T) {
		// spec: MCP-013.household-and-address, MCP-013.card-state
		var got gotCards
		f.OK(t, "get_holiday_cards", fmt.Sprintf(`{"intent":"plan cards","household_id":"%s","year":%d}`, hid, year-1), &got)
		require.NotNil(t, got.Household)
		assert.Equal(t, hid, got.Household.ID)
		assert.Equal(t, wantAddress, got.Household.Address)
		assert.Equal(t, []gotCard{wantRecent[1]}, got.Cards)
	})

	t.Run("a contact in no household", func(t *testing.T) {
		alone := f.seed(t)
		var got gotCards
		f.OK(t, "get_holiday_cards", `{"intent":"plan cards","contact_id":"`+alone.ID.String()+`"}`, &got)
		assert.Nil(t, got.Household)
		assert.Empty(t, got.Cards)
	})
}

// cardChange is a holiday card change row's expected values.
func cardChange(householdID uuid.UUID, field string, year int, previous, current *bool) mcptest.Change {
	value := func(v *bool) any {
		out := map[string]any{"year": float64(year), "value": nil}
		if v != nil {
			out["value"] = *v
		}
		return out
	}
	return mcptest.Change{Entity: string(mcp.EntityHolidayCard), EntityID: householdID, Field: field, Previous: value(previous), Current: value(current)}
}

// TestSetHolidayCard observes set_holiday_card's explicit transitions: the
// contact form accepts They sent true only, Sending is never turned off
// while I sent stands unless the same call unmarks it, I sent needs Sending,
// each changed stored field records its previous value, and no card change
// logs an interaction or changes cadence.
func TestSetHolidayCard(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	year := thisYear()

	t.Run("contact form with received: true, for a contact in no household", func(t *testing.T) {
		// spec: MCP-019.contact-form-received-only, MCP-019.received-contact, MCP-019.no-interaction, MCP-027.kinds
		c := f.seed(t)
		before := f.untouched(t, c.ID)

		var got struct {
			HouseholdID uuid.UUID `json:"household_id"`
			gotCard
		}
		call := f.write(t, "set_holiday_card", fmt.Sprintf(`"contact_id":"%s","year":%d,"received":true`, c.ID, year), &got)
		h := f.householdOf(t, c.ID)
		require.NotNil(t, h, "the contact got a one-person household")
		assert.Equal(t, c.FullName, h.EnvelopeName)
		assert.Equal(t, []uuid.UUID{c.ID}, memberIDs(h))
		assert.Equal(t, h.ID, got.HouseholdID)
		assert.True(t, got.Received)
		// spec: MCP-027.creations
		assert.Equal(t, []mcptest.Change{
			createdChange(h.ID, c.FullName, service.Address{}),
			{Entity: string(mcp.EntityHolidayCard), EntityID: h.ID, Field: mcp.FieldRow, Current: map[string]any{"year": float64(year)}},
			cardChange(h.ID, mcp.FieldHolidayCardReceived, year, ptr(false), ptr(true)),
			{Entity: string(mcp.EntityHouseholdMember), EntityID: c.ID, Field: mcp.FieldHouseholdMemberHouseholdID, Previous: nil, Current: h.ID.String()},
		}, call.Changes)
		assert.Equal(t, before, f.untouched(t, c.ID))
	})

	t.Run("contact form with sent", func(t *testing.T) {
		// spec: MCP-019.contact-form-received-only
		c := f.seed(t)
		text := f.refusedWrite(t, "set_holiday_card", fmt.Sprintf(`"contact_id":"%s","year":%d,"sent":true`, c.ID, year))
		assert.Contains(t, text, "household_id")
		assert.Nil(t, f.householdOf(t, c.ID))
	})

	t.Run("sending false while sent is recorded", func(t *testing.T) {
		// spec: MCP-019.sending-false-needs-unsent
		hid := f.household(t, "The Sent Family", service.Address{})
		_, err := f.gui.SetCard(f.ctx, hid, year, service.CardPatch{Sending: ptr(true), Sent: ptr(true)})
		require.NoError(t, err)

		text := f.refusedWrite(t, "set_holiday_card", fmt.Sprintf(`"household_id":"%s","year":%d,"sending":false`, hid, year))
		assertNamesFieldValue(t, text, "sent", "false")
		assert.Equal(t, service.CardYear{Year: year, Sending: true, Sent: true}, f.stored(t, hid).History[0])
	})

	t.Run("sending false with sent false", func(t *testing.T) {
		// spec: MCP-019.sending-false-needs-unsent, MCP-019.no-interaction, MCP-027.kinds
		c := f.seed(t)
		hid := f.household(t, "The Unsent Family", service.Address{}, c.ID)
		_, err := f.gui.SetCard(f.ctx, hid, year, service.CardPatch{Sending: ptr(true), Sent: ptr(true)})
		require.NoError(t, err)
		before := f.untouched(t, c.ID)

		call := f.write(t, "set_holiday_card", fmt.Sprintf(`"household_id":"%s","year":%d,"sending":false,"sent":false`, hid, year), &struct{}{})
		assert.ElementsMatch(t, []mcptest.Change{
			cardChange(hid, mcp.FieldHolidayCardSending, year, ptr(true), ptr(false)),
			cardChange(hid, mcp.FieldHolidayCardSent, year, ptr(true), ptr(false)),
		}, call.Changes)
		assert.Equal(t, service.CardYear{Year: year}, f.stored(t, hid).History[0])
		assert.Equal(t, before, f.untouched(t, c.ID))
	})

	t.Run("sent true without Sending", func(t *testing.T) {
		// spec: MCP-019.sent-needs-sending
		hid := f.household(t, "The Unplanned Family", service.Address{})
		text := f.refusedWrite(t, "set_holiday_card", fmt.Sprintf(`"household_id":"%s","year":%d,"sent":true`, hid, year))
		assertNamesFieldValue(t, text, "sending", "true")
		assert.Empty(t, f.stored(t, hid).History)
	})

	t.Run("a GUI change between the agent's read and its write: the row records the GUI's value as previous", func(t *testing.T) {
		// spec: MCP-027.previous-from-service
		hid := f.household(t, "The Raced Family", service.Address{})
		var read gotCards
		f.OK(t, "get_holiday_cards", fmt.Sprintf(`{"intent":"plan cards","household_id":"%s","year":%d}`, hid, year), &read)
		require.Nil(t, read.Cards[0].SendingChoice)
		_, err := f.gui.SetCard(f.ctx, hid, year, service.CardPatch{Sending: ptr(false)})
		require.NoError(t, err)

		call := f.write(t, "set_holiday_card", fmt.Sprintf(`"household_id":"%s","year":%d,"sending":true`, hid, year), &struct{}{})
		assert.Equal(t, []mcptest.Change{cardChange(hid, mcp.FieldHolidayCardSending, year, ptr(false), ptr(true))}, call.Changes)
	})
}

// assertNamesFieldValue asserts that a refusal's corrective instruction
// names field together with value: the field, then the value, joined by a
// colon, an equals sign or "to", each name optionally quoted, as in
// "sent: false" or "set sent to false". Wording around the pair is free,
// and a field or a value named elsewhere in the message does not satisfy
// it.
func assertNamesFieldValue(t *testing.T, text, field, value string) {
	t.Helper()
	quote := "[`\"']?"
	pair := regexp.MustCompile(`\b` + regexp.QuoteMeta(field) + `\b` + quote + `\s*(?::|=|\sto\s)\s*` + quote + regexp.QuoteMeta(value) + `\b`)
	assert.Regexp(t, pair, text, "the refusal tells the agent to set %s to %s", field, value)
}
