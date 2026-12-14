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
// error and recorded malformed, and no contact has the submitted name or
// holds a usable submitted identifier.
func TestShapeRefusals(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	twentyOne := make([]string, 21)
	for i := range twentyOne {
		twentyOne[i] = `{"predicate":"job_title","value":"Engineer"}`
	}

	// shape is one refused submission: its members, the name it gives when
	// that name has letters or digits, and its usable identifiers.
	type shape struct {
		members string
		name    string
		ids     []identifier
	}
	withFacts := func(facts string) func() shape {
		return func() shape {
			name, email := newName(), identifier{repository.ContactMethodEmail, newEmail()}
			return shape{personOf(name, email) + `,"facts":[` + facts + `]`, name, []identifier{email}}
		}
	}
	withIdentifier := func(id identifier) func() shape {
		return func() shape {
			name := newName()
			return shape{personOf(name, id), name, nil}
		}
	}

	for _, tc := range []struct {
		name  string
		shape func() shape
	}{
		{"no name", func() shape {
			email := identifier{repository.ContactMethodEmail, newEmail()}
			return shape{`"person":{"emails":[` + jsonString(email.value) + `]}`, "", []identifier{email}}
		}},
		{"a punctuation-only name", func() shape {
			email := identifier{repository.ContactMethodEmail, newEmail()}
			return shape{personOf(" .-'! ", email), "", []identifier{email}}
		}},
		{"no identifier", func() shape {
			name := newName()
			return shape{`"person":{"name":` + jsonString(name) + `}`, name, nil}
		}},
		{"an email that normalizes to empty", withIdentifier(identifier{repository.ContactMethodEmail, "   "})},
		{"an email of a tab", withIdentifier(identifier{repository.ContactMethodEmail, "\t"})},
		{"an email of a non-breaking space", withIdentifier(identifier{repository.ContactMethodEmail, "\u00a0"})},
		{"a handle with a space after its @", func() shape {
			name, handle := newName(), "h"+uuid.NewString()[:10]
			return shape{personOf(name, identifier{repository.ContactMethodTelegram, "@ " + handle}), name,
				[]identifier{{repository.ContactMethodTelegram, handle}}}
		}},
		{"21 facts", withFacts(strings.Join(twentyOne, ","))},
		{"a fact with a validity range", withFacts(`{"predicate":"job_title","value":"Engineer","valid_from":"2020-01-01"}`)},
		{"a person-edge predicate", withFacts(`{"predicate":"partner_of","value":"Sam"}`)},
		{"a tagged_as label", withFacts(`{"predicate":"tagged_as","label":"climber"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// spec: MCP-022.name-and-identifier, MCP-022.empty-normalized, MCP-022.fact-cap, MCP-022.no-crm-references
			t.Parallel()
			g := f.own(t)
			sh := tc.shape()
			g.rejected(t, "submit_research", args(uuid.NewString(), sh.members))
			assert.Equal(t, "malformed", g.lastCall(t).Outcome)
			if sh.name != "" {
				assert.Zero(t, g.namesakes(t, sh.name), "no contact has the submitted name")
			}
			for _, id := range sh.ids {
				assert.Empty(t, g.holders(t, id.kind, id.value), "no contact holds the %s identifier", id.kind)
			}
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
		assert.Equal(t, "malformed", g.lastCall(t).Outcome)
		assert.Empty(t, g.holders(t, repository.ContactMethodEmail, valid), "the valid operation did not run")
	})

	// The store cannot hold a text value or a label much longer than the 500
	// characters the shared fact check accepts.
	tooLong := jsonString(strings.Repeat("x", 501))
	for _, tc := range []struct {
		name, fact string
	}{
		{"an occurrence value of 501 characters", `{"predicate":"occurrence","occurred_on":"2026-03-01","value":` + tooLong + `}`},
		{"a works_at label of 501 characters", `{"predicate":"works_at","label":` + tooLong + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// spec: MCP-022.long-fact-text-refused
			t.Parallel()
			g := f.own(t)
			sh := withFacts(tc.fact)()
			message := g.rejected(t, "submit_research", args(uuid.NewString(), sh.members))
			assert.Contains(t, message, "500 characters")
			assert.Contains(t, message, "note", "the refusal says where the detail goes")
			assert.Equal(t, "malformed", g.lastCall(t).Outcome)
			assert.Zero(t, g.namesakes(t, sh.name), "no contact has the submitted name")
		})
	}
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
