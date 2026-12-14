//go:build integration_testdb

package mcpknowledge

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestListFacts observes list_facts returning a contact's current accepted
// facts and edges whoever produced them, superseded and ended ones only on
// request and marked, and never a proposal or a provenance quote.
func TestListFacts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("facts from the extractor, the user and an agent", func(t *testing.T) {
		// spec: MCP-010.current-accepted
		// TODO: cite MCP-031 in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		t.Parallel()
		c := f.seed(t)
		byUser := f.direct(t, text(c, "how_met", "at a climbing gym", userLocator()))
		byExtractor := f.direct(t, text(c, "preference", "window seats", extractorLocator("I always take the window seat")))
		byAgent := f.assertFact(t, c, `"predicate":"job_title","value":"Engineer"`)

		items := f.facts(t, c, `"limit":25`).Items
		assert.Equal(t, "at a climbing gym", byID(t, items, byUser.ID).textValue(t))
		assert.Equal(t, "window seats", byID(t, items, byExtractor.ID).textValue(t))
		assert.Equal(t, "Engineer", byID(t, items, byAgent.ID).textValue(t))
	})

	t.Run("a superseded fact without and with include_history", func(t *testing.T) {
		// spec: MCP-010.current-accepted, MCP-010.history-on-request
		t.Parallel()
		c := f.seed(t)
		old := f.assertFact(t, c, `"predicate":"job_title","value":"Engineer"`)
		current := f.assertFact(t, c, `"predicate":"job_title","value":"Manager"`)

		items := f.facts(t, c, `"limit":25`).Items
		assert.NotContains(t, ids(items), old.ID)
		assert.Empty(t, byID(t, items, current.ID).Status)

		items = f.facts(t, c, `"limit":25,"include_history":true`).Items
		assert.Equal(t, "superseded", byID(t, items, old.ID).Status)
		assert.Equal(t, "Engineer", byID(t, items, old.ID).textValue(t))
		assert.Empty(t, byID(t, items, current.ID).Status)
	})

	t.Run("a fact whose dates ended without and with include_history", func(t *testing.T) {
		// spec: MCP-010.history-on-request
		t.Parallel()
		c := f.seed(t)
		ended := f.assertFact(t, c, `"predicate":"traveling","value":true,"valid_from":"2020-01-01","valid_to":"2020-02-01"`)

		assert.NotContains(t, ids(f.facts(t, c, `"limit":25`).Items), ended.ID)

		got := byID(t, f.facts(t, c, `"limit":25,"include_history":true`).Items, ended.ID)
		assert.Equal(t, "bounded", got.Status)
		assert.JSONEq(t, `true`, string(got.Value))
		assert.Equal(t, "2020-01-01", *got.ValidFrom)
		assert.Equal(t, "2020-02-01", *got.ValidTo)
	})

	t.Run("a proposed fact is never listed", func(t *testing.T) {
		// spec: MCP-010.no-proposals-no-quotes
		t.Parallel()
		c, partner := f.seed(t), f.seed(t)
		proposed := f.assertFact(t, c, `"predicate":"partner_of","object_contact_id":"`+partner.String()+`"`)
		require.Equal(t, "proposed", proposed.Status)

		assert.NotContains(t, ids(f.facts(t, c, `"limit":25,"include_history":true`).Items), proposed.ID)
		assert.NotContains(t, ids(f.facts(t, partner, `"limit":25,"include_history":true`).Items), proposed.ID)
	})

	t.Run("a fact whose provenance has a quote", func(t *testing.T) {
		// spec: MCP-010.no-proposals-no-quotes
		t.Parallel()
		c := f.seed(t)
		quote := "quoted-" + uuid.NewString()
		quoted := f.direct(t, text(c, "preference", "aisle seats", extractorLocator(quote)))

		result, isError := f.call(t, "list_facts", `{"intent":"prepare for a call","contact_id":"`+c.String()+`","limit":25,"include_history":true}`)
		require.False(t, isError, result)
		assert.Contains(t, result, quoted.ID.String())
		assert.NotContains(t, result, quote)
	})

	t.Run("a second page", func(t *testing.T) {
		// spec: MCP-010.current-accepted
		// TODO: cite MCP-008 in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		t.Parallel()
		c := f.seed(t)
		for _, v := range []string{"tea", "rain", "jazz"} {
			f.assertFact(t, c, `"predicate":"preference","value":"`+v+`"`)
		}
		all := f.facts(t, c, `"limit":25`)
		require.Empty(t, all.NextCursor)
		require.GreaterOrEqual(t, len(all.Items), 3)

		var paged []uuid.UUID
		cursor := ""
		for {
			extra := `"limit":2`
			if cursor != "" {
				extra += `,"cursor":"` + cursor + `"`
			}
			page := f.facts(t, c, extra)
			assert.LessOrEqual(t, len(page.Items), 2)
			paged = append(paged, ids(page.Items)...)
			if cursor = page.NextCursor; cursor == "" {
				break
			}
		}
		assert.Equal(t, ids(all.Items), paged, "the pages hold every fact once, in one order")
	})

	t.Run("an edge listed from each contact's side", func(t *testing.T) {
		// spec: MCP-010.current-accepted
		t.Parallel()
		a, b, grandchild := f.seed(t), f.seed(t), f.seed(t)
		knows := f.assertFact(t, a, `"predicate":"knows","object_contact_id":"`+b.String()+`"`)
		grandparent := f.assertFact(t, a, `"predicate":"grandparent_of","object_contact_id":"`+grandchild.String()+`"`)

		for _, side := range []struct {
			name             string
			contact          uuid.UUID
			assertion        uuid.UUID
			wantPredicate    string
			wantOtherContact uuid.UUID
		}{
			{"knows from its subject", a, knows.ID, "knows", b},
			{"knows from its object", b, knows.ID, "knows", a},
			{"grandparent_of from the grandparent", a, grandparent.ID, "grandparent_of", grandchild},
			{"grandparent_of from the grandchild", grandchild, grandparent.ID, "grandchild_of", a},
		} {
			got := byID(t, f.facts(t, side.contact, `"limit":25`).Items, side.assertion)
			assert.Equal(t, side.wantPredicate, got.Predicate, side.name)
			require.NotNil(t, got.Object, side.name)
			assert.Equal(t, &side.wantOtherContact, got.Object.ContactID, side.name)
			assert.NotEmpty(t, got.Object.Label.Text, side.name)
		}
	})

	t.Run("a soft-deleted contact is not found", func(t *testing.T) {
		t.Parallel()
		message := f.refused(t, "list_facts", `{"intent":"prepare for a call","contact_id":"`+f.deleted(t).String()+`"}`)
		assert.Contains(t, message, "search_contacts")
	})
}
