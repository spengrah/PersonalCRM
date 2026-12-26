//go:build integration_testdb

package mcpcontacts

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/cadence"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/zonetest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type listedContactRow struct {
	ID            uuid.UUID    `json:"id"`
	FullName      mcp.Text     `json:"full_name"`
	PrimaryMethod *foundMethod `json:"primary_method"`
	Cadence       *string      `json:"cadence"`
	ContactBy     *string      `json:"contact_by"`
	LastContacted *time.Time   `json:"last_contacted"`
	Location      *mcp.Text    `json:"location"`
	AwaitingReply bool         `json:"awaiting_reply"`
}

type listContactsPage struct {
	Items      []listedContactRow `json:"items"`
	NextCursor string             `json:"next_cursor"`
}

func TestListContacts(t *testing.T) {
	t.Parallel()

	t.Run("filters by cadence, followup, and due state with outreach fields", func(t *testing.T) {
		// spec: MCP-043.filters-and-sorts, MCP-043.outreach-fields
		t.Parallel()
		f := newFixture(t)
		now := accelerated.GetCurrentTime()
		today := cadence.Today(now)

		// Helper to seed a contact with a specific contact_by date.
		seedDue := func(given, surname, cad string, deltaDays int) *repository.Contact {
			c := f.seed(t, factory.WithExplicitName(given, surname), factory.WithCadence(cad), factory.WithEmail(), factory.WithLocation("Austin"))
			target := today.AddDate(0, 0, deltaDays)
			tx, err := f.h.Database().Pool.Begin(f.ctx)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(f.ctx) }()
			_, err = f.h.ContactService().RestoreClockTx(f.ctx, tx, c.ID, service.ContactClock{ContactBy: &target})
			require.NoError(t, err)
			require.NoError(t, tx.Commit(f.ctx))
			return c
		}

		overdueEarly := seedDue("Alpha", "Overdue", "monthly", -10)
		overdueRecent := seedDue("Beta", "Overdue", "weekly", -1)
		dueToday := seedDue("Gamma", "Today", "monthly", 0)
		dueIn5 := seedDue("Delta", "Soon", "quarterly", 5)
		dueIn15 := seedDue("Epsilon", "Later", "annual", 15)
		noCadence := f.seed(t, factory.WithExplicitName("Zeta", "NoCadence"))

		// Record an outbound interaction on dueIn5 so it is awaiting reply.
		_, err := f.h.ManualInteractionHandler().Run(f.ctx, dueIn5.ID, repository.InteractionDirectionOutbound, now.Add(-time.Hour), "Pinged")
		require.NoError(t, err)

		// 1. due=overdue defaults to contact_by asc (most overdue first).
		var overduePage listContactsPage
		f.OK(t, "list_contacts", `{"intent":"check overdue","due":"overdue"}`, &overduePage)
		overdueIDs := make([]uuid.UUID, len(overduePage.Items))
		for i, item := range overduePage.Items {
			overdueIDs[i] = item.ID
		}
		assert.Equal(t, []uuid.UUID{overdueEarly.ID, overdueRecent.ID}, overdueIDs)
		require.NotNil(t, overduePage.Items[0].Cadence)
		assert.Equal(t, "monthly", *overduePage.Items[0].Cadence)
		require.NotNil(t, overduePage.Items[0].ContactBy)
		assert.Equal(t, today.AddDate(0, 0, -10).Format(time.DateOnly), *overduePage.Items[0].ContactBy)
		require.NotNil(t, overduePage.Items[0].PrimaryMethod)
		require.NotNil(t, overduePage.Items[0].Location)
		assert.Equal(t, "Austin", overduePage.Items[0].Location.Text)

		// 2. due=due_soon with default within_days=7 includes today..today+7.
		var dueSoonPage listContactsPage
		f.OK(t, "list_contacts", `{"intent":"check due soon","due":"due_soon"}`, &dueSoonPage)
		dueSoonIDs := make([]uuid.UUID, len(dueSoonPage.Items))
		for i, item := range dueSoonPage.Items {
			dueSoonIDs[i] = item.ID
		}
		assert.Equal(t, []uuid.UUID{dueToday.ID, dueIn5.ID}, dueSoonIDs)
		assert.False(t, dueSoonPage.Items[0].AwaitingReply)
		assert.True(t, dueSoonPage.Items[1].AwaitingReply)

		// 3. due=due with within_days=20 includes overdue and up to +20 days.
		var duePage listContactsPage
		f.OK(t, "list_contacts", `{"intent":"check due","due":"due","within_days":20}`, &duePage)
		dueIDs := make([]uuid.UUID, len(duePage.Items))
		for i, item := range duePage.Items {
			dueIDs[i] = item.ID
		}
		assert.Equal(t, []uuid.UUID{overdueEarly.ID, overdueRecent.ID, dueToday.ID, dueIn5.ID, dueIn15.ID}, dueIDs)

		// 4. cadence_filter=no_cadence returns only noCadence.
		var noCadPage listContactsPage
		f.OK(t, "list_contacts", `{"intent":"no cadence","cadence_filter":"no_cadence"}`, &noCadPage)
		require.Len(t, noCadPage.Items, 1)
		assert.Equal(t, noCadence.ID, noCadPage.Items[0].ID)

		// 5. followup_filter=has_followup returns only dueIn5.
		var followupPage listContactsPage
		f.OK(t, "list_contacts", `{"intent":"awaiting reply","followup_filter":"has_followup"}`, &followupPage)
		require.Len(t, followupPage.Items, 1)
		assert.Equal(t, dueIn5.ID, followupPage.Items[0].ID)
		assert.True(t, followupPage.Items[0].AwaitingReply)

		// 6. sort=name order=desc reverses alphabetical order.
		var descPage listContactsPage
		f.OK(t, "list_contacts", `{"intent":"reverse name","sort":"name","order":"desc"}`, &descPage)
		require.GreaterOrEqual(t, len(descPage.Items), 2)
		assert.Equal(t, noCadence.ID, descPage.Items[0].ID)

		// 7. Additional sort fields: cadence (desc=most frequent first, asc=no-cadence first),
		// location, birthday, last_contacted, last_response_at.
		var cadDesc listContactsPage
		f.OK(t, "list_contacts", `{"intent":"cadence desc","sort":"cadence","order":"desc"}`, &cadDesc)
		require.GreaterOrEqual(t, len(cadDesc.Items), 2)
		assert.Equal(t, overdueRecent.ID, cadDesc.Items[0].ID, "weekly is most frequent under cadence desc")

		var cadAsc listContactsPage
		f.OK(t, "list_contacts", `{"intent":"cadence asc","sort":"cadence","order":"asc"}`, &cadAsc)
		require.GreaterOrEqual(t, len(cadAsc.Items), 2)
		assert.Equal(t, noCadence.ID, cadAsc.Items[0].ID, "no-cadence is first under cadence asc")

		// 8. Invalid filters, sort, order, within_days, cursor are refused as tool errors.
		f.Refused(t, "list_contacts", `{"intent":"bad due","due":"tomorrow"}`)
		f.Refused(t, "list_contacts", `{"intent":"bad cadence","cadence_filter":"weekly"}`)
		f.Refused(t, "list_contacts", `{"intent":"bad followup","followup_filter":"maybe"}`)
		f.Refused(t, "list_contacts", `{"intent":"bad within","due":"due","within_days":0}`)
		f.Refused(t, "list_contacts", `{"intent":"bad within","due":"due","within_days":366}`)
		f.Refused(t, "list_contacts", `{"intent":"bad sort","sort":"age"}`)
		f.Refused(t, "list_contacts", `{"intent":"bad order","order":"sideways"}`)
		f.Refused(t, "list_contacts", `{"intent":"bad cursor","cursor":"not-a-cursor"}`)
	})

	t.Run("paginates live contacts only and truncates long list text", func(t *testing.T) {
		// spec: MCP-043.paginated-live-only, MCP-043.outreach-fields
		t.Parallel()
		f := newFixture(t)

		longLoc := strings.Repeat("L", 2100)
		var seededIDs []uuid.UUID
		for i := range 12 {
			c := f.seed(t, factory.WithExplicitName("Person", fmt.Sprintf("%02d", i)), factory.WithLocation(longLoc))
			seededIDs = append(seededIDs, c.ID)
		}
		deleted := f.seed(t, factory.WithExplicitName("Person", "00 Deleted"))
		require.NoError(t, f.h.ContactService().DeleteContact(f.ctx, deleted.ID))

		var page1 listContactsPage
		f.OK(t, "list_contacts", `{"intent":"page 1"}`, &page1)
		require.Len(t, page1.Items, 10, "default page size is 10")
		require.NotEmpty(t, page1.NextCursor)
		require.NotNil(t, page1.Items[0].Location)
		assert.True(t, page1.Items[0].Location.Truncated)
		assert.Len(t, page1.Items[0].Location.Text, 2000)

		var page2 listContactsPage
		f.OK(t, "list_contacts", `{"intent":"page 2","cursor":"`+page1.NextCursor+`"}`, &page2)
		require.Len(t, page2.Items, 2)
		assert.Empty(t, page2.NextCursor)

		gotIDs := make([]uuid.UUID, 0, 12)
		for _, item := range append(page1.Items, page2.Items...) {
			gotIDs = append(gotIDs, item.ID)
		}
		assert.Equal(t, seededIDs, gotIDs, "live contacts only, deterministic order across pages")
	})

	t.Run("sorts by location, birthday, last_contacted, and last_response_at", func(t *testing.T) {
		// spec: MCP-043.filters-and-sorts
		t.Parallel()
		f := newFixture(t)
		now := accelerated.GetCurrentTime()

		c1 := f.seed(t, factory.WithExplicitName("One", "Sort"),
			factory.WithLocation("Zurich"),
			factory.WithBirthday(time.Date(1995, 6, 15, 0, 0, 0, 0, time.UTC)))
		c2 := f.seed(t, factory.WithExplicitName("Two", "Sort"),
			factory.WithLocation("Boston"),
			factory.WithBirthday(time.Date(1985, 3, 10, 0, 0, 0, 0, time.UTC)))
		c3 := f.seed(t, factory.WithExplicitName("Three", "Sort"),
			factory.WithLocation("Miami"),
			factory.WithBirthday(time.Date(1990, 9, 20, 0, 0, 0, 0, time.UTC)))

		// c3 contacted earliest (-72h), c1 middle (-24h), c2 most recent (-1h);
		// inbound responses: c1 earliest (-24h), c2 most recent (-1h), c3 has none (NULLS LAST).
		_, err := f.h.ManualInteractionHandler().Run(f.ctx, c3.ID, repository.InteractionDirectionMutual, now.Add(-72*time.Hour), "Old coffee")
		require.NoError(t, err)
		_, err = f.h.ManualInteractionHandler().Run(f.ctx, c1.ID, repository.InteractionDirectionInbound, now.Add(-24*time.Hour), "Reply 1")
		require.NoError(t, err)
		_, err = f.h.ManualInteractionHandler().Run(f.ctx, c2.ID, repository.InteractionDirectionInbound, now.Add(-time.Hour), "Reply 2")
		require.NoError(t, err)

		idsOf := func(sortField, order string) []uuid.UUID {
			var p listContactsPage
			f.OK(t, "list_contacts", `{"intent":"sort check","sort":"`+sortField+`","order":"`+order+`"}`, &p)
			ids := make([]uuid.UUID, len(p.Items))
			for i, item := range p.Items {
				ids[i] = item.ID
			}
			return ids
		}

		// location asc: Boston (c2), Miami (c3), Zurich (c1)
		assert.Equal(t, []uuid.UUID{c2.ID, c3.ID, c1.ID}, idsOf("location", "asc"))
		// birthday asc: 1985 (c2), 1990 (c3), 1995 (c1)
		assert.Equal(t, []uuid.UUID{c2.ID, c3.ID, c1.ID}, idsOf("birthday", "asc"))
		// last_contacted asc: -72h (c3), -24h (c1), -1h (c2)
		assert.Equal(t, []uuid.UUID{c3.ID, c1.ID, c2.ID}, idsOf("last_contacted", "asc"))
		// last_response_at desc (NULLS LAST): -1h (c2), -24h (c1), -72h mutual (c3)
		assert.Equal(t, []uuid.UUID{c2.ID, c1.ID, c3.ID}, idsOf("last_response_at", "desc"))
	})
}

// TestListContactsDueInZone observes list_contacts due=overdue and due=due_soon
// evaluating today in the server's timezone (Pacific/Kiritimati UTC+14 and
// Pacific/Pago_Pago UTC-11).
func TestListContactsDueInZone(t *testing.T) {
	// spec: MCP-043.filters-and-sorts
	t.Parallel()
	for _, zone := range []string{"Pacific/Kiritimati", "Pacific/Pago_Pago"} {
		t.Run("in "+zone, func(t *testing.T) {
			t.Parallel()
			zonetest.InZone(t, "TestListContactsDueInZoneChild", zone)
		})
	}
}

func TestListContactsDueInZoneChild(t *testing.T) {
	loc := zonetest.Zone(t)
	t.Parallel()
	f := newFixture(t)
	nowLocal := accelerated.GetCurrentTime().In(loc)
	today := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, time.UTC)
	yesterday := today.AddDate(0, 0, -1)

	seedWithContactBy := func(given string, d time.Time) uuid.UUID {
		c := f.seed(t, factory.WithExplicitName(given, "Zone"), factory.WithCadence("monthly"))
		tx, err := f.h.Database().Pool.Begin(f.ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(f.ctx) }()
		_, err = f.h.ContactService().RestoreClockTx(f.ctx, tx, c.ID, service.ContactClock{ContactBy: &d})
		require.NoError(t, err)
		require.NoError(t, tx.Commit(f.ctx))
		return c.ID
	}

	overdueID := seedWithContactBy("Yesterday", yesterday)
	todayID := seedWithContactBy("Today", today)

	var overduePage listContactsPage
	f.OK(t, "list_contacts", `{"intent":"overdue in zone","due":"overdue"}`, &overduePage)
	require.Len(t, overduePage.Items, 1)
	assert.Equal(t, overdueID, overduePage.Items[0].ID)

	var dueSoonPage listContactsPage
	f.OK(t, "list_contacts", `{"intent":"due soon in zone","due":"due_soon"}`, &dueSoonPage)
	require.Len(t, dueSoonPage.Items, 1)
	assert.Equal(t, todayID, dueSoonPage.Items[0].ID)
}
