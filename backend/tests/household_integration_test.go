//go:build integration_testdb

package tests

import (
	"encoding/csv"
	"strconv"
	"strings"
	"sync"
	"testing"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/internal/synthetic/factory"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Households and holiday cards against real PostgreSQL. Every subtest shares
// one harness world; year-list assertions use a year no other subtest writes,
// and envelope names carry the namespace prefix so the harness teardown
// removes the households.
func TestHouseholds_Integration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h := synthetic.NewHarnessForNamespace(t, ctx, syntheticNS(t), factory.DefaultSeed)
	database := h.Database()
	gen := h.Generator()
	svc := service.NewHouseholdService(database, h.ContactService(), accelerated.GetCurrentTime)
	cur := accelerated.GetCurrentTime().Year()
	contacts := repository.NewContactRepository(database.Queries)
	households := repository.NewHouseholdRepository(database.Queries)

	seed := func(t *testing.T, opts ...factory.ContactOption) *repository.Contact {
		t.Helper()
		c, err := h.SeedContact(ctx, gen.Contact(opts...))
		require.NoError(t, err)
		return c
	}
	envelope := func(name string) string { return gen.Prefix() + name }
	create := func(t *testing.T, name string, addr service.Address, members ...uuid.UUID) *service.HouseholdDetail {
		t.Helper()
		d, err := svc.CreateHousehold(ctx, service.HouseholdInput{EnvelopeName: envelope(name), Address: addr, ContactIDs: members})
		require.NoError(t, err)
		return d
	}
	memberIDs := func(d *service.HouseholdDetail) []uuid.UUID {
		ids := []uuid.UUID{}
		for _, m := range d.Members {
			ids = append(ids, m.ContactID)
		}
		return ids
	}
	rowFor := func(t *testing.T, year int, householdID uuid.UUID) (service.HolidayCardRow, bool) {
		t.Helper()
		list, err := svc.GetYear(ctx, year)
		require.NoError(t, err)
		for _, r := range list.Rows {
			if r.HouseholdID == householdID {
				return r, true
			}
		}
		return service.HolidayCardRow{}, false
	}
	yes, no := true, false
	taos := service.Address{Address1: "PO Box 88", City: "Taos", State: "NM", Zip: "87571", Country: "United States"}

	t.Run("a contact belongs to at most one household", func(t *testing.T) {
		// spec: OCC-003.one-household-per-contact
		c := seed(t)
		first := create(t, "first", service.Address{}, c.ID)
		err := database.Queries.InsertHouseholdMemberForTest(ctx, db.InsertHouseholdMemberForTestParams{ContactID: c.ID, HouseholdID: first.ID})
		require.Error(t, err, "the schema refuses a second membership row for one contact")

		second := create(t, "second", service.Address{}, c.ID)
		assert.Equal(t, []uuid.UUID{c.ID}, memberIDs(second), "saving a household with a contact moves it")
		left, err := svc.GetHousehold(ctx, first.ID)
		require.NoError(t, err)
		assert.Empty(t, left.Members)
	})

	t.Run("the envelope name is required and a household may have no members", func(t *testing.T) {
		// spec: OCC-003.envelope-name-required, OCC-003.household-may-be-empty
		_, err := svc.CreateHousehold(ctx, service.HouseholdInput{EnvelopeName: "   "})
		require.ErrorIs(t, err, service.ErrEnvelopeNameRequired)
		_, err = households.Create(ctx, repository.HouseholdFields{EnvelopeName: "  "})
		require.Error(t, err, "the schema refuses a blank envelope name")

		empty := create(t, "nobody", service.Address{})
		assert.Empty(t, empty.Members)
		assert.Equal(t, envelope("nobody"), empty.EnvelopeName, "the stored envelope name is the user's")
	})

	t.Run("a household has an address when it has Address 1 and City", func(t *testing.T) {
		// spec: OCC-003.has-address-needs-line-and-city
		lineOnly := create(t, "line-only", service.Address{Address1: "1 Main St"})
		assert.False(t, lineOnly.HasAddress)
		cityOnly := create(t, "city-only", service.Address{City: "Taos"})
		assert.False(t, cityOnly.HasAddress)
		both := create(t, "both", service.Address{Address1: "1 Main St", City: "Taos"})
		assert.True(t, both.HasAddress)
	})

	t.Run("I sent implies Sending", func(t *testing.T) {
		year := cur - 40
		d := create(t, "implies", taos)

		// spec: OCC-004.sent-refused-when-not-sending
		_, err := svc.SetCard(ctx, d.ID, year, service.CardPatch{Sent: &yes})
		require.ErrorIs(t, err, service.ErrHolidayCardNotSending)
		_, ok := rowFor(t, year, d.ID)
		assert.False(t, ok, "a refused mark writes nothing")

		_, err = svc.SetCard(ctx, d.ID, year, service.CardPatch{Sending: &yes})
		require.NoError(t, err)
		state, err := svc.SetCard(ctx, d.ID, year, service.CardPatch{Sent: &yes})
		require.NoError(t, err)
		assert.True(t, state.Sent)

		// spec: OCC-004.sending-off-clears-sent
		state, err = svc.SetCard(ctx, d.ID, year, service.CardPatch{Sending: &no})
		require.NoError(t, err)
		assert.False(t, state.Sending)
		assert.False(t, state.Sent)
	})

	t.Run("marking I sent records no Sending choice", func(t *testing.T) {
		year := cur - 45
		d := create(t, "undo-sent", taos)
		_, err := svc.SetCard(ctx, d.ID, year-1, service.CardPatch{Sending: &yes, Sent: &yes})
		require.NoError(t, err)
		row, ok := rowFor(t, year, d.ID)
		require.True(t, ok)
		require.True(t, row.Sending, "last year's I sent makes this year Sending by default")

		marked, err := svc.MarkAllSent(ctx, year)
		require.NoError(t, err)
		require.Positive(t, marked)
		// Last year's I sent is corrected away, so only this year's mark keeps Sending on.
		_, err = svc.SetCard(ctx, d.ID, year-1, service.CardPatch{Sent: &no})
		require.NoError(t, err)
		// spec: OCC-004.sent-reads-as-sending
		row, ok = rowFor(t, year, d.ID)
		require.True(t, ok)
		assert.True(t, row.Sending)
		assert.True(t, row.Sent)

		// spec: OCC-004.repeated-sent-allowed
		state, err := svc.SetCard(ctx, d.ID, year, service.CardPatch{Sent: &yes, Received: &yes})
		require.NoError(t, err, "repeating a stored I sent is not a new mark")
		assert.True(t, state.Received)

		// spec: OCC-004.unmarking-sent-restores-sending
		state, err = svc.SetCard(ctx, d.ID, year, service.CardPatch{Sent: &no})
		require.NoError(t, err)
		assert.False(t, state.Sending, "with no switch choice, Sending returns to the default, now off")

		_, err = svc.SetCard(ctx, d.ID, year, service.CardPatch{Sending: &yes})
		require.NoError(t, err)
		_, err = svc.SetCard(ctx, d.ID, year, service.CardPatch{Sent: &yes})
		require.NoError(t, err)
		state, err = svc.SetCard(ctx, d.ID, year, service.CardPatch{Sent: &no})
		require.NoError(t, err)
		assert.True(t, state.Sending, "the user's switch survives unmarking I sent")
	})

	t.Run("Sending defaults to last year's I sent and an explicit choice overrides it", func(t *testing.T) {
		year := cur - 50
		sentLastYear := create(t, "sent-last-year", taos)
		plannedLastYear := create(t, "planned-last-year", taos)
		_, err := svc.SetCard(ctx, sentLastYear.ID, year-1, service.CardPatch{Sending: &yes, Sent: &yes})
		require.NoError(t, err)
		_, err = svc.SetCard(ctx, plannedLastYear.ID, year-1, service.CardPatch{Sending: &yes})
		require.NoError(t, err)

		// spec: OCC-005.default-from-last-year-sent
		row, ok := rowFor(t, year, sentLastYear.ID)
		require.True(t, ok, "a household sent a card last year is on this year's list")
		assert.True(t, row.Sending)
		assert.True(t, row.LastYearSent)
		rows, err := database.Queries.CountHolidayCardRowsForTest(ctx, db.CountHolidayCardRowsForTestParams{HouseholdID: sentLastYear.ID, Year: int32(year)})
		require.NoError(t, err)
		// spec: OCC-005.derived-on-read
		assert.Zero(t, rows, "the default is derived on read; no row is copied into the new year")

		// spec: OCC-005.list-membership
		_, ok = rowFor(t, year, plannedLastYear.ID)
		assert.False(t, ok, "Sending without I sent last year carries nothing into this year")

		// spec: OCC-005.explicit-choice-overrides
		_, err = svc.SetCard(ctx, sentLastYear.ID, year, service.CardPatch{Sending: &no})
		require.NoError(t, err)
		row, ok = rowFor(t, year, sentLastYear.ID)
		require.True(t, ok)
		assert.False(t, row.Sending)

		// spec: OCC-005.create-with-year-sending
		created, err := svc.CreateHousehold(ctx, service.HouseholdInput{EnvelopeName: envelope("new-on-list"), SendingYear: &year})
		require.NoError(t, err)
		row, ok = rowFor(t, year, created.ID)
		require.True(t, ok, "a household created for a year is on that year's list")
		assert.True(t, row.Sending)
		future := cur + 1
		_, err = svc.CreateHousehold(ctx, service.HouseholdInput{EnvelopeName: envelope("future"), SendingYear: &future})
		require.ErrorIs(t, err, service.ErrHolidayCardYearOutOfRange)
	})

	t.Run("saving a household for a year makes it Sending", func(t *testing.T) {
		year := cur - 55
		d := create(t, "saved-for-year", taos)
		joiner := seed(t)
		// spec: OCC-005.save-with-year-sending
		_, err := svc.UpdateHousehold(ctx, d.ID, service.HouseholdInput{
			EnvelopeName: d.EnvelopeName, Address: taos, ContactIDs: []uuid.UUID{joiner.ID}, SendingYear: &year,
		})
		require.NoError(t, err)
		row, ok := rowFor(t, year, d.ID)
		require.True(t, ok, "a household saved for a year is on that year's list")
		assert.True(t, row.Sending)

		future := cur + 1
		other := seed(t)
		_, err = svc.UpdateHousehold(ctx, d.ID, service.HouseholdInput{
			EnvelopeName: d.EnvelopeName, Address: taos, ContactIDs: []uuid.UUID{joiner.ID, other.ID}, SendingYear: &future,
		})
		require.ErrorIs(t, err, service.ErrHolidayCardYearOutOfRange)
		after, err := svc.GetHousehold(ctx, d.ID)
		require.NoError(t, err)
		assert.Equal(t, []uuid.UUID{joiner.ID}, memberIDs(after), "a refused save writes nothing")
	})

	t.Run("the contact page reads its household's card for the current year", func(t *testing.T) {
		// spec: OCC-027.card-is-current-year, OCC-027.no-household-not-sending
		loner := seed(t)
		got, err := svc.GetContactHousehold(ctx, loner.ID)
		require.NoError(t, err)
		assert.Nil(t, got.Household)
		assert.Equal(t, service.CardYear{Year: cur}, got.Card)

		// spec: OCC-027.card-is-effective-state
		member := seed(t)
		d := create(t, "contact-card", taos, member.ID)
		got, err = svc.GetContactHousehold(ctx, member.ID)
		require.NoError(t, err)
		assert.Equal(t, service.CardYear{Year: cur}, got.Card, "a household off this year's list is not Sending")

		_, err = svc.SetCard(ctx, d.ID, cur-1, service.CardPatch{Sending: &yes, Sent: &yes})
		require.NoError(t, err)
		got, err = svc.GetContactHousehold(ctx, member.ID)
		require.NoError(t, err)
		assert.Equal(t, service.CardYear{Year: cur, Sending: true}, got.Card, "last year's I sent makes it Sending by default")

		_, err = svc.SetCard(ctx, d.ID, cur, service.CardPatch{Sending: &no})
		require.NoError(t, err)
		got, err = svc.GetContactHousehold(ctx, member.ID)
		require.NoError(t, err)
		assert.False(t, got.Card.Sending, "an explicit choice overrides the default")

		_, err = svc.SetCard(ctx, d.ID, cur, service.CardPatch{Sending: &yes, Sent: &yes})
		require.NoError(t, err)
		got, err = svc.GetContactHousehold(ctx, member.ID)
		require.NoError(t, err)
		assert.Equal(t, service.CardYear{Year: cur, Sending: true, Sent: true}, got.Card)
	})

	t.Run("years after the current one do not open", func(t *testing.T) {
		// spec: OCC-006.future-year-refused, OCC-006.past-year-writable
		_, err := svc.GetYear(ctx, cur+1)
		require.ErrorIs(t, err, service.ErrHolidayCardYearOutOfRange)
		d := create(t, "past-year", taos)
		_, err = svc.SetCard(ctx, d.ID, cur-60, service.CardPatch{Received: &yes})
		require.NoError(t, err)
	})

	t.Run("soft-deleting a contact removes its membership and the household stays", func(t *testing.T) {
		// spec: OCC-007
		a, b := seed(t), seed(t)
		d := create(t, "soft-delete", taos, a.ID, b.ID)
		require.NoError(t, h.SoftDeleteSeededContact(ctx, a.ID))
		after, err := svc.GetHousehold(ctx, d.ID)
		require.NoError(t, err)
		assert.Equal(t, []uuid.UUID{b.ID}, memberIDs(after))
		rows, err := database.Queries.CountHouseholdMembershipsForTest(ctx, a.ID)
		require.NoError(t, err)
		assert.Zero(t, rows, "the deleted contact's membership row is gone")

		require.NoError(t, h.SoftDeleteSeededContact(ctx, b.ID))
		after, err = svc.GetHousehold(ctx, d.ID)
		require.NoError(t, err, "a household left with no contacts stays")
		assert.Empty(t, after.Members)
	})

	t.Run("a merge carries the source's membership only to a target with none", func(t *testing.T) {
		// spec: OCC-008.target-without-household-takes-sources
		src, tgt := seed(t), seed(t)
		d := create(t, "merge-carry", taos, src.ID)
		require.NoError(t, h.MergeSeededContacts(ctx, tgt.ID, src.ID))
		after, err := svc.GetHousehold(ctx, d.ID)
		require.NoError(t, err)
		assert.Equal(t, []uuid.UUID{tgt.ID}, memberIDs(after))

		// spec: OCC-008.target-keeps-its-own
		src2, tgt2 := seed(t), seed(t)
		srcHome := create(t, "merge-source-home", taos, src2.ID)
		tgtHome := create(t, "merge-target-home", taos, tgt2.ID)
		require.NoError(t, h.MergeSeededContacts(ctx, tgt2.ID, src2.ID))
		got, err := svc.GetContactHousehold(ctx, tgt2.ID)
		require.NoError(t, err)
		require.NotNil(t, got.Household)
		assert.Equal(t, tgtHome.ID, got.Household.ID)
		left, err := svc.GetHousehold(ctx, srcHome.ID)
		require.NoError(t, err)
		assert.Empty(t, left.Members, "the source leaves its household and the household stays")
	})

	t.Run("export lists every Sending household with an address", func(t *testing.T) {
		year := cur - 70
		located := seed(t, factory.WithLocation("Denver, CO"))
		quoted := create(t, `Sam "Junior", Jones`, service.Address{Address1: "1 Main St, Apt 2", City: "Taos", State: "NM", Zip: "87571", Country: "United States"})
		missing := create(t, "no-address", service.Address{})
		notSending := create(t, "not-sending", taos)
		stale := create(t, "stale", taos, located.ID)
		for _, id := range []uuid.UUID{quoted.ID, missing.ID, stale.ID} {
			_, err := svc.SetCard(ctx, id, year, service.CardPatch{Sending: &yes})
			require.NoError(t, err)
		}
		_, err := svc.SetCard(ctx, notSending.ID, year, service.CardPatch{Sending: &no})
		require.NoError(t, err)

		exp, err := svc.Export(ctx, year)
		require.NoError(t, err)
		// spec: OCC-009.filename-names-year
		assert.Equal(t, "holiday-cards-"+strconv.Itoa(year)+".csv", exp.Filename)
		records, err := csv.NewReader(strings.NewReader(exp.CSV)).ReadAll()
		require.NoError(t, err, "the CSV parses: values are escaped")
		// spec: OCC-009.exact-header
		require.Equal(t, []string{"Name on Envelope", "Address 1", "Address 2", "City", "State", "Zip", "Country", "Email", "Phone"}, records[0])
		byName := map[string][]string{}
		for _, r := range records[1:] {
			byName[r[0]] = r
		}
		// spec: OCC-009.one-row-per-sending-addressed-household, OCC-009.email-phone-empty
		assert.Len(t, records, 3)
		assert.Equal(t, []string{envelope(`Sam "Junior", Jones`), "1 Main St, Apt 2", "", "Taos", "NM", "87571", "United States", "", ""}, byName[envelope(`Sam "Junior", Jones`)])
		assert.Contains(t, byName, envelope("stale"))
		assert.NotContains(t, byName, envelope("not-sending"))
		assert.Equal(t, 2, exp.Exported)
		// spec: OCC-009.report-left-out-and-warnings
		require.Len(t, exp.LeftOut, 1)
		assert.Equal(t, missing.ID, exp.LeftOut[0].HouseholdID)
		assert.Equal(t, service.ExportReasonNoAddress, exp.LeftOut[0].Reason)
		require.Len(t, exp.Warnings, 1)
		assert.Equal(t, stale.ID, exp.Warnings[0].HouseholdID)
		assert.Equal(t, "Denver, CO", exp.Warnings[0].Stale[0].Location)
	})

	t.Run("logging a card from a contact in no household creates a household of one", func(t *testing.T) {
		year := cur - 80
		c := seed(t)
		// spec: OCC-010.contact-without-household-gets-one
		householdID, err := svc.LogReceived(ctx, year, nil, &c.ID)
		require.NoError(t, err)
		d, err := svc.GetHousehold(ctx, householdID)
		require.NoError(t, err)
		assert.Equal(t, c.FullName, d.EnvelopeName)
		assert.Equal(t, []uuid.UUID{c.ID}, memberIDs(d))
		row, ok := rowFor(t, year, householdID)
		require.True(t, ok)
		assert.True(t, row.Received)
		assert.False(t, row.Sending)

		// spec: OCC-010.household-marked-they-sent
		again, err := svc.LogReceived(ctx, year+1, nil, &c.ID)
		require.NoError(t, err)
		assert.Equal(t, householdID, again, "a contact in a household logs on that household")
		_, err = svc.LogReceived(ctx, year, &householdID, &c.ID)
		require.ErrorIs(t, err, service.ErrLogCardTarget)
		mine, err := svc.LogReceived(ctx, year+2, &householdID, nil)
		require.NoError(t, err)
		assert.Equal(t, householdID, mine)
		row, ok = rowFor(t, year+2, householdID)
		require.True(t, ok)
		assert.True(t, row.Received)

		// spec: OCC-010.one-household-under-concurrent-logs
		racer := seed(t)
		const writers = 6
		got := make([]uuid.UUID, writers)
		errs := make([]error, writers)
		var wg sync.WaitGroup
		for i := range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got[i], errs[i] = svc.LogReceived(ctx, year+i, nil, &racer.ID)
			}()
		}
		wg.Wait()
		for i := range writers {
			require.NoError(t, errs[i])
			assert.Equal(t, got[0], got[i], "concurrent first logs share one household")
		}
	})

	t.Run("saving an address never changes Location; adopting the city does", func(t *testing.T) {
		c := seed(t, factory.WithLocation("Denver, CO"))
		d := create(t, "adopt", taos, c.ID)
		// spec: OCC-011.stale-when-location-names-other-city
		require.Len(t, d.Stale, 1)
		assert.Equal(t, "Taos, NM", d.LocationLabel)
		got, err := contacts.GetContact(ctx, c.ID)
		require.NoError(t, err)
		// spec: OCC-012.saving-address-leaves-location
		require.NotNil(t, got.Location)
		assert.Equal(t, "Denver, CO", *got.Location)

		// spec: OCC-012.offer-must-match-city
		_, err = svc.AdoptAddressCity(ctx, d.ID, c.ID, "Santa Fe, NM")
		require.ErrorIs(t, err, service.ErrLocationOfferChanged)
		got, err = contacts.GetContact(ctx, c.ID)
		require.NoError(t, err)
		assert.Equal(t, "Denver, CO", *got.Location, "a stale offer writes nothing")

		// spec: OCC-012.adopt-sets-location-to-city
		after, err := svc.AdoptAddressCity(ctx, d.ID, c.ID, "Taos, NM")
		require.NoError(t, err)
		assert.Empty(t, after.Stale)
		got, err = contacts.GetContact(ctx, c.ID)
		require.NoError(t, err)
		require.NotNil(t, got.Location)
		assert.Equal(t, "Taos, NM", *got.Location)

		outsider := seed(t)
		_, err = svc.AdoptAddressCity(ctx, d.ID, outsider.ID, "Taos, NM")
		require.ErrorIs(t, err, service.ErrNotHouseholdMember)
	})

	t.Run("a contact's mailing address is its household's", func(t *testing.T) {
		c := seed(t)
		// spec: OCC-013.empty-address-writes-nothing
		none, err := svc.SetContactMailingAddress(ctx, c.ID, service.Address{City: "  "})
		require.NoError(t, err)
		assert.Nil(t, none.Household)
		home, err := svc.GetContactHousehold(ctx, c.ID)
		require.NoError(t, err)
		assert.Nil(t, home.Household)

		// spec: OCC-013.adding-address-creates-household-of-one
		set, err := svc.SetContactMailingAddress(ctx, c.ID, taos)
		require.NoError(t, err)
		d := set.Household
		require.NotNil(t, d)
		assert.Equal(t, c.FullName, d.EnvelopeName)
		assert.Equal(t, []uuid.UUID{c.ID}, memberIDs(d))

		// spec: OCC-013.edits-write-household-address
		partner := seed(t)
		_, err = svc.UpdateHousehold(ctx, d.ID, service.HouseholdInput{EnvelopeName: d.EnvelopeName, Address: taos, ContactIDs: []uuid.UUID{c.ID, partner.ID}})
		require.NoError(t, err)
		moved := service.Address{Address1: "9 Pine St", City: "Burlington", State: "VT"}
		_, err = svc.SetContactMailingAddress(ctx, partner.ID, moved)
		require.NoError(t, err)
		seen, err := svc.GetContactHousehold(ctx, c.ID)
		require.NoError(t, err)
		require.NotNil(t, seen.Household)
		assert.Equal(t, d.ID, seen.Household.ID)
		assert.Equal(t, "Burlington", seen.Household.Address.City, "one address, shared by every member")
	})

	t.Run("saving members moves and removes; related contacts are suggested", func(t *testing.T) {
		a, b, partner := seed(t), seed(t), seed(t)
		d := create(t, "members", taos, a.ID, b.ID)
		// spec: OCC-014.unlisted-member-leaves
		after, err := svc.UpdateHousehold(ctx, d.ID, service.HouseholdInput{EnvelopeName: d.EnvelopeName, Address: taos, ContactIDs: []uuid.UUID{a.ID}})
		require.NoError(t, err)
		assert.Equal(t, []uuid.UUID{a.ID}, memberIDs(after))
		_, err = svc.UpdateHousehold(ctx, d.ID, service.HouseholdInput{EnvelopeName: d.EnvelopeName, ContactIDs: []uuid.UUID{uuid.New()}})
		require.ErrorIs(t, err, service.ErrHouseholdUnknownContacts)

		// spec: OCC-014.relationship-suggestions
		edge, err := h.ReplayAssertion(ctx, a.ID, gen.EdgeAssertion("partner_of", partner.ID))
		require.NoError(t, err)
		proposed, err := svc.GetHousehold(ctx, d.ID)
		require.NoError(t, err)
		assert.Empty(t, proposed.Suggestions, "an unconfirmed relationship suggests nothing")
		require.NoError(t, h.AcceptAssertion(ctx, edge.AssertionID))
		withSuggestion, err := svc.GetHousehold(ctx, d.ID)
		require.NoError(t, err)
		require.Len(t, withSuggestion.Suggestions, 1)
		assert.Equal(t, partner.ID, withSuggestion.Suggestions[0].ContactID)
		assert.Equal(t, "partner_of", withSuggestion.Suggestions[0].Relation)
		assert.Equal(t, a.ID, withSuggestion.Suggestions[0].MemberID)
	})

	t.Run("card actions log no interaction and leave cadence alone", func(t *testing.T) {
		// spec: OCC-015
		year := cur - 90
		c := seed(t, factory.WithCadence("monthly"))
		before, err := contacts.GetContact(ctx, c.ID)
		require.NoError(t, err)
		d := create(t, "no-interactions", taos, c.ID)
		_, err = svc.SetCard(ctx, d.ID, year, service.CardPatch{Sending: &yes, Received: &yes})
		require.NoError(t, err)
		_, err = svc.MarkAllSent(ctx, year)
		require.NoError(t, err)
		row, ok := rowFor(t, year, d.ID)
		require.True(t, ok)
		assert.True(t, row.Sent, "Mark all sent marks a Sending household with an address")

		interactions, err := repository.NewInteractionRepository(database.Queries).ListEffectiveParticipation(ctx, c.ID)
		require.NoError(t, err)
		assert.Empty(t, interactions)
		after, err := contacts.GetContact(ctx, c.ID)
		require.NoError(t, err)
		assert.Equal(t, before.LastContacted, after.LastContacted)
		assert.Equal(t, before.ContactBy, after.ContactBy)
	})

	t.Run("the home_address predicate is gone", func(t *testing.T) {
		// spec: OCC-016
		_, err := repository.NewPredicateRepository(database.Queries).GetPredicate(ctx, "home_address")
		require.ErrorIs(t, err, db.ErrNotFound)
	})
}
