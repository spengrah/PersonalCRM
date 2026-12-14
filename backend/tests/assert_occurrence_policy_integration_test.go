//go:build integration_testdb

package tests

import (
	"testing"

	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/tests/testsupport"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAssertTx_OccurrencePolicy observes the review policy migration 110
// gives occurrence: it lands accepted from every producer kind unless the
// writer forces confirmation, and no other predicate's policy changes.
//
// TODO: cite KNW-094.auto-if-confident and KNW-094.others-unchanged here once
// KNW-094 is current; spec-coverage refuses a citation of a proposed behavior.
func TestAssertTx_OccurrencePolicy(t *testing.T) {
	testsupport.RequireDatabase(t)
	t.Parallel()
	h, ctx := newAssertHarness(t, ctx0())

	occurrence := func(subject uuid.UUID, text string, loc service.ProvenanceLocator) service.AssertRequest {
		return service.AssertRequest{
			SubjectNodeID: subject,
			PredicateKey:  "occurrence",
			ValueText:     &text,
			ValidFrom:     day(2026, 5, 2),
			Confidence:    80,
			Locators:      []service.ProvenanceLocator{loc},
		}
	}

	for _, tc := range []struct {
		name    string
		locator func(prefix string) service.ProvenanceLocator
	}{
		{"agent producer", func(prefix string) service.ProvenanceLocator { return agentLocator(prefix, "a") }},
		{"extractor producer", func(prefix string) service.ProvenanceLocator {
			return service.ProvenanceLocator{
				SourceKind:   repository.SourceKindAnarlogTranscript,
				SourceID:     prefix + "transcript",
				ProducerKind: repository.ProducerKindExtractor,
			}
		}},
		{"user producer", func(prefix string) service.ProvenanceLocator { return userLocator(prefix, "a") }},
	} {
		t.Run(tc.name+" lands accepted, beside another accepted occurrence", func(t *testing.T) {
			t.Parallel()
			gen, _ := migrationGenerator(t)
			subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
			a := h.assertTx(t, ctx, occurrence(subject, "ran a marathon", tc.locator(gen.Prefix()))).Assertion
			b := h.assertTx(t, ctx, occurrence(subject, "moved house", tc.locator(gen.Prefix()))).Assertion

			require.NotEqual(t, a.ID, b.ID, "two occurrences on one day are two assertions")
			assert.Equal(t, repository.AssertionStatusAccepted, h.row(t, ctx, a.ID).Status, "the second occurrence leaves the first accepted")
			assert.Equal(t, repository.AssertionStatusAccepted, h.row(t, ctx, b.ID).Status)
		})
	}

	t.Run("ForceConfirm lands it proposed", func(t *testing.T) {
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		req := occurrence(subject, "ran a marathon", userLocator(gen.Prefix(), "a"))
		req.ForceConfirm = true

		assert.Equal(t, repository.AssertionStatusProposed, h.assertTx(t, ctx, req).Assertion.Status)
	})

	t.Run("partner_of and health_condition still land proposed", func(t *testing.T) {
		t.Parallel()
		gen, _ := migrationGenerator(t)
		subject := h.seedPerson(t, ctx, gen.Prefix(), "subj")
		partner := h.seedPerson(t, ctx, gen.Prefix(), "partner")

		partnerOf := h.assertTx(t, ctx, edgeReq(subject, partner, "partner_of", gen.Prefix(), "a")).Assertion
		health := h.assertTx(t, ctx, textFactReq(subject, "health_condition", "asthma", gen.Prefix(), "b")).Assertion

		assert.Equal(t, repository.AssertionStatusProposed, partnerOf.Status)
		assert.Equal(t, repository.AssertionStatusProposed, health.Status)
	})
}
