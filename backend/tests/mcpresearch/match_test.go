//go:build integration_testdb

package mcpresearch

import (
	"strings"
	"testing"

	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// externalIdentities are the external_identity rows linked to the contact.
func (f *fixture) externalIdentities(t *testing.T, contact uuid.UUID) []repository.ExternalIdentity {
	t.Helper()
	rows, err := repository.NewIdentityRepository(f.h.Database().Queries).ListForContact(f.ctx, contact)
	require.NoError(t, err)
	return rows
}

// TestMatching observes the person a submission is about resolved only by
// its identifiers and an equal normalized name: identifiers pointing at one
// live contact of that name match it, any other pointing is ambiguous and
// drops the submission, a name alone never attaches research, and nothing
// pointing and no equal name creates a contact. The note shows where the
// research went.
func TestMatching(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	note := `,"note":"Found on a conference speaker page."`

	// attached requires the submission's note on the contact.
	attached := func(t *testing.T, contact uuid.UUID) {
		t.Helper()
		notes := f.notes(t, contact)
		require.Len(t, notes, 1)
		assert.Equal(t, "Found on a conference speaker page.", notes[0].Body)
	}

	t.Run("one contact with an equal name matches", func(t *testing.T) {
		// spec: MCP-023.one-contact-equal-name-matches, MCP-023.no-external-identity
		t.Parallel()
		g := f.own(t)
		name, email := newName(), newEmail()
		contact := g.seed(t, name, method(repository.ContactMethodEmail, email))
		submitted := "  " + strings.ToUpper(strings.ReplaceAll(name, " ", " - ")) + " "
		assert.JSONEq(t, receivedResult, g.submit(t, args(uuid.NewString(), personWithEmail(submitted, email)+note)))
		assert.Equal(t, []uuid.UUID{contact}, g.holders(t, repository.ContactMethodEmail, email), "no second contact holds the email")
		attached(t, contact)
		assert.Empty(t, g.externalIdentities(t, contact))
	})

	t.Run("identifiers of two types pointing at one contact match it", func(t *testing.T) {
		// spec: MCP-023.one-contact-equal-name-matches
		t.Parallel()
		g := f.own(t)
		name, email, phone := newName(), newEmail(), "+1"+newPhone()
		contact := g.seed(t, name, method(repository.ContactMethodEmail, email), method(repository.ContactMethodTelegram, "h"+uuid.NewString()[:10]),
			method(repository.ContactMethodPhone, phone))
		members := `"person":{"name":` + jsonString(name) + `,"emails":[` + jsonString(email) + `],"phones":[` + jsonString(phone) + `]}` + note
		assert.JSONEq(t, receivedResult, g.submit(t, args(uuid.NewString(), members)))
		attached(t, contact)
	})

	// Each ambiguous case stores the contacts that make the person
	// ambiguous and returns the submission's name and identifiers and the
	// contacts it stored.
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, g *fixture) (string, []identifier, []uuid.UUID)
	}{
		{"one contact with a different name", func(t *testing.T, g *fixture) (string, []identifier, []uuid.UUID) {
			email := identifier{repository.ContactMethodEmail, newEmail()}
			c := g.seed(t, newName(), method(email.kind, email.value))
			return newName(), []identifier{email}, []uuid.UUID{c}
		}},
		{"a nickname of a stored name", func(t *testing.T, g *fixture) (string, []identifier, []uuid.UUID) {
			email, surname := identifier{repository.ContactMethodEmail, newEmail()}, "Ellery"+strings.ToUpper(uuid.NewString()[:6])
			c := g.seed(t, "Robert "+surname, method(email.kind, email.value))
			return "Bob " + surname, []identifier{email}, []uuid.UUID{c}
		}},
		{"two contacts", func(t *testing.T, g *fixture) (string, []identifier, []uuid.UUID) {
			name := newName()
			email, phone := identifier{repository.ContactMethodEmail, newEmail()}, identifier{repository.ContactMethodPhone, "+1" + newPhone()}
			a := g.seed(t, name, method(email.kind, email.value))
			b := g.seed(t, name, method(phone.kind, phone.value))
			return name, []identifier{email, phone}, []uuid.UUID{a, b}
		}},
		{"no contact but a live contact of the same name", func(t *testing.T, g *fixture) (string, []identifier, []uuid.UUID) {
			name := newName()
			c := g.seed(t, name, method(repository.ContactMethodEmail, newEmail()))
			return strings.ToLower(name), []identifier{{repository.ContactMethodEmail, newEmail()}}, []uuid.UUID{c}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// spec: MCP-023.name-conflict-ambiguous, MCP-023.two-contacts-ambiguous, MCP-023.name-alone-ambiguous, MCP-023.no-fuzzy-choice
			t.Parallel()
			g := f.own(t)
			name, ids, seeded := tc.setup(t, g)
			before := g.state(t, name, ids, seeded)
			assert.JSONEq(t, droppedResult, g.submit(t, args(uuid.NewString(), personOf(name, ids...)+note)))
			assert.Equal(t, before, g.state(t, name, ids, seeded), "the research is attached to no contact")
		})
	}

	t.Run("no contact and no equal name creates one", func(t *testing.T) {
		// spec: MCP-023.nothing-matches-creates, MCP-023.no-external-identity
		t.Parallel()
		g := f.own(t)
		name, email, handle := newName(), newEmail(), "h"+uuid.NewString()[:10]
		members := `"person":{"name":` + jsonString(name) + `,"emails":[` + jsonString(email) + `],"handles":[{"type":"telegram","value":"@` + handle + `"}]}` + note
		assert.JSONEq(t, receivedResult, g.submit(t, args(uuid.NewString(), members)))
		holders := g.holders(t, repository.ContactMethodEmail, email)
		require.Len(t, holders, 1, "one contact holds the email")
		assert.Equal(t, holders, g.holders(t, repository.ContactMethodTelegram, handle), "the same contact holds the handle")
		contact, err := g.h.ContactService().GetContact(g.ctx, holders[0])
		require.NoError(t, err)
		assert.Equal(t, name, contact.FullName)
		attached(t, holders[0])
		assert.Empty(t, g.externalIdentities(t, holders[0]))
	})

	t.Run("a soft-deleted contact holding the identifier", func(t *testing.T) {
		// spec: MCP-023.nothing-matches-creates
		t.Parallel()
		g := f.own(t)
		name, email := newName(), newEmail()
		deleted := g.seed(t, name, method(repository.ContactMethodEmail, email))
		require.NoError(t, g.h.ContactService().DeleteContact(g.ctx, deleted))
		assert.JSONEq(t, receivedResult, g.submit(t, args(uuid.NewString(), personWithEmail(name, email)+note)))
		holders := g.holders(t, repository.ContactMethodEmail, email)
		require.Len(t, holders, 1, "a new live contact holds the email")
		assert.NotEqual(t, deleted, holders[0])
		attached(t, holders[0])
		assert.Empty(t, g.notes(t, deleted))
	})
}
