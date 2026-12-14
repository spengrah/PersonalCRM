//go:build integration_testdb

package mcpknowledge

import (
	"testing"
	"time"

	"personal-crm/backend/internal/repository"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAssertOccurrence observes an occurrence requiring occurred_on, landing
// accepted, and reading back through list_facts as the day it was given,
// whatever the server's time zone. It sets time.Local, so it does not run in
// parallel with the package's other tests.
//
//nolint:paralleltest // sets the process-wide time.Local
func TestAssertOccurrence(t *testing.T) {
	f := newFixture(t)
	assertions := repository.NewAssertionRepository(f.h.Database().Queries)

	t.Run("no occurred_on", func(t *testing.T) {
		// spec: MCP-017.occurrence-day
		c := f.seed(t)
		before := f.count(t, c)
		message := f.refused(t, "assert_fact", factArgs(c, `"predicate":"occurrence","value":"ran a marathon"`))
		assert.Contains(t, message, "occurred_on")
		assert.Equal(t, before, f.count(t, c), "nothing is asserted")
	})

	for _, zone := range []string{"Pacific/Kiritimati", "Pacific/Pago_Pago"} {
		t.Run("a day read back with the server's time zone "+zone, func(t *testing.T) {
			// spec: MCP-017.occurrence-day, KNW-094.day-round-trips
			location, err := time.LoadLocation(zone)
			require.NoError(t, err)
			previous := time.Local
			t.Cleanup(func() { time.Local = previous })
			time.Local = location

			c := f.seed(t)
			got := f.assertFact(t, c, `"predicate":"occurrence","value":"ran a marathon","occurred_on":"2026-03-14"`)
			assert.Equal(t, repository.AssertionStatusAccepted, got.Status)

			stored, err := assertions.GetAssertion(f.ctx, got.ID)
			require.NoError(t, err)
			require.NotNil(t, stored.ValidFrom)
			assert.True(t, stored.ValidFrom.Equal(time.Date(2026, 3, 14, 0, 0, 0, 0, time.UTC)), "stored at UTC midnight, got %s", stored.ValidFrom)

			listed := byID(t, f.facts(t, c, `"limit":25`).Items, got.ID)
			require.NotNil(t, listed.ValidFrom)
			assert.Equal(t, "2026-03-14", *listed.ValidFrom)
			assert.Equal(t, "ran a marathon", listed.textValue(t))
		})
	}
}
