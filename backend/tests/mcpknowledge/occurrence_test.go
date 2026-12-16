//go:build integration_testdb

package mcpknowledge

import (
	"testing"
	"time"

	"personal-crm/backend/internal/repository"
	"personal-crm/backend/tests/zonetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAssertOccurrence observes an occurrence requiring occurred_on, landing
// accepted, and reading back through list_facts as the day it was given,
// whatever the server's time zone. Each zone's round trip runs in a child
// process whose time zone zonetest.InZone sets.
func TestAssertOccurrence(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("no occurred_on", func(t *testing.T) {
		// spec: MCP-040.occurrence-day
		t.Parallel()
		c := f.seed(t)
		before := f.count(t, c)
		message := f.refused(t, "assert_fact", factArgs(c, `"predicate":"occurrence","value":"ran a marathon"`))
		assert.Contains(t, message, "occurred_on")
		assert.Equal(t, before, f.count(t, c), "nothing is asserted")
	})

	for _, zone := range []string{"Pacific/Kiritimati", "Pacific/Pago_Pago"} {
		t.Run("a day read back with the server's time zone "+zone, func(t *testing.T) {
			// spec: MCP-040.occurrence-day, KNW-094.day-round-trips
			t.Parallel()
			zonetest.InZone(t, "TestOccurrenceDayInZone", zone)
		})
	}
}

// TestOccurrenceDayInZone is TestAssertOccurrence's round trip of one day in
// the time zone TZ gave the process. It runs only as that test's child
// process.
func TestOccurrenceDayInZone(t *testing.T) {
	zonetest.Zone(t)
	t.Parallel()

	f := newFixture(t)
	c := f.seed(t)
	got := f.assertFact(t, c, `"predicate":"occurrence","value":"ran a marathon","occurred_on":"2026-03-14"`)
	assert.Equal(t, repository.AssertionStatusAccepted, got.Status)

	stored, err := repository.NewAssertionRepository(f.h.Database().Queries).GetAssertion(f.ctx, got.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.ValidFrom)
	assert.True(t, stored.ValidFrom.Equal(time.Date(2026, 3, 14, 0, 0, 0, 0, time.UTC)), "stored at UTC midnight, got %s", stored.ValidFrom)

	listed := byID(t, f.facts(t, c, `"limit":25`).Items, got.ID)
	require.NotNil(t, listed.ValidFrom)
	assert.Equal(t, "2026-03-14", *listed.ValidFrom)
	assert.Equal(t, "ran a marathon", listed.textValue(t))
}
