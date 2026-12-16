//go:build integration_testdb

package mcpresearch

import (
	"testing"
	"time"

	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withPredicate returns the assertions of the predicate.
func withPredicate(as []repository.Assertion, predicate string) []repository.Assertion {
	var out []repository.Assertion
	for _, a := range as {
		if a.PredicateKey == predicate {
			out = append(out, a)
		}
	}
	return out
}

// TestApplying observes a matched contact gaining only the identifiers it
// lacked, each fact asserted with NoDisplace, and the note inserted naming
// the call, all committed with the call's record; and a failure after the
// methods were added applying nothing.
func TestApplying(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// The injected failure: inserting a note with this body raises, after the
	// submission resolved its contact and added its methods.
	const failingNote = "this note fails to insert"
	_, err := f.h.Database().Pool.Exec(f.ctx, `
CREATE FUNCTION research_test_fail_note() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.body = '`+failingNote+`' THEN RAISE EXCEPTION 'injected note failure'; END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER research_test_fail_note BEFORE INSERT ON note FOR EACH ROW EXECUTE FUNCTION research_test_fail_note();`)
	require.NoError(t, err)

	t.Run("a match with one new identifier", func(t *testing.T) {
		// spec: MCP-024.methods-added, MCP-024.note-inserted
		t.Parallel()
		g := f.own(t)
		name, email, phone := newName(), newEmail(), "+1"+newPhone()
		contact := g.seed(t, name, primary(repository.ContactMethodEmail, email))
		before := g.methods(t, contact)
		members := `"person":{"name":` + jsonString(name) + `,"emails":[` + jsonString(email) + `],"phones":[` + jsonString(phone) + `]},"note":"Listed on the team page."`
		assert.JSONEq(t, receivedResult, g.submit(t, args(uuid.NewString(), members)))

		after := g.methods(t, contact)
		require.Len(t, after, len(before)+1)
		for _, m := range before {
			assert.Contains(t, after, m, "an existing method is unchanged, its primary flag included")
		}
		for _, m := range after {
			if m.Type == string(repository.ContactMethodPhone) {
				assert.False(t, m.IsPrimary, "the added method is not primary")
			}
		}
		assert.Equal(t, []uuid.UUID{contact}, g.holders(t, repository.ContactMethodPhone, phone))

		call := g.lastCall(t)
		assert.Equal(t, "ok", call.Outcome)
		notes := g.notes(t, contact)
		require.Len(t, notes, 1)
		assert.Equal(t, note{Body: "Listed on the team page.", Category: "note", SourceRef: "mcp:" + call.ID.String()}, notes[0])
	})

	t.Run("a fact that would supersede an accepted value", func(t *testing.T) {
		// spec: MCP-024.facts-no-displace
		t.Parallel()
		g := f.own(t)
		name, email := newName(), newEmail()
		contact := g.seed(t, name, method(repository.ContactMethodEmail, email))
		current := "Engineer"
		stored, err := g.assert.Assert(g.ctx, service.AssertRequest{
			SubjectNodeID: contact, PredicateKey: "job_title", ValueText: &current, Confidence: 90,
			Locators: []service.ProvenanceLocator{{SourceKind: repository.SourceKindUser, SourceID: "user:" + uuid.NewString(), ProducerKind: repository.ProducerKindUser}},
		})
		require.NoError(t, err)
		require.Equal(t, repository.AssertionStatusAccepted, stored.Status)

		members := personWithEmail(name, email) + `,"facts":[{"predicate":"job_title","value":"Engineering Manager"}]`
		assert.JSONEq(t, receivedResult, g.submit(t, args(uuid.NewString(), members)))

		jobs := withPredicate(g.assertions(t, contact), "job_title")
		require.Len(t, jobs, 2)
		for _, a := range jobs {
			if a.ID == stored.ID {
				assert.Equal(t, repository.AssertionStatusAccepted, a.Status, "the accepted value stays")
				assert.Nil(t, a.SupersededBy)
				continue
			}
			assert.Equal(t, "Engineering Manager", *a.ValueText)
			assert.Equal(t, repository.AssertionStatusProposed, a.Status, "the research value waits for review")
		}
	})

	t.Run("a label fact", func(t *testing.T) {
		// spec: MCP-024.facts-no-displace
		t.Parallel()
		g := f.own(t)
		name, email := newName(), newEmail()
		contact := g.seed(t, name, method(repository.ContactMethodEmail, email))
		members := personWithEmail(name, email) + `,"facts":[{"predicate":"works_at","label":"Harbor Labs"}]`
		assert.JSONEq(t, receivedResult, g.submit(t, args(uuid.NewString(), members)))
		works := withPredicate(g.assertions(t, contact), "works_at")
		require.Len(t, works, 1)
		assert.Equal(t, repository.AssertionStatusAccepted, works[0].Status, "nothing is displaced, so it lands as the catalog decides")
		require.NotNil(t, works[0].ObjectNodeID)
	})

	t.Run("an always-confirm fact", func(t *testing.T) {
		// spec: MCP-024.facts-catalog-landing
		t.Parallel()
		g := f.own(t)
		p, err := repository.NewPredicateRepository(g.h.Database().Queries).GetPredicate(g.ctx, "health_condition")
		require.NoError(t, err)
		require.Equal(t, repository.PredicateReviewAlwaysConfirm, p.DefaultReviewPolicy)
		name, email := newName(), newEmail()
		contact := g.seed(t, name, method(repository.ContactMethodEmail, email))
		members := personWithEmail(name, email) + `,"facts":[{"predicate":"health_condition","value":"asthma"}]`
		assert.JSONEq(t, receivedResult, g.submit(t, args(uuid.NewString(), members)))
		conditions := withPredicate(g.assertions(t, contact), "health_condition")
		require.Len(t, conditions, 1)
		assert.Equal(t, repository.AssertionStatusProposed, conditions[0].Status, "a research fact lands as the catalog decides, unlike assert_fact's")
	})

	t.Run("an occurrence", func(t *testing.T) {
		// spec: MCP-024.facts-no-displace
		t.Parallel()
		g := f.own(t)
		name, email := newName(), newEmail()
		contact := g.seed(t, name, method(repository.ContactMethodEmail, email))
		members := personWithEmail(name, email) + `,"facts":[{"predicate":"occurrence","value":"Spoke at a meetup","occurred_on":"2026-03-02"}]`
		assert.JSONEq(t, receivedResult, g.submit(t, args(uuid.NewString(), members)))
		occurrences := withPredicate(g.assertions(t, contact), "occurrence")
		require.Len(t, occurrences, 1)
		assert.Equal(t, repository.AssertionStatusAccepted, occurrences[0].Status)
		require.NotNil(t, occurrences[0].ValidFrom)
		assert.Equal(t, time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC), occurrences[0].ValidFrom.UTC())
	})

	t.Run("a failure after the methods were added", func(t *testing.T) {
		// spec: MCP-024.one-transaction
		t.Parallel()
		g := f.own(t)
		name, email, phone := newName(), newEmail(), "+1"+newPhone()
		contact := g.seed(t, name, method(repository.ContactMethodEmail, email))
		before := g.methods(t, contact)
		requestID := uuid.NewString()
		members := `"person":{"name":` + jsonString(name) + `,"emails":[` + jsonString(email) + `],"phones":[` + jsonString(phone) + `]},` +
			`"facts":[{"predicate":"job_title","value":"Engineer"}],"note":"` + failingNote + `"`
		text, isError := call(t, g.researcher, "submit_research", args(requestID, members))
		require.True(t, isError, text)
		assert.Equal(t, "tool_error", g.lastCall(t).Outcome)

		assert.Equal(t, before, g.methods(t, contact), "the added method rolled back")
		assert.Empty(t, g.holders(t, repository.ContactMethodPhone, phone))
		assert.Empty(t, withPredicate(g.assertions(t, contact), "job_title"), "the fact rolled back")
		assert.Empty(t, g.notes(t, contact))

		// The failed call claimed nothing: the corrected retry runs.
		corrected := `"person":{"name":` + jsonString(name) + `,"emails":[` + jsonString(email) + `],"phones":[` + jsonString(phone) + `]},"note":"Listed on the team page."`
		assert.JSONEq(t, receivedResult, g.submit(t, args(requestID, corrected)))
		assert.Equal(t, []uuid.UUID{contact}, g.holders(t, repository.ContactMethodPhone, phone))
	})
}
