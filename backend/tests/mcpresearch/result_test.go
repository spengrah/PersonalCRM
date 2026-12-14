//go:build integration_testdb

package mcpresearch

import (
	"testing"

	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReceivedIsUniform observes one submission, with one request id,
// answered byte for byte the same against databases that differ only in
// whether the person exists, in the person's stored methods, and in a
// proposal pending on the person; the replay of each answers the same bytes
// again. What each database changed privately is asserted beside it.
func TestReceivedIsUniform(t *testing.T) {
	// spec: MCP-025.received-uniform, MCP-025.both-results-replay-verbatim
	t.Parallel()
	name, first, second, requestID := newName(), newEmail(), newEmail(), uuid.NewString()
	submission := args(requestID, `"person":{"name":`+jsonString(name)+`,"emails":[`+jsonString(first)+`,`+jsonString(second)+`]},`+
		`"facts":[{"predicate":"job_title","value":"Engineer"}],"note":"Speaker bio."`)

	worlds := []struct {
		name string
		// setup stores the world's person, if any, and returns it.
		setup func(t *testing.T, f *fixture) uuid.UUID
		// private checks what the submission changed in the world.
		private func(t *testing.T, f *fixture, seeded uuid.UUID)
	}{
		{"person absent", func(*testing.T, *fixture) uuid.UUID { return uuid.Nil },
			func(t *testing.T, f *fixture, _ uuid.UUID) {
				created := f.holders(t, repository.ContactMethodEmail, first)
				require.Len(t, created, 1, "a contact is created")
				assert.Equal(t, created, f.holders(t, repository.ContactMethodEmail, second))
			}},
		{"person present", func(t *testing.T, f *fixture) uuid.UUID {
			return f.seed(t, name, method(repository.ContactMethodEmail, first))
		}, func(t *testing.T, f *fixture, seeded uuid.UUID) {
			assert.Equal(t, []uuid.UUID{seeded}, f.holders(t, repository.ContactMethodEmail, second), "the missing email is added")
		}},
		{"person present with every identifier already stored", func(t *testing.T, f *fixture) uuid.UUID {
			return f.seed(t, name, method(repository.ContactMethodEmail, first), method(repository.ContactMethodEmail, second))
		}, func(t *testing.T, f *fixture, seeded uuid.UUID) {
			assert.Len(t, f.methods(t, seeded), 2, "no method is added")
		}},
		{"a pending proposal on the person", func(t *testing.T, f *fixture) uuid.UUID {
			c := f.seed(t, name, method(repository.ContactMethodEmail, first), method(repository.ContactMethodEmail, second))
			value := "Designer"
			p, err := f.assert.Assert(f.ctx, service.AssertRequest{
				SubjectNodeID: c, PredicateKey: "job_title", ValueText: &value, Confidence: 70, ForceConfirm: true,
				Locators: []service.ProvenanceLocator{{SourceKind: repository.SourceKindUser, SourceID: "user:" + uuid.NewString(), ProducerKind: repository.ProducerKindUser}},
			})
			require.NoError(t, err)
			require.Equal(t, repository.AssertionStatusProposed, p.Status)
			return c
		}, func(t *testing.T, f *fixture, seeded uuid.UUID) {
			assert.Len(t, withPredicate(f.assertions(t, seeded), "job_title"), 2, "the research fact is stored beside the proposal")
		}},
	}

	answers := map[string][]string{}
	for _, w := range worlds {
		t.Run(w.name, func(t *testing.T) {
			f := newFixture(t)
			seeded := w.setup(t, f)
			answers[w.name] = []string{f.submit(t, submission), f.submit(t, submission)}
			assert.Equal(t, "replayed", f.lastCall(t).Outcome)
			w.private(t, f, seeded)
		})
	}
	require.Len(t, answers, len(worlds))
	for world, got := range answers {
		assert.Equal(t, []string{receivedResult, receivedResult}, got, "%s: the answer and its replay are received, byte for byte", world)
	}
}

// TestDropped observes each ambiguity answered with exactly the dropped
// result as an ok call that changes nothing and keeps the submission whole in
// its call row, and a retry replaying dropped after Spencer merges the two
// contacts behind it.
func TestDropped(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	for _, tc := range []struct {
		name string
		// setup stores the contacts that make the person ambiguous and
		// returns the submission's person member.
		setup func(t *testing.T, g *fixture) string
	}{
		{"one contact with a different name", func(t *testing.T, g *fixture) string {
			email := newEmail()
			g.seed(t, newName(), method(repository.ContactMethodEmail, email))
			return personWithEmail(newName(), email)
		}},
		{"two contacts", func(t *testing.T, g *fixture) string {
			name, email, phone := newName(), newEmail(), "+1"+newPhone()
			g.seed(t, name, method(repository.ContactMethodEmail, email))
			g.seed(t, name, method(repository.ContactMethodPhone, phone))
			return `"person":{"name":` + jsonString(name) + `,"emails":[` + jsonString(email) + `],"phones":[` + jsonString(phone) + `]}`
		}},
		{"no contact but a live contact of the same name", func(t *testing.T, g *fixture) string {
			name := newName()
			g.seed(t, name, method(repository.ContactMethodEmail, newEmail()))
			return personWithEmail(name, newEmail())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// spec: MCP-025.dropped-ambiguous, MCP-025.dropped-applies-nothing
			t.Parallel()
			g := f.own(t)
			person := tc.setup(t, g)
			submission := args(uuid.NewString(), person+`,"facts":[{"predicate":"job_title","value":"Engineer"}],"note":"Speaker bio."`)
			assert.Equal(t, droppedResult, g.submit(t, submission))

			got := g.lastCall(t)
			assert.Equal(t, "ok", got.Outcome)
			assert.JSONEq(t, submission, string(got.Arguments), "the call row keeps the submission whole")
			assert.JSONEq(t, droppedResult, string(got.Result))
		})
	}

	t.Run("a retry after Spencer merges the two contacts behind a dropped", func(t *testing.T) {
		// spec: MCP-025.both-results-replay-verbatim
		t.Parallel()
		g := f.own(t)
		name, email, phone := newName(), newEmail(), "+1"+newPhone()
		winner := g.seed(t, name, method(repository.ContactMethodEmail, email))
		loser := g.seed(t, name, method(repository.ContactMethodPhone, phone))
		person := `"person":{"name":` + jsonString(name) + `,"emails":[` + jsonString(email) + `],"phones":[` + jsonString(phone) + `]}`
		submission := args(uuid.NewString(), person)
		require.Equal(t, droppedResult, g.submit(t, submission))

		require.NoError(t, g.h.MergeSeededContacts(g.ctx, winner, loser))
		require.Equal(t, []uuid.UUID{winner}, g.holders(t, repository.ContactMethodPhone, phone), "the merge leaves one contact behind the identifiers")

		assert.Equal(t, droppedResult, g.submit(t, submission), "the retry replays dropped")
		assert.Equal(t, "replayed", g.lastCall(t).Outcome)
		assert.Equal(t, receivedResult, g.submit(t, args(uuid.NewString(), person)), "a new request id resolves against the merged contact")
	})
}
