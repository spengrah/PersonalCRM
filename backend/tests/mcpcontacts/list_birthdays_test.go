//go:build integration_testdb

package mcpcontacts

import (
	"testing"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/cadence"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/zonetest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type birthdayRow struct {
	ContactID      uuid.UUID `json:"contact_id"`
	FullName       mcp.Text  `json:"full_name"`
	Birthday       string    `json:"birthday"`
	BirthYearKnown bool      `json:"birth_year_known"`
	NextBirthday   string    `json:"next_birthday"`
	DaysUntil      int       `json:"days_until"`
}

type listBirthdaysPage struct {
	Items      []birthdayRow `json:"items"`
	NextCursor string        `json:"next_cursor"`
}

func TestListBirthdays(t *testing.T) {
	t.Parallel()

	t.Run("lists upcoming birthdays within default and custom window, ordered and paginated", func(t *testing.T) {
		// spec: MCP-045.window-and-wraparound, MCP-045.order-and-fields
		t.Parallel()
		f := newFixture(t)
		today := cadence.Today(accelerated.GetCurrentTime())
		bdayAt := func(deltaDays int) time.Time {
			d := today.AddDate(0, 0, deltaDays)
			// Use a leap birth year (1992) so even Feb 29 dates stay valid.
			return time.Date(1992, d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
		}

		todayB := f.seed(t, factory.WithExplicitName("B", "Today"), factory.WithBirthday(bdayAt(0)))
		todayA := f.seed(t, factory.WithExplicitName("A", "Today"), factory.WithBirthday(bdayAt(0)))
		in5 := today.AddDate(0, 0, 5)
		yearless := f.seed(t, factory.WithExplicitName("Yearless", "Soon"), factory.WithBirthday1900Sentinel(in5.Month(), in5.Day()))
		in10 := f.seed(t, factory.WithExplicitName("Ten", "Days"), factory.WithBirthday(bdayAt(10)))
		in45 := f.seed(t, factory.WithExplicitName("FortyFive", "Days"), factory.WithBirthday(bdayAt(45)))
		_ = f.seed(t, factory.WithExplicitName("Yesterday", "Person"), factory.WithBirthday(bdayAt(-1)))
		_ = f.seed(t, factory.WithExplicitName("No", "Birthday"))

		deleted := f.seed(t, factory.WithExplicitName("Deleted", "Today"), factory.WithBirthday(bdayAt(0)))
		require.NoError(t, f.h.ContactService().DeleteContact(f.ctx, deleted.ID))

		// Default within_days=30 returns todayA, todayB, yearless, in10 in (days_until, full_name, id) order.
		var page listBirthdaysPage
		f.OK(t, "list_birthdays", `{"intent":"upcoming birthdays"}`, &page)
		require.Len(t, page.Items, 4)
		assert.Equal(t, todayA.ID, page.Items[0].ContactID)
		assert.Equal(t, 0, page.Items[0].DaysUntil)
		assert.True(t, page.Items[0].BirthYearKnown)
		assert.Equal(t, today.Format(time.DateOnly), page.Items[0].NextBirthday)
		assert.Equal(t, todayB.ID, page.Items[1].ContactID)
		assert.Equal(t, 0, page.Items[1].DaysUntil)
		assert.Equal(t, yearless.ID, page.Items[2].ContactID)
		assert.False(t, page.Items[2].BirthYearKnown, "sentinel year 1900 sets birth_year_known=false")
		assert.Equal(t, in5.Format("01-02"), page.Items[2].Birthday, "sentinel year 1900 omits year")
		assert.Equal(t, 5, page.Items[2].DaysUntil)
		assert.Equal(t, in10.ID, page.Items[3].ContactID)
		assert.Equal(t, 10, page.Items[3].DaysUntil)
		assert.Empty(t, page.NextCursor)

		// Pagination with limit=2 across within_days=60 includes yearless, in10, in45 across subsequent pages.
		var p1 listBirthdaysPage
		f.OK(t, "list_birthdays", `{"intent":"page 1","within_days":60,"limit":2}`, &p1)
		require.Len(t, p1.Items, 2)
		require.NotEmpty(t, p1.NextCursor)

		var p2 listBirthdaysPage
		f.OK(t, "list_birthdays", `{"intent":"page 2","within_days":60,"limit":2,"cursor":"`+p1.NextCursor+`"}`, &p2)
		require.Len(t, p2.Items, 2)
		assert.Equal(t, yearless.ID, p2.Items[0].ContactID)
		assert.Equal(t, in10.ID, p2.Items[1].ContactID)
		require.NotEmpty(t, p2.NextCursor)

		var p3 listBirthdaysPage
		f.OK(t, "list_birthdays", `{"intent":"page 3","within_days":60,"limit":2,"cursor":"`+p2.NextCursor+`"}`, &p3)
		require.Len(t, p3.Items, 1)
		assert.Equal(t, in45.ID, p3.Items[0].ContactID)
		assert.Empty(t, p3.NextCursor)

		// Invalid within_days and cursor are refused as tool errors.
		f.Refused(t, "list_birthdays", `{"intent":"zero days","within_days":0}`)
		f.Refused(t, "list_birthdays", `{"intent":"too many days","within_days":366}`)
		f.Refused(t, "list_birthdays", `{"intent":"bad cursor","cursor":"invalid"}`)
	})

	t.Run("handles year wraparound and Feb 29 in non-leap and leap years", func(t *testing.T) {
		// spec: MCP-045.window-and-wraparound, MCP-045.feb-29-non-leap
		t.Parallel()
		f := newFixture(t)
		repo := repository.NewContactRepository(f.h.Database().Queries)

		jan5 := f.seed(t, factory.WithExplicitName("Jan", "Five"), factory.WithBirthday(time.Date(1990, 1, 5, 0, 0, 0, 0, time.UTC)))
		dec25 := f.seed(t, factory.WithExplicitName("Dec", "TwentyFive"), factory.WithBirthday(time.Date(1988, 12, 25, 0, 0, 0, 0, time.UTC)))
		feb29 := f.seed(t, factory.WithExplicitName("Leap", "Baby"), factory.WithBirthday(time.Date(1992, 2, 29, 0, 0, 0, 0, time.UTC)))

		// Year wraparound: Dec 20 + 30 days includes Dec 25 (5 days) and Jan 5 next year (16 days).
		dec20 := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
		wrapRows, err := repo.ListUpcomingBirthdays(f.ctx, dec20, 30, 10, 0)
		require.NoError(t, err)
		require.Len(t, wrapRows, 2)
		assert.Equal(t, dec25.ID, wrapRows[0].ContactID)
		assert.Equal(t, "2026-12-25", wrapRows[0].NextBirthday.Format(time.DateOnly))
		assert.Equal(t, 5, wrapRows[0].DaysUntil)
		assert.Equal(t, jan5.ID, wrapRows[1].ContactID)
		assert.Equal(t, "2027-01-05", wrapRows[1].NextBirthday.Format(time.DateOnly))
		assert.Equal(t, 16, wrapRows[1].DaysUntil)

		// Non-leap year (2026): Feb 29 birthday is observed on 2026-02-28.
		feb20NonLeap := time.Date(2026, 2, 20, 0, 0, 0, 0, time.UTC)
		nonLeapRows, err := repo.ListUpcomingBirthdays(f.ctx, feb20NonLeap, 30, 10, 0)
		require.NoError(t, err)
		require.Len(t, nonLeapRows, 1)
		assert.Equal(t, feb29.ID, nonLeapRows[0].ContactID)
		assert.Equal(t, "1992-02-29", nonLeapRows[0].Birthday.Format(time.DateOnly))
		assert.Equal(t, "2026-02-28", nonLeapRows[0].NextBirthday.Format(time.DateOnly))
		assert.Equal(t, 8, nonLeapRows[0].DaysUntil)

		// Leap year (2028): Feb 29 birthday is observed on 2028-02-29.
		feb20Leap := time.Date(2028, 2, 20, 0, 0, 0, 0, time.UTC)
		leapRows, err := repo.ListUpcomingBirthdays(f.ctx, feb20Leap, 30, 10, 0)
		require.NoError(t, err)
		require.Len(t, leapRows, 1)
		assert.Equal(t, feb29.ID, leapRows[0].ContactID)
		assert.Equal(t, "2028-02-29", leapRows[0].NextBirthday.Format(time.DateOnly))
		assert.Equal(t, 9, leapRows[0].DaysUntil)
	})
}

// TestListBirthdaysInZone observes list_birthdays evaluating today in the
// server's timezone (Pacific/Kiritimati UTC+14 and Pacific/Pago_Pago UTC-11).
func TestListBirthdaysInZone(t *testing.T) {
	// spec: MCP-045.window-and-wraparound
	t.Parallel()
	for _, zone := range []string{"Pacific/Kiritimati", "Pacific/Pago_Pago"} {
		t.Run("in "+zone, func(t *testing.T) {
			t.Parallel()
			zonetest.InZone(t, "TestListBirthdaysInZoneChild", zone)
		})
	}
}

func TestListBirthdaysInZoneChild(t *testing.T) {
	loc := zonetest.Zone(t)
	t.Parallel()
	f := newFixture(t)
	nowLocal := accelerated.GetCurrentTime().In(loc)
	today := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, time.UTC)
	yesterday := today.AddDate(0, 0, -1)

	todayC := f.seed(t, factory.WithExplicitName("Today", "Zone"), factory.WithBirthday(time.Date(1992, today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)))
	_ = f.seed(t, factory.WithExplicitName("Yesterday", "Zone"), factory.WithBirthday(time.Date(1992, yesterday.Month(), yesterday.Day(), 0, 0, 0, 0, time.UTC)))

	var page listBirthdaysPage
	f.OK(t, "list_birthdays", `{"intent":"today in zone","within_days":1}`, &page)
	require.Len(t, page.Items, 1)
	assert.Equal(t, todayC.ID, page.Items[0].ContactID)
	assert.Equal(t, 0, page.Items[0].DaysUntil)
	assert.Equal(t, today.Format(time.DateOnly), page.Items[0].NextBirthday)
}
