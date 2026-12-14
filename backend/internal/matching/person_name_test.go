package matching

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestNormalizePersonName observes names that differ only in Unicode form,
// case, diacritics, punctuation or spacing normalizing to one form, and a
// name made only of punctuation and spaces normalizing to empty.
func TestNormalizePersonName(t *testing.T) {
	// spec: MCP-023.names-normalized
	t.Parallel()
	for _, tc := range []struct {
		name, a, b, want string
	}{
		{"accented and unaccented spellings", "José Ñúñez", "Jose Nunez", "jose nunez"},
		{"full-width characters", "Ｊｏｈｎ　Ｓｍｉｔｈ", "John Smith", "john smith"},
		{"an apostrophe and a hyphen", "Siobhán O'Brien-Kelly", "siobhan o brien kelly", "siobhan o brien kelly"},
		{"case folding beyond lowercase", "STRAẞE", "strasse", "strasse"},
		{"spacing", "  Ada \t Lovelace ", "Ada Lovelace", "ada lovelace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, NormalizePersonName(tc.a))
			assert.Equal(t, tc.want, NormalizePersonName(tc.b))
		})
	}

	t.Run("punctuation only", func(t *testing.T) {
		// spec: MCP-022.empty-normalized
		t.Parallel()
		assert.Empty(t, NormalizePersonName(" .-'!? "))
	})
}
