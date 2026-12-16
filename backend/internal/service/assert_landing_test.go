package service

import (
	"testing"

	"personal-crm/backend/internal/repository"

	"github.com/stretchr/testify/assert"
)

// TestLandsAccepted covers how a write's landing follows the predicate's
// review policy and the request: a writer that reviews proposals lands an
// always-confirm predicate accepted, ForceConfirm still lands it proposed,
// and a judgment predicate lands by its catalog row alone.
//
// spec: KNW-096.auto-lands-accepted, KNW-096.always-confirm-lands-proposed, KNW-096.reviewing-writer-lands-accepted, KNW-096.force-confirm-proposed, KNW-096.judgment-by-catalog
func TestLandsAccepted(t *testing.T) {
	t.Parallel()
	threshold := int16(50)
	predicate := func(policy string, judgment bool, threshold *int16) *repository.Predicate {
		return &repository.Predicate{DefaultReviewPolicy: policy, Judgment: judgment, JudgmentConfidenceThreshold: threshold}
	}
	auto, confirm := repository.PredicateReviewAutoIfConfident, repository.PredicateReviewAlwaysConfirm

	tests := []struct {
		name      string
		predicate *repository.Predicate
		req       AssertRequest
		want      bool
	}{
		{"auto-if-confident", predicate(auto, false, nil), AssertRequest{}, true},
		{"always-confirm", predicate(confirm, false, nil), AssertRequest{}, false},
		{"always-confirm from a writer that reviews proposals", predicate(confirm, false, nil), AssertRequest{WriterReviews: true}, true},
		{"auto-if-confident forced to confirm", predicate(auto, false, nil), AssertRequest{ForceConfirm: true}, false},
		{"always-confirm forced to confirm by a writer that reviews proposals", predicate(confirm, false, nil), AssertRequest{WriterReviews: true, ForceConfirm: true}, false},
		{"an always-confirm judgment from a writer that reviews proposals", predicate(confirm, true, nil), AssertRequest{WriterReviews: true}, false},
		{"a judgment below its threshold from a writer that reviews proposals", predicate(auto, true, &threshold), AssertRequest{WriterReviews: true, Confidence: threshold - 1}, false},
		{"a judgment at its threshold", predicate(auto, true, &threshold), AssertRequest{Confidence: threshold}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, landsAccepted(tc.predicate, &tc.req))
		})
	}
}
