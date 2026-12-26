//go:build integration_testdb

package mcphouseholds

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type listedCardItem struct {
	HouseholdID  uuid.UUID `json:"household_id"`
	EnvelopeName struct {
		Text      string `json:"text"`
		Truncated bool   `json:"truncated"`
	} `json:"envelope_name"`
	Members []struct {
		ID       uuid.UUID `json:"id"`
		FullName string    `json:"full_name"`
	} `json:"members"`
	Address    map[string]string `json:"address"`
	HasAddress bool              `json:"has_address"`
	Stale      []struct {
		ContactID uuid.UUID `json:"contact_id"`
		FullName  string    `json:"full_name"`
		Location  string    `json:"location"`
	} `json:"stale"`
	Sending          bool `json:"sending"`
	Sent             bool `json:"sent"`
	Received         bool `json:"received"`
	LastYearSent     bool `json:"last_year_sent"`
	LastYearReceived bool `json:"last_year_received"`
}

type listedCardsPage struct {
	Items      []listedCardItem `json:"items"`
	NextCursor string           `json:"next_cursor"`
}

// TestListHolidayCards observes list_holiday_cards returning a year's
// households in deterministic order with all fields, supporting all three
// filters, pagination within MCP-008 limits, and refusing invalid years or
// filters.
func TestListHolidayCards(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	year := thisYear()

	cStale := f.seed(t)
	require.NoError(t, f.h.ContactService().SetLocation(f.ctx, cStale.ID, "Austin, TX"))
	cOther := f.seed(t)

	// Alpha: sending with address and stale member location, sent & received last year.
	hAlpha := f.household(t, "Alpha Family", service.Address{Address1: "100 Main St", City: "Chicago", State: "IL", Zip: "60601"}, cStale.ID)
	_, err := f.gui.SetCard(f.ctx, hAlpha, year-1, service.CardPatch{Sending: ptr(true), Sent: ptr(true), Received: ptr(true)})
	require.NoError(t, err)

	// Bravo: sending without an address (needs_address).
	hBravo := f.household(t, "Bravo Family", service.Address{}, cOther.ID)
	_, err = f.gui.SetCard(f.ctx, hBravo, year, service.CardPatch{Sending: ptr(true)})
	require.NoError(t, err)

	// Charlie: received and not sending (received_not_sending).
	hCharlie := f.household(t, "Charlie Family", service.Address{Address1: "200 Oak Ave", City: "Denver", State: "CO"})
	_, err = f.gui.SetCard(f.ctx, hCharlie, year, service.CardPatch{Sending: ptr(false), Received: ptr(true)})
	require.NoError(t, err)

	// Delta: sending with fresh address, already sent and received (excluded from needs_address and received_not_sending).
	hDelta := f.household(t, "Delta Family", service.Address{Address1: "300 Pine Rd", City: "Seattle", State: "WA"})
	_, err = f.gui.SetCard(f.ctx, hDelta, year, service.CardPatch{Sending: ptr(true), Sent: ptr(true), Received: ptr(true)})
	require.NoError(t, err)

	// Echo: not sending and without an address (excluded from sending and needs_address).
	hEcho := f.household(t, "Echo Family", service.Address{})
	_, err = f.gui.SetCard(f.ctx, hEcho, year, service.CardPatch{Sending: ptr(false)})
	require.NoError(t, err)

	t.Run("unfiltered default year returns all fields in deterministic order with no total", func(t *testing.T) {
		// spec: MCP-050.year-list-and-fields, MCP-008
		var raw map[string]json.RawMessage
		f.OK(t, "list_holiday_cards", `{"intent":"review holiday card list"}`, &raw)
		assert.NotContains(t, raw, "total")
		assert.NotContains(t, raw, "totals")

		var page listedCardsPage
		f.OK(t, "list_holiday_cards", `{"intent":"review holiday card list"}`, &page)
		require.Len(t, page.Items, 5)
		assert.Empty(t, page.NextCursor)
		assert.Equal(t, []uuid.UUID{hAlpha, hBravo, hCharlie, hDelta, hEcho}, cardItemIDs(page.Items))

		alpha := page.Items[0]
		assert.Equal(t, "Alpha Family", alpha.EnvelopeName.Text)
		require.Len(t, alpha.Members, 1)
		assert.Equal(t, cStale.ID, alpha.Members[0].ID)
		assert.Equal(t, map[string]string{"address_1": "100 Main St", "city": "Chicago", "state": "IL", "zip": "60601"}, alpha.Address)
		assert.True(t, alpha.HasAddress)
		require.Len(t, alpha.Stale, 1)
		assert.Equal(t, cStale.ID, alpha.Stale[0].ContactID)
		assert.Equal(t, "Austin, TX", alpha.Stale[0].Location)
		assert.True(t, alpha.Sending)
		assert.False(t, alpha.Sent)
		assert.False(t, alpha.Received)
		assert.True(t, alpha.LastYearSent)
		assert.True(t, alpha.LastYearReceived)

		bravo := page.Items[1]
		assert.Nil(t, bravo.Address)
		assert.False(t, bravo.HasAddress)
	})

	t.Run("filters", func(t *testing.T) {
		// spec: MCP-050.filters
		var sending listedCardsPage
		f.OK(t, "list_holiday_cards", fmt.Sprintf(`{"intent":"check sending","year":%d,"filter":"sending"}`, year), &sending)
		assert.Equal(t, []uuid.UUID{hAlpha, hBravo, hDelta}, cardItemIDs(sending.Items))

		// needs_address includes Sending households with no address OR a stale
		// address, and excludes non-Sending households with no address.
		var needsAddr listedCardsPage
		f.OK(t, "list_holiday_cards", fmt.Sprintf(`{"intent":"check missing or stale addresses","year":%d,"filter":"needs_address"}`, year), &needsAddr)
		assert.Equal(t, []uuid.UUID{hAlpha, hBravo}, cardItemIDs(needsAddr.Items))

		// received_not_sending excludes Sending households that also have Received=true.
		var recNotSending listedCardsPage
		f.OK(t, "list_holiday_cards", fmt.Sprintf(`{"intent":"check reciprocal","year":%d,"filter":"received_not_sending"}`, year), &recNotSending)
		assert.Equal(t, []uuid.UUID{hCharlie}, cardItemIDs(recNotSending.Items))

		text := f.Refused(t, "list_holiday_cards", `{"intent":"bad filter","filter":"bogus"}`)
		assert.Contains(t, text, "sending")
		assert.Contains(t, text, "needs_address")
		assert.Contains(t, text, "received_not_sending")
	})

	t.Run("pagination and cursor validation", func(t *testing.T) {
		// spec: MCP-050.paginated, MCP-008
		var p1, p2, p3 listedCardsPage
		f.OK(t, "list_holiday_cards", `{"intent":"page 1","limit":2}`, &p1)
		require.Len(t, p1.Items, 2)
		assert.Equal(t, []uuid.UUID{hAlpha, hBravo}, cardItemIDs(p1.Items))
		require.NotEmpty(t, p1.NextCursor)

		f.OK(t, "list_holiday_cards", fmt.Sprintf(`{"intent":"page 2","limit":2,"cursor":%q}`, p1.NextCursor), &p2)
		require.Len(t, p2.Items, 2)
		assert.Equal(t, []uuid.UUID{hCharlie, hDelta}, cardItemIDs(p2.Items))
		require.NotEmpty(t, p2.NextCursor)

		f.OK(t, "list_holiday_cards", fmt.Sprintf(`{"intent":"page 3","limit":2,"cursor":%q}`, p2.NextCursor), &p3)
		require.Len(t, p3.Items, 1)
		assert.Equal(t, []uuid.UUID{hEcho}, cardItemIDs(p3.Items))
		assert.Empty(t, p3.NextCursor)

		text := f.Refused(t, "list_holiday_cards", `{"intent":"bad cursor","cursor":"!!!not-valid!!!"}`)
		assert.Contains(t, text, "next_cursor")
	})

	t.Run("page bounds default 10 and max 25", func(t *testing.T) {
		// spec: MCP-050.paginated, MCP-008
		fb := newFixture(t)
		for i := range 27 {
			hid := fb.household(t, fmt.Sprintf("Household %02d", i), service.Address{})
			_, err := fb.gui.SetCard(fb.ctx, hid, year, service.CardPatch{Sending: ptr(true)})
			require.NoError(t, err)
		}

		var defPage listedCardsPage
		fb.OK(t, "list_holiday_cards", `{"intent":"default limit"}`, &defPage)
		assert.Len(t, defPage.Items, 10)
		assert.NotEmpty(t, defPage.NextCursor)

		var maxPage, tailPage listedCardsPage
		fb.OK(t, "list_holiday_cards", `{"intent":"over max limit","limit":50}`, &maxPage)
		assert.Len(t, maxPage.Items, 25)
		require.NotEmpty(t, maxPage.NextCursor)

		fb.OK(t, "list_holiday_cards", fmt.Sprintf(`{"intent":"tail page","limit":50,"cursor":%q}`, maxPage.NextCursor), &tailPage)
		assert.Len(t, tailPage.Items, 2)
		assert.Empty(t, tailPage.NextCursor)
	})

	t.Run("out-of-range year refused", func(t *testing.T) {
		// spec: MCP-050.year-list-and-fields
		text := f.Refused(t, "list_holiday_cards", fmt.Sprintf(`{"intent":"future year","year":%d}`, year+1))
		assert.Contains(t, text, "1900")
	})
}

func cardItemIDs(items []listedCardItem) []uuid.UUID {
	out := make([]uuid.UUID, len(items))
	for i, it := range items {
		out[i] = it.HouseholdID
	}
	return out
}

type markedResult struct {
	Year        int `json:"year"`
	MarkedCount int `json:"marked_count"`
	Households  []struct {
		HouseholdID  uuid.UUID `json:"household_id"`
		EnvelopeName string    `json:"envelope_name"`
	} `json:"households"`
}

// TestMarkAllCardsSent observes mark_all_cards_sent marking eligible
// households (both existing card rows and households carrying over effective
// Sending from last year), skipping ineligible households, succeeding with 0
// when nothing needs marking, recording change rows, and being atomically
// undone by revert_call.
func TestMarkAllCardsSent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	year := thisYear()

	addr := service.Address{Address1: "1 Example St", City: "Chicago", State: "IL"}

	// Existing card row: sending=true, sent=false, has address -> eligible (updated).
	hExisting := f.household(t, "Alpha Existing", addr)
	_, err := f.gui.SetCard(f.ctx, hExisting, year, service.CardPatch{Sending: ptr(true)})
	require.NoError(t, err)

	// Carry-over from last year: no current-year card row, last year sent=true, has address -> eligible (inserted).
	hCarryOver := f.household(t, "Bravo CarryOver", addr)
	_, err = f.gui.SetCard(f.ctx, hCarryOver, year-1, service.CardPatch{Sending: ptr(true), Sent: ptr(true)})
	require.NoError(t, err)

	// Sending without address -> skipped.
	hNoAddr := f.household(t, "Charlie NoAddress", service.Address{})
	_, err = f.gui.SetCard(f.ctx, hNoAddr, year, service.CardPatch{Sending: ptr(true)})
	require.NoError(t, err)

	// Not sending with address -> skipped.
	hNotSending := f.household(t, "Delta NotSending", addr)
	_, err = f.gui.SetCard(f.ctx, hNotSending, year, service.CardPatch{Sending: ptr(false)})
	require.NoError(t, err)

	// Already sent with address -> skipped.
	hAlreadySent := f.household(t, "Echo AlreadySent", addr)
	_, err = f.gui.SetCard(f.ctx, hAlreadySent, year, service.CardPatch{Sending: ptr(true), Sent: ptr(true)})
	require.NoError(t, err)

	// spec: MCP-051.marks-eligible-only, MCP-051.returns-changed, MCP-027.kinds, MCP-027.creations
	reqID := uuid.NewString()
	var got markedResult
	f.OK(t, "mark_all_cards_sent", fmt.Sprintf(`{"intent":"mark all holiday cards sent","request_id":%q}`, reqID), &got)
	call := f.LastCall(t)
	assert.Equal(t, year, got.Year)
	assert.Equal(t, 2, got.MarkedCount)
	require.Len(t, got.Households, 2)
	assert.Equal(t, hExisting, got.Households[0].HouseholdID)
	assert.Equal(t, "Alpha Existing", got.Households[0].EnvelopeName)
	assert.Equal(t, hCarryOver, got.Households[1].HouseholdID)
	assert.Equal(t, "Bravo CarryOver", got.Households[1].EnvelopeName)

	assert.Equal(t, []mcptest.Change{
		cardChange(hExisting, mcp.FieldHolidayCardSent, year, ptr(false), ptr(true)),
		{Entity: string(mcp.EntityHolidayCard), EntityID: hCarryOver, Field: mcp.FieldRow, Current: map[string]any{"year": float64(year)}},
		cardChange(hCarryOver, mcp.FieldHolidayCardSent, year, ptr(false), ptr(true)),
	}, call.Changes)

	// Confirm DB state: eligible are sent, ineligible untouched.
	assert.Equal(t, service.CardYear{Year: year, Sending: true, Sent: true}, f.stored(t, hExisting).History[0])
	assert.Equal(t, service.CardYear{Year: year, Sending: true, Sent: true}, f.stored(t, hCarryOver).History[0])
	assert.Equal(t, service.CardYear{Year: year, Sending: true, Sent: false}, f.stored(t, hNoAddr).History[0])
	assert.Equal(t, service.CardYear{Year: year, Sending: false, Sent: false}, f.stored(t, hNotSending).History[0])
	assert.Equal(t, service.CardYear{Year: year, Sending: true, Sent: true}, f.stored(t, hAlreadySent).History[0])

	// Calling again when nothing needs marking succeeds with 0 and no change rows.
	var noop markedResult
	noopCall := f.write(t, "mark_all_cards_sent", fmt.Sprintf(`"year":%d`, year), &noop)
	assert.Equal(t, year, noop.Year)
	assert.Equal(t, 0, noop.MarkedCount)
	assert.Empty(t, noop.Households)
	assert.Empty(t, noopCall.Changes)

	// spec: MCP-051.change-log-and-revert
	// Revert the first bulk mark: existing row returns to sent=false, newly
	// created carry-over row is deleted.
	var rev struct {
		Tool    string `json:"tool"`
		Changes []struct {
			Entity  string    `json:"entity"`
			ID      uuid.UUID `json:"id"`
			Field   string    `json:"field"`
			Year    int       `json:"year"`
			Removed bool      `json:"removed"`
		} `json:"changes"`
	}
	f.write(t, "revert_call", fmt.Sprintf(`"target_request_id":%q`, reqID), &rev)
	assert.Equal(t, "mark_all_cards_sent", rev.Tool)
	assert.Len(t, rev.Changes, 3)

	assert.Equal(t, service.CardYear{Year: year, Sending: true, Sent: false}, f.stored(t, hExisting).History[0])
	// Carry-over household still has effective Sending=true from last year,
	// Sent=false, and its current-year card row was deleted so SendingChoice is nil.
	var carryAfter gotCards
	f.OK(t, "get_holiday_cards", fmt.Sprintf(`{"intent":"check reverted carry-over","household_id":"%s","year":%d}`, hCarryOver, year), &carryAfter)
	require.Len(t, carryAfter.Cards, 1)
	assert.Nil(t, carryAfter.Cards[0].SendingChoice)
	assert.True(t, carryAfter.Cards[0].Sending)
	assert.False(t, carryAfter.Cards[0].Sent)

	// Mark again, then modify one household via GUI; revert_call must refuse
	// and leave the other household untouched.
	reqID2 := uuid.NewString()
	var got2 markedResult
	f.OK(t, "mark_all_cards_sent", fmt.Sprintf(`{"intent":"mark all again","request_id":%q}`, reqID2), &got2)
	require.Equal(t, 2, got2.MarkedCount)

	_, err = f.gui.SetCard(f.ctx, hExisting, year, service.CardPatch{Sent: ptr(false)})
	require.NoError(t, err)

	refused := f.refusedWrite(t, "revert_call", fmt.Sprintf(`"target_request_id":%q`, reqID2))
	assert.Contains(t, refused, hExisting.String())
	assert.Equal(t, service.CardYear{Year: year, Sending: true, Sent: true}, f.stored(t, hCarryOver).History[0])

	// Out-of-range year refused.
	text := f.refusedWrite(t, "mark_all_cards_sent", `"year":1899`)
	assert.Contains(t, text, "1900")
}

// TestExportHolidayCards observes export_holiday_cards returning the
// untruncated mailing list CSV together with left_out omissions and
// stale-address warnings.
func TestExportHolidayCards(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	year := thisYear()

	cFresh := f.seed(t)
	require.NoError(t, f.h.ContactService().SetLocation(f.ctx, cFresh.ID, "Chicago, IL"))
	cStale := f.seed(t)
	require.NoError(t, f.h.ContactService().SetLocation(f.ctx, cStale.ID, "Boston, MA"))

	hGood := f.household(t, "Alpha Good", service.Address{Address1: "10 Lake Shore Dr", City: "Chicago", State: "IL", Zip: "60601"}, cFresh.ID)
	_, err := f.gui.SetCard(f.ctx, hGood, year, service.CardPatch{Sending: ptr(true)})
	require.NoError(t, err)

	hStale := f.household(t, "Bravo Stale", service.Address{Address1: "20 Elm St", City: "Denver", State: "CO", Zip: "80202"}, cStale.ID)
	_, err = f.gui.SetCard(f.ctx, hStale, year, service.CardPatch{Sending: ptr(true)})
	require.NoError(t, err)

	hNoAddr := f.household(t, "Charlie MissingAddr", service.Address{})
	_, err = f.gui.SetCard(f.ctx, hNoAddr, year, service.CardPatch{Sending: ptr(true)})
	require.NoError(t, err)

	hNotSending := f.household(t, "Delta NotSending", service.Address{Address1: "30 Oak St", City: "Austin", State: "TX"})
	_, err = f.gui.SetCard(f.ctx, hNotSending, year, service.CardPatch{Sending: ptr(false)})
	require.NoError(t, err)

	// spec: MCP-052.csv-and-count, MCP-052.report-omissions-and-warnings, MCP-008
	var got struct {
		Year     int    `json:"year"`
		Filename string `json:"filename"`
		Exported int    `json:"exported"`
		CSV      string `json:"csv"`
		LeftOut  []struct {
			HouseholdID  uuid.UUID `json:"household_id"`
			EnvelopeName string    `json:"envelope_name"`
			Reason       string    `json:"reason"`
		} `json:"left_out"`
		Warnings []struct {
			HouseholdID  uuid.UUID `json:"household_id"`
			EnvelopeName string    `json:"envelope_name"`
			Stale        []struct {
				ContactID uuid.UUID `json:"contact_id"`
				FullName  string    `json:"full_name"`
				Location  string    `json:"location"`
			} `json:"stale"`
		} `json:"warnings"`
	}
	f.OK(t, "export_holiday_cards", `{"intent":"export mailing list for card printer"}`, &got)
	assert.Equal(t, year, got.Year)
	assert.Equal(t, fmt.Sprintf("holiday-cards-%d.csv", year), got.Filename)
	assert.Equal(t, 2, got.Exported)

	records, err := csv.NewReader(strings.NewReader(got.CSV)).ReadAll()
	require.NoError(t, err)
	require.Len(t, records, 3)
	assert.Equal(t, service.HolidayCardCSVHeader, records[0])
	assert.Equal(t, "Alpha Good", records[1][0])
	assert.Equal(t, "10 Lake Shore Dr", records[1][1])
	assert.Equal(t, "Bravo Stale", records[2][0])
	assert.Equal(t, "20 Elm St", records[2][1])

	require.Len(t, got.LeftOut, 1)
	assert.Equal(t, hNoAddr, got.LeftOut[0].HouseholdID)
	assert.Equal(t, "Charlie MissingAddr", got.LeftOut[0].EnvelopeName)
	assert.Equal(t, service.ExportReasonNoAddress, got.LeftOut[0].Reason)

	require.Len(t, got.Warnings, 1)
	assert.Equal(t, hStale, got.Warnings[0].HouseholdID)
	assert.Equal(t, "Bravo Stale", got.Warnings[0].EnvelopeName)
	require.Len(t, got.Warnings[0].Stale, 1)
	assert.Equal(t, cStale.ID, got.Warnings[0].Stale[0].ContactID)
	assert.Equal(t, "Boston, MA", got.Warnings[0].Stale[0].Location)

	// Out-of-range year refused.
	text := f.Refused(t, "export_holiday_cards", fmt.Sprintf(`{"intent":"future export","year":%d}`, year+1))
	assert.Contains(t, text, "1900")
}

type searchedHouseholdItem struct {
	ID           uuid.UUID `json:"id"`
	EnvelopeName struct {
		Text      string `json:"text"`
		Truncated bool   `json:"truncated"`
	} `json:"envelope_name"`
	Members []struct {
		ID       uuid.UUID `json:"id"`
		FullName string    `json:"full_name"`
	} `json:"members"`
	LocationLabel string `json:"location_label"`
}

type searchedHouseholdsPage struct {
	Items      []searchedHouseholdItem `json:"items"`
	NextCursor string                  `json:"next_cursor"`
}

// TestSearchHouseholds observes search_households finding households by
// envelope name and member name, paging deterministically within MCP-008
// limits, and refusing blank queries or invalid cursors.
func TestSearchHouseholds(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	cMember := f.seed(t)
	hOne := f.household(t, "Maple Creek Family", service.Address{City: "Madison", State: "WI"}, cMember.ID)
	hTwo := f.household(t, "Maple Ridge Family", service.Address{City: "Portland", State: "OR"})
	hThree := f.household(t, "Maple Valley Family", service.Address{})
	_ = f.household(t, "Unrelated Household", service.Address{City: "Miami", State: "FL"})

	t.Run("matches by envelope name and member name", func(t *testing.T) {
		// spec: MCP-053.matches-envelope-and-member
		var byEnv searchedHouseholdsPage
		f.OK(t, "search_households", `{"intent":"find maple households","query":"Maple"}`, &byEnv)
		require.Len(t, byEnv.Items, 3)
		assert.Equal(t, hOne, byEnv.Items[0].ID)
		assert.Equal(t, "Maple Creek Family", byEnv.Items[0].EnvelopeName.Text)
		assert.Equal(t, "Madison, WI", byEnv.Items[0].LocationLabel)
		require.Len(t, byEnv.Items[0].Members, 1)
		assert.Equal(t, cMember.ID, byEnv.Items[0].Members[0].ID)
		assert.Equal(t, hTwo, byEnv.Items[1].ID)
		assert.Equal(t, "Portland, OR", byEnv.Items[1].LocationLabel)
		assert.Equal(t, hThree, byEnv.Items[2].ID)
		assert.Empty(t, byEnv.Items[2].LocationLabel)

		var byMember searchedHouseholdsPage
		f.OK(t, "search_households", fmt.Sprintf(`{"intent":"find member household","query":%q}`, cMember.FullName), &byMember)
		require.Len(t, byMember.Items, 1)
		assert.Equal(t, hOne, byMember.Items[0].ID)
	})

	t.Run("paginated and refuses blank query or bad cursor", func(t *testing.T) {
		// spec: MCP-053.paginated-and-non-empty, MCP-008
		var p1, p2 searchedHouseholdsPage
		f.OK(t, "search_households", `{"intent":"page 1","query":"Maple","limit":2}`, &p1)
		require.Len(t, p1.Items, 2)
		assert.Equal(t, hOne, p1.Items[0].ID)
		assert.Equal(t, hTwo, p1.Items[1].ID)
		require.NotEmpty(t, p1.NextCursor)

		f.OK(t, "search_households", fmt.Sprintf(`{"intent":"page 2","query":"Maple","limit":2,"cursor":%q}`, p1.NextCursor), &p2)
		require.Len(t, p2.Items, 1)
		assert.Equal(t, hThree, p2.Items[0].ID)
		assert.Empty(t, p2.NextCursor)

		assert.NotEmpty(t, f.Refused(t, "search_households", `{"intent":"blank","query":"   "}`))
		assert.Contains(t, f.Refused(t, "search_households", `{"intent":"bad cursor","query":"Maple","cursor":"!!!"}`), "next_cursor")
	})
}
