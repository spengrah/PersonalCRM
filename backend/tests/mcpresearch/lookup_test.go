//go:build integration_testdb

package mcpresearch

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"personal-crm/backend/internal/mcpresearch"
	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newPhone is a ten-digit US phone number no other test's contact has, as
// digits.
func newPhone() string {
	return fmt.Sprintf("%d%09d", 2+rand.IntN(8), rand.IntN(1_000_000_000))
}

// lookup runs mcpresearch.Lookup in a transaction of its own, rolled back,
// and returns the ids of the contacts it found.
func (f *fixture) lookup(t *testing.T, kind repository.ContactMethodType, value string) []uuid.UUID {
	t.Helper()
	tx, err := f.h.Database().Pool.Begin(f.ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(f.ctx) }()
	found, err := mcpresearch.Lookup(f.ctx, tx, repository.NewIdentityRepository(f.h.Database().Queries), kind, value)
	require.NoError(t, err)
	ids := make([]uuid.UUID, 0, len(found))
	for id := range found {
		ids = append(ids, id)
	}
	return ids
}

// TestLookupTable observes each identifier type looked up among the method
// types the lookup table names for it, with the identifier normalized as the
// database trigger normalizes a stored method.
func TestLookupTable(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("a phone found among whatsapp and signal methods", func(t *testing.T) {
		// spec: MCP-023.lookup-types, MCP-023.identifiers-normalized
		t.Parallel()
		for _, stored := range []repository.ContactMethodType{repository.ContactMethodPhone, repository.ContactMethodWhatsApp, repository.ContactMethodSignal} {
			digits := newPhone()
			contact := f.seed(t, newName(), method(stored, "+1 "+digits))
			formatted := fmt.Sprintf("(%s) %s-%s", digits[:3], digits[3:6], digits[6:])
			assert.Equal(t, []uuid.UUID{contact}, f.lookup(t, repository.ContactMethodPhone, formatted), "a phone among %s methods", stored)
		}
	})

	t.Run("an email not found among phone methods", func(t *testing.T) {
		// spec: MCP-023.lookup-types
		t.Parallel()
		value := "+1" + newPhone()
		f.seed(t, newName(), method(repository.ContactMethodPhone, value))
		require.NotEmpty(t, f.lookup(t, repository.ContactMethodPhone, value), "the phone lookup finds the stored phone")
		assert.Empty(t, f.lookup(t, repository.ContactMethodEmail, value))
	})

	t.Run("an email found among email methods, case and spaces aside", func(t *testing.T) {
		// spec: MCP-023.lookup-types, MCP-023.identifiers-normalized
		t.Parallel()
		email := newEmail()
		contact := f.seed(t, newName(), method(repository.ContactMethodEmail, email))
		assert.Equal(t, []uuid.UUID{contact}, f.lookup(t, repository.ContactMethodEmail, " "+strings.ToUpper(email)+" "))
	})

	handles := []repository.ContactMethodType{
		repository.ContactMethodTelegram, repository.ContactMethodWhatsApp, repository.ContactMethodSignal,
		repository.ContactMethodTwitter, repository.ContactMethodDiscord, repository.ContactMethodGChat,
	}
	for _, kind := range handles {
		t.Run("each handle type: "+string(kind), func(t *testing.T) {
			// spec: MCP-023.lookup-types, MCP-023.identifiers-normalized
			t.Parallel()
			stored, given := "h"+uuid.NewString()[:12], ""
			switch kind {
			case repository.ContactMethodWhatsApp, repository.ContactMethodSignal:
				digits := newPhone()
				stored, given = "+1"+digits, digits
			case repository.ContactMethodGChat:
				stored = stored + "@chat.example"
				given = strings.ToUpper(stored)
			default:
				given = "@@" + strings.ToUpper(stored)
			}
			contact := f.seed(t, newName(), method(kind, stored))
			assert.Equal(t, []uuid.UUID{contact}, f.lookup(t, kind, given), "found among %s methods", kind)
			for _, other := range handles {
				if other != kind {
					assert.Empty(t, f.lookup(t, other, given), "not found by a %s lookup", other)
				}
			}
		})
	}
}
