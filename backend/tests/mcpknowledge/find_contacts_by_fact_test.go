//go:build integration_testdb

package mcpknowledge

import (
	"encoding/json"
	"slices"
	"testing"

	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic/factory"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type matchedContact struct {
	ContactID uuid.UUID `json:"contact_id"`
	FullName  struct {
		Text      string `json:"text"`
		Truncated bool   `json:"truncated"`
	} `json:"full_name"`
	PrimaryMethod *struct {
		ID    uuid.UUID `json:"id"`
		Type  string    `json:"type"`
		Value struct {
			Text      string `json:"text"`
			Truncated bool   `json:"truncated"`
		} `json:"value"`
		IsPrimary bool `json:"is_primary"`
	} `json:"primary_method"`
	Location *struct {
		Text      string `json:"text"`
		Truncated bool   `json:"truncated"`
	} `json:"location"`
	Matches []struct {
		Predicate   string          `json:"predicate"`
		Value       json.RawMessage `json:"value"`
		ObjectLabel *struct {
			Text      string `json:"text"`
			Truncated bool   `json:"truncated"`
		} `json:"object_label"`
		ObjectContactID *uuid.UUID `json:"object_contact_id"`
		ValidFrom       *string    `json:"valid_from"`
		ValidTo         *string    `json:"valid_to"`
	} `json:"matches"`
}

type findByFactPage struct {
	Items      []matchedContact `json:"items"`
	NextCursor string           `json:"next_cursor"`
}

func (f *fixture) findByFact(t *testing.T, extra string) findByFactPage {
	t.Helper()
	args := `{"intent":"find people by fact"`
	if extra != "" {
		args += "," + extra
	}
	var page findByFactPage
	f.ok(t, "find_contacts_by_fact", args+"}", &page)
	return page
}

func matchedIDs(items []matchedContact) []uuid.UUID {
	out := make([]uuid.UUID, len(items))
	for i, item := range items {
		out[i] = item.ContactID
	}
	return out
}

// TestFindContactsByFact observes find_contacts_by_fact searching current
// accepted facts and entity/person edges across live contacts, with and
// without predicate filtering, grouping multiple matches per contact,
// escaping LIKE metacharacters, excluding non-current/deleted data and
// provenance quotes, and refusing invalid inputs.
func TestFindContactsByFact(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("entity edges and text facts with and without predicate", func(t *testing.T) {
		// spec: MCP-057.matches-current-accepted, MCP-031
		t.Parallel()
		token := "tok" + uuid.NewString()[:8]

		// Seed a contact with a primary email so primary_method is observable.
		f.generating.Lock()
		spec := f.h.Generator().Contact(factory.WithEmail())
		f.generating.Unlock()
		c1, err := f.h.SeedContact(f.ctx, spec)
		require.NoError(t, err)
		c2 := f.seed(t)
		c3 := f.seed(t)

		f.assertFact(t, c1.ID, `"predicate":"works_at","label":"`+token+` Labs"`)
		f.assertFact(t, c1.ID, `"predicate":"lives_in","label":"`+token+`ville"`)
		f.assertFact(t, c2, `"predicate":"interested_in","label":"`+token+` climbing"`)
		f.assertFact(t, c2, `"predicate":"tagged_as","label":"`+token+`-vip"`)
		// Text facts from different producers (user, extractor, agent) all match (MCP-031).
		f.direct(t, text(c3, "job_title", "Lead "+token+" Architect", userLocator()))
		f.direct(t, text(c3, "preference", "prefers "+token+" tea", extractorLocator("hidden quote "+token)))

		// Without predicate: all three contacts match, case-insensitively.
		all := f.findByFact(t, `"query":"`+token+`","limit":25`)
		require.Empty(t, all.NextCursor)
		assert.ElementsMatch(t, []uuid.UUID{c1.ID, c2, c3}, matchedIDs(all.Items))

		// Verify c1 carries primary_method and both matches grouped under one contact.
		var gotC1 *matchedContact
		for i := range all.Items {
			if all.Items[i].ContactID == c1.ID {
				gotC1 = &all.Items[i]
				break
			}
		}
		require.NotNil(t, gotC1)
		assert.Equal(t, c1.FullName, gotC1.FullName.Text)
		require.NotNil(t, gotC1.PrimaryMethod)
		assert.True(t, gotC1.PrimaryMethod.IsPrimary)
		assert.Len(t, gotC1.Matches, 2)

		// Narrow by predicate: works_at hits only c1.
		byWorks := f.findByFact(t, `"predicate":"works_at","query":"`+token+`","limit":25`)
		assert.Equal(t, []uuid.UUID{c1.ID}, matchedIDs(byWorks.Items))
		require.Len(t, byWorks.Items[0].Matches, 1)
		assert.Equal(t, "works_at", byWorks.Items[0].Matches[0].Predicate)
		require.NotNil(t, byWorks.Items[0].Matches[0].ObjectLabel)
		assert.Equal(t, token+" Labs", byWorks.Items[0].Matches[0].ObjectLabel.Text)

		// Narrow by predicate: interested_in and tagged_as hit only c2.
		byInterest := f.findByFact(t, `"predicate":"interested_in","query":"`+token+`","limit":25`)
		assert.Equal(t, []uuid.UUID{c2}, matchedIDs(byInterest.Items))
		byTag := f.findByFact(t, `"predicate":"tagged_as","query":"`+token+`","limit":25`)
		assert.Equal(t, []uuid.UUID{c2}, matchedIDs(byTag.Items))

		// Narrow by predicate: job_title hits only c3.
		byTitle := f.findByFact(t, `"predicate":"job_title","query":"`+token+`","limit":25`)
		assert.Equal(t, []uuid.UUID{c3}, matchedIDs(byTitle.Items))
	})

	t.Run("person edges match from both canonical and inverse sides", func(t *testing.T) {
		// spec: MCP-057.matches-current-accepted
		t.Parallel()
		f.generating.Lock()
		parentSpec := f.h.Generator().Contact()
		f.generating.Unlock()
		parentSpec.FullName = "ParentEdge" + uuid.NewString()[:8]
		parent, err := f.h.SeedContact(f.ctx, parentSpec)
		require.NoError(t, err)
		child := f.seed(t)

		f.assertFact(t, parent.ID, `"predicate":"parent_of","object_contact_id":"`+child.String()+`"`)

		// Searching child_of by parent's name finds child.
		res := f.findByFact(t, `"predicate":"child_of","query":"`+parent.FullName+`","limit":25`)
		assert.Equal(t, []uuid.UUID{child}, matchedIDs(res.Items))
		require.Len(t, res.Items[0].Matches, 1)
		assert.Equal(t, "child_of", res.Items[0].Matches[0].Predicate)
		require.NotNil(t, res.Items[0].Matches[0].ObjectContactID)
		assert.Equal(t, parent.ID, *res.Items[0].Matches[0].ObjectContactID)
		require.NotNil(t, res.Items[0].Matches[0].ObjectLabel)
		assert.Equal(t, parent.FullName, res.Items[0].Matches[0].ObjectLabel.Text)

		// Symmetric edge (knows) matches from both subject and object sides.
		f.generating.Lock()
		symSpecA := f.h.Generator().Contact()
		symSpecB := f.h.Generator().Contact()
		f.generating.Unlock()
		symSpecA.FullName = "SymA" + uuid.NewString()[:8]
		symSpecB.FullName = "SymB" + uuid.NewString()[:8]
		symA, err := f.h.SeedContact(f.ctx, symSpecA)
		require.NoError(t, err)
		symB, err := f.h.SeedContact(f.ctx, symSpecB)
		require.NoError(t, err)

		f.assertFact(t, symA.ID, `"predicate":"knows","object_contact_id":"`+symB.ID.String()+`"`)

		fromObject := f.findByFact(t, `"predicate":"knows","query":"`+symA.FullName+`","limit":25`)
		assert.Equal(t, []uuid.UUID{symB.ID}, matchedIDs(fromObject.Items))
		require.Len(t, fromObject.Items[0].Matches, 1)
		assert.Equal(t, "knows", fromObject.Items[0].Matches[0].Predicate)
		require.NotNil(t, fromObject.Items[0].Matches[0].ObjectContactID)
		assert.Equal(t, symA.ID, *fromObject.Items[0].Matches[0].ObjectContactID)

		fromSubject := f.findByFact(t, `"predicate":"knows","query":"`+symB.FullName+`","limit":25`)
		assert.Equal(t, []uuid.UUID{symA.ID}, matchedIDs(fromSubject.Items))
	})

	t.Run("boolean predicates match true and false case-insensitively without substring false positives", func(t *testing.T) {
		// spec: MCP-057.matches-current-accepted
		t.Parallel()
		seeking := f.seed(t)
		notSeeking := f.seed(t)
		f.assertFact(t, seeking, `"predicate":"job_seeking","value":true`)
		f.assertFact(t, notSeeking, `"predicate":"job_seeking","value":false`)

		yes := f.findByFact(t, `"predicate":"job_seeking","query":"TRUE","limit":25`)
		assert.Contains(t, matchedIDs(yes.Items), seeking)
		assert.NotContains(t, matchedIDs(yes.Items), notSeeking)
		for _, item := range yes.Items {
			if item.ContactID == seeking {
				require.Len(t, item.Matches, 1)
				assert.JSONEq(t, `true`, string(item.Matches[0].Value))
			}
		}

		no := f.findByFact(t, `"predicate":"job_seeking","query":"false","limit":25`)
		assert.Contains(t, matchedIDs(no.Items), notSeeking)
		assert.NotContains(t, matchedIDs(no.Items), seeking)

		// Partial substring "al" must not spuriously match boolean false.
		partial := f.findByFact(t, `"predicate":"job_seeking","query":"al","limit":25`)
		assert.NotContains(t, matchedIDs(partial.Items), notSeeking)
	})

	t.Run("LIKE metacharacters are escaped", func(t *testing.T) {
		// spec: MCP-057.matches-current-accepted
		t.Parallel()
		prefix := "lk" + uuid.NewString()[:8]
		literal := f.seed(t)
		decoy := f.seed(t)
		f.assertFact(t, literal, `"predicate":"preference","value":"`+prefix+`_50% match"`)
		f.assertFact(t, decoy, `"predicate":"preference","value":"`+prefix+`X500 match"`)

		res := f.findByFact(t, `"predicate":"preference","query":"`+prefix+`_50%","limit":25`)
		assert.Equal(t, []uuid.UUID{literal}, matchedIDs(res.Items))
	})

	t.Run("excludes proposed, superseded, expired assertions, deleted contacts, and quotes", func(t *testing.T) {
		// spec: MCP-057.excludes-non-current-and-deleted, MCP-020.no-quotes
		t.Parallel()
		token := "ex" + uuid.NewString()[:8]
		quote := "secret-quote-" + uuid.NewString()

		live := f.seed(t)
		f.direct(t, text(live, "preference", "likes "+token, extractorLocator(quote)))

		// Proposed assertion: must not appear.
		proposedContact := f.seed(t)
		f.propose(t, text(proposedContact, "preference", "proposed "+token, userLocator()))

		// Superseded assertion: old value must not appear.
		supersededContact := f.seed(t)
		f.assertFact(t, supersededContact, `"predicate":"job_title","value":"Old `+token+`"`)
		f.assertFact(t, supersededContact, `"predicate":"job_title","value":"New Role"`)

		// Expired assertion (valid_to in the past): must not appear.
		expiredContact := f.seed(t)
		f.assertFact(t, expiredContact, `"predicate":"job_title","value":"Past `+token+`","valid_from":"2020-01-01","valid_to":"2020-06-01"`)

		// Future assertion (valid_from in the future): must not appear.
		futureContact := f.seed(t)
		f.assertFact(t, futureContact, `"predicate":"job_title","value":"Future `+token+`","valid_from":"2099-01-01"`)

		// Retracted assertion: must not appear.
		retractedContact := f.seed(t)
		retracted := f.assertFact(t, retractedContact, `"predicate":"job_title","value":"Retracted `+token+`"`)
		_, err := f.assert.Retract(f.ctx, retracted.ID, service.RetractRequest{})
		require.NoError(t, err)

		// Deleted entity node: must not appear (KNW-019).
		deletedEntityContact := f.seed(t)
		deletedEntityEdge := f.assertFact(t, deletedEntityContact, `"predicate":"works_at","label":"DeletedOrg `+token+`"`)
		edgeRow, err := repository.NewAssertionRepository(f.h.Database().Queries).GetAssertion(f.ctx, deletedEntityEdge.ID)
		require.NoError(t, err)
		require.NotNil(t, edgeRow.ObjectNodeID)
		require.NoError(t, repository.NewNodeRepository(f.h.Database().Queries).SoftDeleteNode(f.ctx, *edgeRow.ObjectNodeID))

		// Soft-deleted contact: must not appear.
		deletedContact := f.seed(t)
		f.assertFact(t, deletedContact, `"predicate":"works_at","label":"`+token+` Inc"`)
		require.NoError(t, f.h.ContactService().DeleteContact(f.ctx, deletedContact))

		raw, isErr := f.call(t, "find_contacts_by_fact", `{"intent":"find people","query":"`+token+`","limit":25}`)
		require.False(t, isErr, raw)
		assert.NotContains(t, raw, quote, "provenance quote must never be returned")

		var page findByFactPage
		require.NoError(t, json.Unmarshal([]byte(raw), &page))
		assert.Equal(t, []uuid.UUID{live}, matchedIDs(page.Items))
	})

	t.Run("pagination groups multiple matches per contact without duplicates", func(t *testing.T) {
		// spec: MCP-057.grouped-no-duplicates, MCP-008
		t.Parallel()
		token := "pg" + uuid.NewString()[:8]
		var contacts []uuid.UUID
		for _, name := range []string{"Alpha " + token, "Beta " + token, "Gamma " + token, "Delta " + token} {
			f.generating.Lock()
			spec := f.h.Generator().Contact()
			f.generating.Unlock()
			spec.FullName = name
			c, err := f.h.SeedContact(f.ctx, spec)
			require.NoError(t, err)
			contacts = append(contacts, c.ID)
			// Each contact has TWO matching facts so grouping is proven across pages.
			f.assertFact(t, c.ID, `"predicate":"works_at","label":"`+token+` Corp"`)
			f.assertFact(t, c.ID, `"predicate":"interested_in","label":"`+token+` Jazz"`)
		}

		all := f.findByFact(t, `"query":"`+token+`","limit":25`)
		require.Empty(t, all.NextCursor)
		require.Len(t, all.Items, 4)
		for _, item := range all.Items {
			assert.Len(t, item.Matches, 2)
		}

		var paged []uuid.UUID
		cursor := ""
		for {
			extra := `"query":"` + token + `","limit":2`
			if cursor != "" {
				extra += `,"cursor":"` + cursor + `"`
			}
			p := f.findByFact(t, extra)
			assert.LessOrEqual(t, len(p.Items), 2)
			paged = append(paged, matchedIDs(p.Items)...)
			if cursor = p.NextCursor; cursor == "" {
				break
			}
		}
		assert.Equal(t, matchedIDs(all.Items), paged, "every contact appears once in deterministic order")
		assert.ElementsMatch(t, contacts, paged)
		// Verify no duplicates.
		dedup := slices.Clone(paged)
		slices.SortFunc(dedup, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
		assert.Equal(t, len(paged), len(slices.Compact(dedup)))
	})

	t.Run("refuses blank query, disallowed predicates, and bad cursor", func(t *testing.T) {
		// spec: MCP-057.refuses-invalid-inputs
		t.Parallel()
		msg := f.refused(t, "find_contacts_by_fact", `{"intent":"find","query":"   "}`)
		assert.Contains(t, msg, "query")

		for _, bad := range []string{"home_address", "no_such_predicate", "judgment_answer", "not_participant_in"} {
			msg := f.refused(t, "find_contacts_by_fact", `{"intent":"find","predicate":"`+bad+`","query":"acme"}`)
			assert.Contains(t, msg, bad)
		}

		msg = f.refused(t, "find_contacts_by_fact", `{"intent":"find","query":"acme","cursor":"not-a-cursor"}`)
		assert.Contains(t, msg, "cursor")
	})
}
