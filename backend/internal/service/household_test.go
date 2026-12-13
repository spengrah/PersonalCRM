package service

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStaleLocations(t *testing.T) {
	t.Parallel()
	member := func(location string) HouseholdMember {
		return HouseholdMember{ContactID: uuid.New(), FullName: "Contact A", Location: location}
	}

	t.Run("a Location naming another city is stale", func(t *testing.T) {
		// spec: OCC-011.stale-when-location-names-other-city
		stale := staleLocations("Taos", []HouseholdMember{member("Denver, CO")})
		require.Len(t, stale, 1)
		assert.Equal(t, "Denver, CO", stale[0].Location)
	})

	t.Run("any part but the region names the city", func(t *testing.T) {
		// spec: OCC-011.city-is-any-part-but-region
		for _, location := range []string{"Taos", "taos, NM", "  Taos ,New Mexico", "123 Example St, Taos, NM"} {
			assert.Empty(t, staleLocations("Taos", []HouseholdMember{member(location)}), location)
		}
		for _, location := range []string{"Albany, New York", "New York City, NY", "123 Example St, Albany, New York"} {
			assert.Len(t, staleLocations("New York", []HouseholdMember{member(location)}), 1, location)
		}
	})

	t.Run("no Location or no city is never stale", func(t *testing.T) {
		// spec: OCC-011.no-location-or-city-never-stale
		assert.Empty(t, staleLocations("Taos", []HouseholdMember{member(""), member("   ")}))
		assert.Empty(t, staleLocations("  ", []HouseholdMember{member("Denver, CO")}))
	})
}

func TestAddressCityLabel(t *testing.T) {
	t.Parallel()
	// spec: OCC-012.adopt-sets-location-to-city
	assert.Equal(t, "Taos, NM", Address{City: "Taos", State: "NM"}.cityLabel())
	assert.Equal(t, "Taos", Address{City: "Taos"}.cityLabel())
}
