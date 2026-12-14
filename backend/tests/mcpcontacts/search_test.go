//go:build integration_testdb

package mcpcontacts

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic/factory"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// foundContact is one search_contacts item as the agent receives it.
type foundContact struct {
	ID            uuid.UUID    `json:"id"`
	FullName      mcp.Text     `json:"full_name"`
	PrimaryMethod *foundMethod `json:"primary_method"`
	Location      *mcp.Text    `json:"location"`
	LastContacted *time.Time   `json:"last_contacted"`
}

// foundMethod is a search_contacts item's primary method as the agent
// receives it.
type foundMethod struct {
	ID        uuid.UUID `json:"id"`
	Type      string    `json:"type"`
	Value     mcp.Text  `json:"value"`
	IsPrimary bool      `json:"is_primary"`
}

// gotMethod is a contact method as the agent receives it.
type gotMethod struct {
	ID        uuid.UUID `json:"id"`
	Type      string    `json:"type"`
	Value     string    `json:"value"`
	IsPrimary bool      `json:"is_primary"`
}

func (f *fixture) search(t *testing.T, args string) mcp.Page[foundContact] {
	t.Helper()
	var page mcp.Page[foundContact]
	f.ok(t, "search_contacts", args, &page)
	return page
}

func ids(items []foundContact) []uuid.UUID {
	out := make([]uuid.UUID, len(items))
	for i, c := range items {
		out[i] = c.ID
	}
	return out
}

// TestSearchContacts observes search_contacts matching names and method
// values in ListContactsPage's order and paging its matches.
func TestSearchContacts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("search by name", func(t *testing.T) {
		// spec: MCP-009.search-ranked
		m := marker()
		c := f.seed(t, factory.WithNameMarker(m), factory.WithLocation("Lisbon"))
		f.seed(t)
		_, err := f.h.ContactService().RecordInteraction(f.ctx, repository.RecordInteractionRequest{
			ContactID: c.ID, Source: repository.InteractionSourceManual, OccurredAt: accelerated.GetCurrentTime().Add(-time.Hour),
			Direction: repository.InteractionDirectionMutual,
		})
		require.NoError(t, err)
		want := f.stored(t, c.ID)
		require.NotNil(t, want.LastContacted, "the interaction sets last contacted")

		page := f.search(t, `{"intent":"find a friend","query":"`+m+`"}`)
		require.Len(t, page.Items, 1)
		got := page.Items[0]
		assert.Equal(t, want.ID, got.ID)
		assert.Equal(t, mcp.Text{Text: want.FullName}, got.FullName)
		require.NotNil(t, got.PrimaryMethod)
		require.NotNil(t, want.PrimaryMethod)
		assert.Equal(t, foundMethod{ID: want.PrimaryMethod.ID, Type: want.PrimaryMethod.Type, Value: mcp.Text{Text: want.PrimaryMethod.Value}, IsPrimary: true}, *got.PrimaryMethod)
		require.NotNil(t, got.Location)
		assert.Equal(t, mcp.Text{Text: "Lisbon"}, *got.Location)
		require.NotNil(t, got.LastContacted)
		assert.True(t, want.LastContacted.Equal(*got.LastContacted))
		assert.Empty(t, page.NextCursor)
	})

	t.Run("search by an email value", func(t *testing.T) {
		// spec: MCP-009.search-ranked
		want := f.seed(t, factory.WithEmail(), factory.WithPhone())
		f.seed(t)
		require.NotNil(t, want.PrimaryMethod)
		require.Equal(t, "email", want.PrimaryMethod.Type)

		page := f.search(t, `{"intent":"find a friend","query":"`+want.PrimaryMethod.Value+`"}`)
		assert.Equal(t, []uuid.UUID{want.ID}, ids(page.Items))
	})

	t.Run("a query's order equals ListContactsPage's for the same query", func(t *testing.T) {
		// spec: MCP-009.search-ranked
		m := marker()
		// The marker in a contact's name and in its methods ranks it above a
		// contact holding the marker in its name alone.
		for range 3 {
			f.seed(t, factory.WithNameMarker(m))
		}
		strong, err := f.h.SeedContact(f.ctx, f.h.Generator().Contact(factory.WithNameMarker(m+" "+m), factory.WithNoMethods()))
		require.NoError(t, err)
		_, err = f.methods.ApplyOperations(f.ctx, strong.ID, []service.ContactMethodOperation{
			{Op: service.MethodOpAdd, Type: "telegram", Value: m},
		})
		require.NoError(t, err)

		want, _, err := f.h.ContactService().ListContactsPage(f.ctx, repository.ListContactsParams{Query: m, Limit: 25})
		require.NoError(t, err)
		require.Len(t, want, 4)
		require.Equal(t, strong.ID, want[0].ID, "the fixture ranks one contact above the others")

		page := f.search(t, `{"intent":"find a friend","query":"`+m+`","limit":25}`)
		wantIDs := make([]uuid.UUID, len(want))
		for i, c := range want {
			wantIDs[i] = c.ID
		}
		assert.Equal(t, wantIDs, ids(page.Items))
	})

	t.Run("a contact whose name, location and primary method are over 2,000 characters: each truncated and flagged, whole from get_contact", func(t *testing.T) {
		// TODO: cite MCP-008 in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		// The import path stores a name and a method value at any length
		// through CreateContact.
		m := marker()
		name := m + " " + strings.Repeat("é", 2100)
		location := strings.Repeat("ü", 2100)
		handle := m + strings.Repeat("x", 2100)
		c, _, err := f.h.ContactService().CreateContact(f.ctx,
			repository.CreateContactRequest{FullName: name, Location: &location},
			[]service.ContactMethodInput{{Type: "telegram", Value: handle, IsPrimary: true}})
		require.NoError(t, err)

		page := f.search(t, `{"intent":"find a friend","query":"`+m+`"}`)
		require.Len(t, page.Items, 1)
		got := page.Items[0]
		assert.Equal(t, c.ID, got.ID)
		requireCut := func(t *testing.T, whole string, got mcp.Text) {
			t.Helper()
			assert.True(t, got.Truncated)
			assert.Equal(t, 2000, utf8.RuneCountInString(got.Text))
			assert.True(t, strings.HasPrefix(whole, got.Text))
		}
		requireCut(t, name, got.FullName)
		require.NotNil(t, got.Location)
		requireCut(t, location, *got.Location)
		require.NotNil(t, got.PrimaryMethod)
		requireCut(t, handle, got.PrimaryMethod.Value)

		var whole struct {
			FullName string      `json:"full_name"`
			Location string      `json:"location"`
			Methods  []gotMethod `json:"methods"`
		}
		f.ok(t, "get_contact", `{"intent":"read a friend","contact_id":"`+c.ID.String()+`"}`, &whole)
		assert.Equal(t, name, whole.FullName)
		assert.Equal(t, location, whole.Location)
		require.Len(t, whole.Methods, 1)
		assert.Equal(t, handle, whole.Methods[0].Value)
	})

	m := marker()
	for range 27 {
		f.seed(t, factory.WithNameMarker(m))
	}

	t.Run("no limit: 10 contacts", func(t *testing.T) {
		// TODO: cite MCP-008 in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		page := f.search(t, `{"intent":"find a friend","query":"`+m+`"}`)
		assert.Len(t, page.Items, 10)
		assert.NotEmpty(t, page.NextCursor)
	})

	t.Run("a limit of 30: 25 contacts and no error", func(t *testing.T) {
		// TODO: cite MCP-008 in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		page := f.search(t, `{"intent":"find a friend","query":"`+m+`","limit":30}`)
		assert.Len(t, page.Items, 25)
		assert.NotEmpty(t, page.NextCursor)
	})

	t.Run("contacts tying on rank and name paged by cursor: each returned once", func(t *testing.T) {
		// TODO: cite MCP-008 in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		m := marker()
		want := map[uuid.UUID]bool{}
		for range 5 {
			c, err := f.h.SeedContact(f.ctx, f.h.Generator().Contact(factory.WithExplicitName("Tie", m), factory.WithNoMethods()))
			require.NoError(t, err)
			want[c.ID] = true
		}

		got := map[uuid.UUID]int{}
		cursor := ""
		for pages := 0; ; pages++ {
			require.Less(t, pages, 5, "paging ends")
			args := `{"intent":"find a friend","query":"` + m + `","limit":2`
			if cursor != "" {
				args += `,"cursor":"` + cursor + `"`
			}
			page := f.search(t, args+`}`)
			assert.LessOrEqual(t, len(page.Items), 2, "a page holds at most the limit")
			if pages == 0 {
				require.NotEmpty(t, page.NextCursor, "the ties span more than one page")
			}
			for _, c := range page.Items {
				assert.Equal(t, page.Items[0].FullName, c.FullName, "the contacts tie on name")
				got[c.ID]++
			}
			if cursor = page.NextCursor; cursor == "" {
				break
			}
		}
		require.Len(t, got, len(want))
		for id, n := range got {
			assert.True(t, want[id])
			assert.Equal(t, 1, n, "contact returned once")
		}
	})
}
