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

// TestShapeRefusals observes a submission refused as malformed for its shape
// before any lookup: the call is answered with a JSON-RPC invalid-params
// error and recorded malformed, and nothing it names is stored.
func TestShapeRefusals(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	twentyOne := make([]string, 21)
	for i := range twentyOne {
		twentyOne[i] = `{"predicate":"job_title","value":"Engineer"}`
	}

	for _, tc := range []struct {
		name string
		// members are the submission's members, given its email.
		members func(email string) string
		want    string
	}{
		{"no name", func(email string) string {
			return `"person":{"emails":[` + jsonString(email) + `]}`
		}, "name"},
		{"a punctuation-only name", func(email string) string {
			return personWithEmail(" .-'! ", email)
		}, "person.name"},
		{"no identifier", func(string) string {
			return `"person":{"name":` + jsonString(newName()) + `}`
		}, "identifier"},
		{"an email that normalizes to empty", func(string) string {
			return `"person":{"name":` + jsonString(newName()) + `,"emails":["   "]}`
		}, "empty once normalized"},
		{"21 facts", func(email string) string {
			return personWithEmail(newName(), email) + `,"facts":[` + strings.Join(twentyOne, ",") + `]`
		}, "at most 20"},
		{"a fact with a validity range", func(email string) string {
			return personWithEmail(newName(), email) + `,"facts":[{"predicate":"job_title","value":"Engineer","valid_from":"2020-01-01"}]`
		}, "valid_from"},
		{"a person-edge predicate", func(email string) string {
			return personWithEmail(newName(), email) + `,"facts":[{"predicate":"partner_of","value":"Sam"}]`
		}, "facts[0]: partner_of is a relationship"},
		{"a tagged_as label", func(email string) string {
			return personWithEmail(newName(), email) + `,"facts":[{"predicate":"tagged_as","label":"climber"}]`
		}, "facts[0]: label is for lives_in, works_at and interested_in only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// spec: MCP-022.name-and-identifier, MCP-022.empty-normalized, MCP-022.fact-cap, MCP-022.no-crm-references
			t.Parallel()
			g := f.own(t)
			email := newEmail()
			message := g.rejected(t, "submit_research", args(uuid.NewString(), tc.members(email)))
			assert.Contains(t, message, tc.want)
			assert.Equal(t, "malformed", g.lastCall(t).Outcome)
			assert.Empty(t, g.holders(t, repository.ContactMethodEmail, email), "no contact holds the email")
		})
	}

	t.Run("a batch operation whose submission holds a tagged_as label", func(t *testing.T) {
		// spec: MCP-022.no-crm-references, MCP-035.checked-before-running
		t.Parallel()
		g := f.own(t)
		valid, invalid := newEmail(), newEmail()
		operations := `"operations":[` +
			`{"tool":"submit_research","arguments":{` + personWithEmail(newName(), valid) + `}},` +
			`{"tool":"submit_research","arguments":{` + personWithEmail(newName(), invalid) + `,"facts":[{"predicate":"tagged_as","label":"climber"}]}}]`
		message := g.rejected(t, "batch", args(uuid.NewString(), operations))
		assert.Contains(t, message, "operations[1]")
		assert.Contains(t, message, "label is for lives_in, works_at and interested_in only")
		assert.Equal(t, "malformed", g.lastCall(t).Outcome)
		assert.Empty(t, g.holders(t, repository.ContactMethodEmail, valid), "the valid operation did not run")
	})
}

// TestShapeRefusalIgnoresTheCRM observes one malformed submission refused
// identically against two databases, one of which holds the person it names
// with its name and email.
func TestShapeRefusalIgnoresTheCRM(t *testing.T) {
	// spec: MCP-022.shape-only
	t.Parallel()
	name, email, requestID := newName(), newEmail(), uuid.NewString()
	submission := args(requestID, personWithEmail(name, email)+`,"facts":[{"predicate":"tagged_as","label":"climber"}]`)

	messages := map[bool]string{}
	for _, present := range []bool{false, true} {
		t.Run(map[bool]string{false: "person absent", true: "person present"}[present], func(t *testing.T) {
			f := newFixture(t)
			if present {
				f.seed(t, name, method(repository.ContactMethodEmail, email))
			}
			messages[present] = f.rejected(t, "submit_research", submission)
			assert.Equal(t, "malformed", f.lastCall(t).Outcome)
		})
	}
	require.Len(t, messages, 2)
	assert.Equal(t, messages[false], messages[true])
}
