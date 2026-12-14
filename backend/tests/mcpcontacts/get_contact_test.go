//go:build integration_testdb

package mcpcontacts

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic/factory"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGetContact observes get_contact returning a contact's profile and
// nothing else.
func TestGetContact(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("a contact with two methods, a household with a mailing address, a note, a fact, an interaction and a holiday card", func(t *testing.T) {
		// spec: MCP-009.profile-fields, MCP-009.profile-only
		birthday := time.Date(1990, 4, 2, 0, 0, 0, 0, time.UTC)
		c := f.seed(t, factory.WithEmail(), factory.WithPhone(), factory.WithCadence("monthly"),
			factory.WithLocation("Lisbon"), factory.WithHowMet("a conference"), factory.WithBirthday(birthday))

		address := service.Address{Address1: "1 Main St", City: "Taos", State: "NM", Zip: "87571", Country: "US"}
		withAddress, err := f.households.SetContactMailingAddress(f.ctx, c.ID, address)
		require.NoError(t, err)
		require.NotNil(t, withAddress.Household)
		yes := true
		_, err = f.households.SetCard(f.ctx, withAddress.Household.ID, accelerated.GetCurrentTime().Year(), service.CardPatch{Sending: &yes})
		require.NoError(t, err)

		noteBody := "note-" + marker()
		_, err = f.h.SeedNote(f.ctx, c.ID, noteBody)
		require.NoError(t, err)
		fact := f.h.Generator().FactAssertion("job_title")
		_, err = f.h.ReplayAssertion(f.ctx, c.ID, fact)
		require.NoError(t, err)
		description := "interaction-" + marker()
		_, err = f.h.ContactService().RecordInteraction(f.ctx, repository.RecordInteractionRequest{
			ContactID: c.ID, Source: repository.InteractionSourceManual, OccurredAt: accelerated.GetCurrentTime().Add(-time.Hour),
			Description: &description, Direction: repository.InteractionDirectionMutual,
		})
		require.NoError(t, err)

		stored := f.stored(t, c.ID)
		require.Len(t, stored.Methods, 2)
		require.NotNil(t, stored.LastContacted, "the interaction sets last contacted")
		require.NotNil(t, stored.ContactBy)

		text, isError := f.Call(t, "get_contact", `{"intent":"prepare for a call","contact_id":"`+c.ID.String()+`"}`)
		require.False(t, isError, text)
		for _, absent := range []string{noteBody, fact.ValueText, description} {
			assert.NotContains(t, text, absent, "get_contact returns no notes, facts or interactions")
		}

		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(text), &fields))
		assert.ElementsMatch(t, []string{
			"id", "full_name", "methods", "cadence", "contact_by", "last_contacted",
			"location", "birthday", "how_met", "household",
		}, slices.Collect(maps.Keys(fields)))

		var got struct {
			FullName      string      `json:"full_name"`
			Methods       []gotMethod `json:"methods"`
			Cadence       string      `json:"cadence"`
			ContactBy     string      `json:"contact_by"`
			LastContacted time.Time   `json:"last_contacted"`
			Location      string      `json:"location"`
			Birthday      string      `json:"birthday"`
			HowMet        string      `json:"how_met"`
			Household     map[string]json.RawMessage
		}
		require.NoError(t, json.Unmarshal([]byte(text), &got))
		assert.Equal(t, stored.FullName, got.FullName)
		wantMethods := make([]gotMethod, len(stored.Methods))
		for i, m := range stored.Methods {
			wantMethods[i] = gotMethod{ID: m.ID, Type: m.Type, Value: m.Value, IsPrimary: m.IsPrimary}
		}
		assert.ElementsMatch(t, wantMethods, got.Methods)
		assert.Equal(t, "monthly", got.Cadence)
		assert.Equal(t, stored.ContactBy.Format(time.DateOnly), got.ContactBy)
		assert.True(t, stored.LastContacted.Equal(got.LastContacted))
		assert.Equal(t, "Lisbon", got.Location)
		assert.Equal(t, "1990-04-02", got.Birthday)
		assert.Equal(t, "a conference", got.HowMet)

		household := struct {
			ID           string            `json:"id"`
			EnvelopeName string            `json:"envelope_name"`
			Address      map[string]string `json:"address"`
		}{}
		raw, err := json.Marshal(got.Household)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &household))
		assert.ElementsMatch(t, []string{"id", "envelope_name", "address"}, slices.Collect(maps.Keys(got.Household)),
			"the household carries no card state")
		assert.Equal(t, withAddress.Household.ID.String(), household.ID)
		assert.Equal(t, withAddress.Household.EnvelopeName, household.EnvelopeName)
		assert.Equal(t, map[string]string{
			"address_1": "1 Main St", "city": "Taos", "state": "NM", "zip": "87571", "country": "US",
		}, household.Address)
	})
}
