//go:build integration_testdb

package mcpknowledge

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"personal-crm/backend/internal/repository"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// zoneEnv names the time zone TestOccurrenceDayInZone checks the process
// runs in. TestAssertOccurrence sets it, with TZ, only for that test's child
// process.
const zoneEnv = "MCPKNOWLEDGE_OCCURRENCE_ZONE"

// TestAssertOccurrence observes an occurrence requiring occurred_on, landing
// accepted, and reading back through list_facts as the day it was given,
// whatever the server's time zone. Each zone's round trip runs in a child
// process of the test binary whose TZ is set before it starts, so no code
// assigns time.Local while the server's goroutines read it.
func TestAssertOccurrence(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("no occurred_on", func(t *testing.T) {
		// spec: MCP-017.occurrence-day
		t.Parallel()
		c := f.seed(t)
		before := f.count(t, c)
		message := f.refused(t, "assert_fact", factArgs(c, `"predicate":"occurrence","value":"ran a marathon"`))
		assert.Contains(t, message, "occurred_on")
		assert.Equal(t, before, f.count(t, c), "nothing is asserted")
	})

	for _, zone := range []string{"Pacific/Kiritimati", "Pacific/Pago_Pago"} {
		t.Run("a day read back with the server's time zone "+zone, func(t *testing.T) {
			// spec: MCP-017.occurrence-day, KNW-094.day-round-trips
			t.Parallel()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestOccurrenceDayInZone$", "-test.count=1", "-test.v")
			cmd.Env = append(childEnv(), "TZ="+zone, zoneEnv+"="+zone)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			assert.Contains(t, string(out), "--- PASS: TestOccurrenceDayInZone", "the round trip ran in the child, not skipped:\n%s", out)
		})
	}
}

// childEnv is this process's environment with DATABASE_URL as the binary
// started with it, so the child's TestMain clones the template itself.
func childEnv() []string {
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "DATABASE_URL=") {
			env = append(env, kv)
		}
	}
	if databaseURL != "" {
		env = append(env, "DATABASE_URL="+databaseURL)
	}
	return env
}

// TestOccurrenceDayInZone is TestAssertOccurrence's round trip of one day in
// the time zone TZ gave the process. It runs only as that test's child
// process.
func TestOccurrenceDayInZone(t *testing.T) {
	zone := os.Getenv(zoneEnv)
	if zone == "" {
		t.Skip("runs only as TestAssertOccurrence's child process, which sets " + zoneEnv)
	}
	t.Parallel()
	location, err := time.LoadLocation(zone)
	require.NoError(t, err)
	noon := func(l *time.Location) int { _, offset := time.Date(2026, 3, 14, 12, 0, 0, 0, l).Zone(); return offset }
	require.Equal(t, noon(location), noon(time.Local), "TZ set the process's time zone to %s", zone)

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
