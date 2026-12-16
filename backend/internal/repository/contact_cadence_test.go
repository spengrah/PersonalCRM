package repository

import (
	"testing"
	"time"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/tests/zonetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDecideContactByAfterDeleteInZone runs
// TestDecideContactByAfterDeleteInZoneChild with the process in
// America/Chicago, so the override guard reads contact_by dates written while
// the CRM read calendar days in UTC.
func TestDecideContactByAfterDeleteInZone(t *testing.T) {
	t.Parallel()
	zonetest.InZone(t, "TestDecideContactByAfterDeleteInZoneChild", "America/Chicago")
}

// TestDecideContactByAfterDeleteInZoneChild is
// TestDecideContactByAfterDeleteInZone's check in a child process. A deletion
// moved last_contacted from old to remaining; contact_by is given as a DATE
// decodes, at UTC midnight.
func TestDecideContactByAfterDeleteInZoneChild(t *testing.T) {
	zonetest.Zone(t)
	t.Parallel()
	date := func(y int, m time.Month, d int) *time.Time {
		v := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
		return &v
	}
	at := func(v time.Time) *time.Time { return &v }
	weekly := "weekly"

	tests := []struct {
		name      string
		old       time.Time
		contactBy *time.Time
		directSet *time.Time
		skippedAt *time.Time
		remaining time.Time
		want      *time.Time
	}{
		{
			// 02:30Z on 12-10 is 20:30 on 12-09 in Chicago; in UTC the cadence gave 12-17.
			name:      "a contact-by the cadence gave in UTC is re-derived",
			old:       time.Date(2026, time.December, 10, 2, 30, 0, 0, time.UTC),
			contactBy: date(2026, time.December, 17),
			remaining: time.Date(2026, time.December, 1, 15, 0, 0, 0, time.UTC),
			want:      date(2026, time.December, 8),
		},
		{
			name:      "a contact-by the cadence gave in Chicago is re-derived",
			old:       time.Date(2026, time.December, 10, 2, 30, 0, 0, time.UTC),
			contactBy: date(2026, time.December, 16),
			remaining: time.Date(2026, time.December, 1, 15, 0, 0, 0, time.UTC),
			want:      date(2026, time.December, 8),
		},
		{
			name:      "an override is kept",
			old:       time.Date(2026, time.December, 10, 2, 30, 0, 0, time.UTC),
			contactBy: date(2026, time.December, 20),
			remaining: time.Date(2026, time.December, 1, 15, 0, 0, 0, time.UTC),
			want:      date(2026, time.December, 20),
		},
		{
			// The cadence gives 12-16 in Chicago; the user moved the Todoist
			// deadline one day later, to the date UTC would give.
			name:      "a deadline the user set one day later is kept",
			old:       time.Date(2026, time.December, 10, 2, 30, 0, 0, time.UTC),
			contactBy: date(2026, time.December, 17),
			directSet: date(2026, time.December, 17),
			remaining: time.Date(2026, time.December, 1, 15, 0, 0, 0, time.UTC),
			want:      date(2026, time.December, 17),
		},
		{
			name:      "a skip's date is kept on the day the UTC date names",
			old:       time.Date(2026, time.December, 10, 2, 30, 0, 0, time.UTC),
			contactBy: date(2026, time.December, 17),
			skippedAt: at(time.Date(2026, time.December, 10, 15, 0, 0, 0, time.UTC)),
			remaining: time.Date(2026, time.December, 1, 15, 0, 0, 0, time.UTC),
			want:      date(2026, time.December, 17),
		},
		{
			// A date-only entry migration 114 moved to Chicago midnight (05:00Z,
			// CDT); its contact-by was written in UTC from 00:00Z, across the
			// autumn change.
			name:      "a moved date-only entry's contact-by across the autumn change is re-derived",
			old:       time.Date(2026, time.October, 28, 5, 0, 0, 0, time.UTC),
			contactBy: date(2026, time.November, 4),
			remaining: time.Date(2026, time.October, 20, 15, 0, 0, 0, time.UTC),
			want:      date(2026, time.October, 27),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			// spec: CAD-010.utc-written-contact-by-not-override
			row := &db.ComputeContactDatesAfterDeleteRow{
				OldLastContacted: at(test.old), OldContactBy: test.contactBy, Cadence: &weekly,
				ContactByDirectSetValue: test.directSet, LastSkippedAt: test.skippedAt,
			}
			got := decideContactByAfterDelete(row, at(test.remaining))
			require.NotNil(t, got)
			assert.Equal(t, test.want.Format(time.DateOnly), got.Format(time.DateOnly))
		})
	}
}
