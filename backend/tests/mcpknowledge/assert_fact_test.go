//go:build integration_testdb

package mcpknowledge

import (
	"regexp"
	"strings"
	"testing"

	"personal-crm/backend/internal/mcpknowledge"
	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAssertFactPredicates observes assert_fact accepting exactly the curated
// predicates about a person that are neither judgment nor correction
// predicates, with a value of the predicate's type, and refusing anything
// else with a tool error that says what to change.
func TestAssertFactPredicates(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("an offered fact predicate", func(t *testing.T) {
		// spec: MCP-040.predicates-offered
		t.Parallel()
		c := f.seed(t)
		got := f.assertFact(t, c, `"predicate":"job_title","value":"Engineer"`)
		assert.Equal(t, repository.AssertionStatusAccepted, got.Status)
		assert.Equal(t, "Engineer", byID(t, f.facts(t, c, `"limit":25`).Items, got.ID).textValue(t))
	})

	// Each refusal names every predicate assert_fact takes, as the catalog
	// holds them: a curated predicate about a person that is neither a
	// judgment nor a correction predicate.
	curated, err := repository.NewPredicateRepository(f.h.Database().Queries).ListCurated(f.ctx)
	require.NoError(t, err)
	// requireNamesOffered requires message to name each offered predicate
	// and no other, apart from the refused one it names once.
	requireNamesOffered := func(t *testing.T, message, refused string) {
		t.Helper()
		for _, p := range curated {
			want := 0
			if p.SubjectType == repository.NodeTypePerson && !p.Judgment && !p.Correction && p.Key != "home_address" {
				want = 1
			}
			if p.Key == refused {
				want++
			}
			named := len(regexp.MustCompile(`\b`+p.Key+`\b`).FindAllString(message, -1))
			assert.Equal(t, want, named, "times %s is named in %q", p.Key, message)
		}
	}

	for _, tc := range []struct {
		name, predicate string
	}{
		{"a judgment predicate", "judgment_answer"},
		{"a correction predicate", "not_participant_in"},
		{"home_address", "home_address"},
		{"a predicate whose subject is not a person", "within"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// spec: MCP-040.predicates-offered
			t.Parallel()
			c := f.seed(t)
			before := f.count(t, c)
			message := f.refused(t, "assert_fact", factArgs(c, `"predicate":"`+tc.predicate+`","value":"x"`))
			assert.Contains(t, message, tc.predicate)
			requireNamesOffered(t, message, tc.predicate)
			assert.Equal(t, before, f.count(t, c), "nothing is asserted")
		})
	}

	for _, tc := range []struct {
		name, fields, wantMessage string
	}{
		{"text where a date belongs", `"predicate":"birthday","value":"next spring"`, "YYYY-MM-DD"},
		{"a number where text belongs", `"predicate":"job_title","value":42`, "text"},
		{"text where true or false belongs", `"predicate":"traveling","value":"yes"`, "true or false"},
		{"a value where a contact belongs", `"predicate":"knows","value":"Bob"`, "object_contact_id"},
	} {
		t.Run("a value of the wrong type: "+tc.name, func(t *testing.T) {
			// spec: MCP-040.predicates-offered
			t.Parallel()
			c := f.seed(t)
			before := f.count(t, c)
			message := f.refused(t, "assert_fact", factArgs(c, tc.fields))
			assert.Contains(t, message, tc.wantMessage)
			assert.Equal(t, before, f.count(t, c), "nothing is asserted")
		})
	}

	// The store keys an assertion by its value and an entity by its label in
	// indexes whose entries hold at most 2,704 bytes. Characters of four bytes
	// each make the longest text the check accepts the largest the store
	// receives.
	longest := strings.Repeat("𝄞", 500)
	for _, tc := range []struct {
		name, fields string
		stored       func(t *testing.T, listed listedFact) string
	}{
		{"an occurrence value", `"predicate":"occurrence","occurred_on":"2026-03-01","value":`,
			func(t *testing.T, listed listedFact) string { return listed.textValue(t) }},
		{"a label", `"predicate":"works_at","label":`,
			func(_ *testing.T, listed listedFact) string { return listed.Object.Label.Text }},
	} {
		t.Run(tc.name+" of 500 characters is stored, and of 501 refused", func(t *testing.T) {
			// spec: MCP-040.long-text-refused, MCP-007.is-error-result
			t.Parallel()
			c := f.seed(t)
			got := f.assertFact(t, c, tc.fields+jsonString(longest))
			assert.Equal(t, longest, tc.stored(t, byID(t, f.facts(t, c, `"limit":25`).Items, got.ID)), "list_facts reads back all 500 characters")
			before := f.count(t, c)
			message := f.refused(t, "assert_fact", factArgs(c, tc.fields+jsonString(longest+"x")))
			assert.Contains(t, message, "500 characters")
			assert.Contains(t, message, "note", "the refusal says where the detail goes")
			assert.Equal(t, before, f.count(t, c), "nothing is asserted")
		})
	}

	t.Run("a soft-deleted subject contact", func(t *testing.T) {
		// spec: MCP-040.predicates-offered
		t.Parallel()
		message := f.refused(t, "assert_fact", factArgs(f.deleted(t), `"predicate":"job_title","value":"Engineer"`))
		assert.Contains(t, message, "search_contacts")
	})
}

// TestAssertFactObjectContactPredicate observes assert_fact's result naming,
// for a relationship to a contact, the predicate list_facts shows it under
// for that contact, and omitting it when list_facts shows the relationship
// only for the contact it was asserted about. The other contact's list_facts
// shows the asserted assertion itself: no second one is created.
func TestAssertFactObjectContactPredicate(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	for _, tc := range []struct {
		predicate, fromObject string
	}{
		{"partner_of", "partner_of"},
		{"parent_of", "child_of"},
		{"child_of", "parent_of"},
	} {
		t.Run(tc.predicate+" shows on the other contact as "+tc.fromObject, func(t *testing.T) {
			// spec: MCP-040.object-contact-predicate
			t.Parallel()
			c, other := f.seed(t), f.seed(t)
			got := f.assertFact(t, c, `"predicate":"`+tc.predicate+`","object_contact_id":"`+other.String()+`"`)
			require.NotNil(t, got.ObjectContactPredicate)
			assert.Equal(t, tc.fromObject, *got.ObjectContactPredicate)

			fromOther := f.facts(t, other, `"limit":25`).Items
			require.Len(t, fromOther, 1, "the other contact shows the one assertion")
			assert.Equal(t, got.ID, fromOther[0].ID)
			assert.Equal(t, tc.fromObject, fromOther[0].Predicate)
			require.NotNil(t, fromOther[0].Object)
			assert.Equal(t, &c, fromOther[0].Object.ContactID)
		})
	}

	t.Run("introduced_by shows only on the contact it was asserted about", func(t *testing.T) {
		// spec: MCP-040.object-contact-predicate
		t.Parallel()
		c, introducer := f.seed(t), f.seed(t)
		got := f.assertFact(t, c, `"predicate":"introduced_by","object_contact_id":"`+introducer.String()+`"`)
		assert.Nil(t, got.ObjectContactPredicate)
		assert.Empty(t, f.facts(t, introducer, `"limit":25`).Items)
	})

	t.Run("a fact and a label edge name no other contact", func(t *testing.T) {
		// spec: MCP-040.object-contact-predicate
		t.Parallel()
		c := f.seed(t)
		assert.Nil(t, f.assertFact(t, c, `"predicate":"job_title","value":"Engineer"`).ObjectContactPredicate)
		assert.Nil(t, f.assertFact(t, c, `"predicate":"lives_in","label":"Springfield"`).ObjectContactPredicate)
	})
}

// TestAssertFactObjects observes an edge's object resolving by its kind: a
// person edge to a live contact by object_contact_id, and lives_in, works_at,
// interested_in and tagged_as to an entity found or created by the label's
// normalized name under the predicate's object subtype.
func TestAssertFactObjects(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	assertions := repository.NewAssertionRepository(f.h.Database().Queries)
	entities := repository.NewEntityRepository(f.h.Database().Queries)

	// objectOf reads the node an asserted edge points at.
	objectOf := func(t *testing.T, id uuid.UUID) uuid.UUID {
		t.Helper()
		a, err := assertions.GetAssertion(f.ctx, id)
		require.NoError(t, err)
		require.NotNil(t, a.ObjectNodeID)
		return *a.ObjectNodeID
	}

	t.Run("a person edge to a live contact", func(t *testing.T) {
		// spec: MCP-040.object-resolution
		t.Parallel()
		c, introducer := f.seed(t), f.seed(t)
		got := f.assertFact(t, c, `"predicate":"introduced_by","object_contact_id":"`+introducer.String()+`"`)
		assert.Equal(t, introducer, objectOf(t, got.ID))
		assert.Equal(t, &introducer, byID(t, f.facts(t, c, `"limit":25`).Items, got.ID).Object.ContactID)
	})

	t.Run("a person edge to a soft-deleted contact", func(t *testing.T) {
		// spec: MCP-040.object-resolution
		t.Parallel()
		c := f.seed(t)
		before := f.count(t, c)
		message := f.refused(t, "assert_fact", factArgs(c, `"predicate":"introduced_by","object_contact_id":"`+f.deleted(t).String()+`"`))
		assert.Contains(t, message, "search_contacts")
		assert.Equal(t, before, f.count(t, c), "nothing is asserted")
	})

	for _, tc := range []struct {
		predicate, subtype string
	}{
		{"lives_in", repository.EntitySubtypePlace},
		{"works_at", repository.EntitySubtypeOrganization},
		{"interested_in", repository.EntitySubtypeTopic},
		{"tagged_as", repository.EntitySubtypeTag},
	} {
		t.Run("a label for "+tc.predicate, func(t *testing.T) {
			// spec: MCP-040.object-resolution
			t.Parallel()
			c := f.seed(t)
			label := "Label " + uuid.NewString()[:8]
			got := f.assertFact(t, c, `"predicate":"`+tc.predicate+`","label":`+jsonString(label))

			entity, err := entities.FindEntityBySubtypeName(f.ctx, tc.subtype, strings.ToLower(label))
			require.NoError(t, err, "the label resolves to a %s entity by its normalized name", tc.subtype)
			assert.Equal(t, entity.NodeID, objectOf(t, got.ID))
			assert.Equal(t, label, byID(t, f.facts(t, c, `"limit":25`).Items, got.ID).Object.Label.Text)
		})
	}

	t.Run("one label asserted twice resolves to one entity", func(t *testing.T) {
		// spec: MCP-040.object-resolution
		t.Parallel()
		label := "Climber " + uuid.NewString()[:8]
		first := f.assertFact(t, f.seed(t), `"predicate":"tagged_as","label":`+jsonString(label))
		second := f.assertFact(t, f.seed(t), `"predicate":"tagged_as","label":`+jsonString("  "+strings.ToUpper(label)+" "))
		assert.Equal(t, objectOf(t, first.ID), objectOf(t, second.ID))
	})
}

// TestAssertFactProvenance observes each assertion assert_fact writes
// carrying one agent locator naming its call, at confidence 80, and landing
// accepted whatever the predicate's catalog review policy.
func TestAssertFactProvenance(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	assertions := repository.NewAssertionRepository(f.h.Database().Queries)

	// requireAgentLocator requires the assertion's one locator to name call
	// as mcp:<call id>, the call id read back through list_calls.
	requireAgentLocator := func(t *testing.T, assertionID, callID uuid.UUID) {
		t.Helper()
		provenance, err := assertions.ListProvenance(f.ctx, assertionID)
		require.NoError(t, err)
		require.Len(t, provenance, 1)
		assert.Equal(t, repository.ProducerKindAgent, provenance[0].ProducerKind)
		assert.Equal(t, repository.SourceKindAgentSession, provenance[0].SourceKind)
		assert.Equal(t, "mcp:"+callID.String(), provenance[0].SourceID)
		a, err := assertions.GetAssertion(f.ctx, assertionID)
		require.NoError(t, err)
		assert.EqualValues(t, 80, a.Confidence)
	}

	t.Run("a single call", func(t *testing.T) {
		// spec: MCP-040.agent-provenance
		t.Parallel()
		f := f.own(t)
		got := f.assertFact(t, f.seed(t), `"predicate":"job_title","value":"Engineer"`)
		call := f.lastCall(t)
		require.Equal(t, "assert_fact", call.Tool)
		requireAgentLocator(t, got.ID, call.ID)
	})

	t.Run("an operation in a batch", func(t *testing.T) {
		// spec: MCP-040.agent-provenance
		t.Parallel()
		f := f.own(t)
		c := f.seed(t)
		var out struct {
			Results []asserted `json:"results"`
		}
		f.ok(t, "batch", `{"intent":"record what Spencer learned","request_id":"`+uuid.NewString()+`","operations":[`+
			`{"tool":"assert_fact","arguments":{"contact_id":"`+c.String()+`","predicate":"how_met","value":"at a conference"}},`+
			`{"tool":"assert_fact","arguments":{"contact_id":"`+c.String()+`","predicate":"job_title","value":"Engineer"}}]}`, &out)
		require.Len(t, out.Results, 2)
		batch := f.lastCall(t)
		require.Equal(t, "batch", batch.Tool)
		require.Len(t, batch.Operations, 2)
		for i, op := range batch.Operations {
			requireAgentLocator(t, out.Results[i].ID, op.ID)
		}
	})

	curated, err := repository.NewPredicateRepository(f.h.Database().Queries).ListCurated(f.ctx)
	require.NoError(t, err)
	// landsAccepted requires the result and the stored assertion to be
	// accepted, and list_facts to list it from contact's side as the fact
	// the call stated: predicate p, with object as its other end or value
	// as its text.
	landsAccepted := func(t *testing.T, contact uuid.UUID, got asserted, p *repository.Predicate, object *uuid.UUID, value string) {
		t.Helper()
		assert.Equal(t, repository.AssertionStatusAccepted, got.Status)
		assert.Equal(t, repository.AssertionStatusAccepted, f.status(t, got.ID))
		listed := byID(t, f.facts(t, contact, `"limit":25`).Items, got.ID)
		assert.Equal(t, p.Key, listed.Predicate)
		if object == nil {
			assert.Equal(t, value, listed.textValue(t))
			return
		}
		require.NotNil(t, listed.Object)
		assert.Equal(t, object, listed.Object.ContactID)
	}
	// stated is a fact of predicate p about a new contact, as assert_fact's
	// fields: a person edge to another new contact, or a text value.
	stated := func(t *testing.T, p *repository.Predicate) (fields string, object *uuid.UUID, value string) {
		t.Helper()
		switch {
		case p.Kind == repository.PredicateKindEdge && *p.ObjectType == repository.NodeTypePerson:
			other := f.seed(t)
			return `"predicate":"` + p.Key + `","object_contact_id":"` + other.String() + `"`, &other, ""
		case p.Kind == repository.PredicateKindFact && *p.ValueType == repository.PredicateValueTypeText:
			value = "stated " + p.Key
			return `"predicate":"` + p.Key + `","value":"` + value + `"`, nil, value
		}
		t.Fatalf("no fields for %s, a %s", p.Key, p.Kind)
		return "", nil, ""
	}

	t.Run("an auto-apply predicate lands accepted", func(t *testing.T) {
		// spec: MCP-040.lands-accepted
		t.Parallel()
		c := f.seed(t)
		landsAccepted(t, c, f.assertFact(t, c, `"predicate":"preference","value":"tea"`), &repository.Predicate{Key: "preference"}, nil, "tea")
	})

	// Every predicate assert_fact offers whose catalog review policy is
	// always-confirm lands accepted, so these subtests fail if assert_fact
	// lands by the catalog's policy.
	var alwaysConfirm []repository.Predicate
	for _, p := range curated {
		if mcpknowledge.Offered(&p) && p.DefaultReviewPolicy == repository.PredicateReviewAlwaysConfirm {
			alwaysConfirm = append(alwaysConfirm, p)
		}
	}
	var keys []string
	for _, p := range alwaysConfirm {
		keys = append(keys, p.Key)
	}
	require.Subset(t, keys, []string{"partner_of", "parent_of", "child_of", "sibling_of", "health_condition"})
	for _, p := range alwaysConfirm {
		t.Run(p.Key+" lands accepted", func(t *testing.T) {
			// spec: MCP-040.lands-accepted
			t.Parallel()
			c := f.seed(t)
			fields, object, value := stated(t, &p)
			landsAccepted(t, c, f.assertFact(t, c, fields), &p, object, value)
		})
	}

	t.Run("always-confirm predicates in a batch land accepted", func(t *testing.T) {
		// spec: MCP-040.lands-accepted
		t.Parallel()
		c := f.seed(t)
		operations := make([]string, len(alwaysConfirm))
		objects := make([]*uuid.UUID, len(alwaysConfirm))
		values := make([]string, len(alwaysConfirm))
		for i := range alwaysConfirm {
			var fields string
			fields, objects[i], values[i] = stated(t, &alwaysConfirm[i])
			operations[i] = `{"tool":"assert_fact","arguments":{"contact_id":"` + c.String() + `",` + fields + `}}`
		}
		var out struct {
			Results []asserted `json:"results"`
		}
		f.ok(t, "batch", `{"intent":"record facts","request_id":"`+uuid.NewString()+`","operations":[`+strings.Join(operations, ",")+`]}`, &out)
		require.Len(t, out.Results, len(alwaysConfirm))
		for i, got := range out.Results {
			landsAccepted(t, c, got, &alwaysConfirm[i], objects[i], values[i])
		}
	})

	t.Run("an argument named force_confirm is refused by schema", func(t *testing.T) {
		// spec: MCP-040.lands-accepted
		t.Parallel()
		c := f.seed(t)
		before := f.count(t, c)
		f.malformed(t, "assert_fact", factArgs(c, `"predicate":"job_title","value":"Engineer","force_confirm":true`))
		assert.Equal(t, before, f.count(t, c), "nothing is asserted")
	})
}
