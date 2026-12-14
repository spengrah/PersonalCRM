package mcpcontacts

import (
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"personal-crm/backend/internal/api/handlers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFullNameBoundMatchesREST holds validateFullName's bound, the one CON-002
// rule the tools restate, equal to the REST contact requests' validate tags:
// required, at least 1 and at most MaxFullName characters.
func TestFullNameBoundMatchesREST(t *testing.T) {
	t.Parallel()
	for _, wire := range []reflect.Type{reflect.TypeFor[handlers.CreateContactRequest](), reflect.TypeFor[handlers.UpdateContactRequest]()} {
		t.Run(wire.Name(), func(t *testing.T) {
			t.Parallel()
			field, ok := wire.FieldByName("FullName")
			require.True(t, ok)
			rules := strings.Split(field.Tag.Get("validate"), ",")
			assert.True(t, slices.Contains(rules, "required"), "full_name is required")
			assert.True(t, slices.Contains(rules, "min=1"), "full_name holds at least one character")
			assert.True(t, slices.Contains(rules, "max="+strconv.Itoa(MaxFullName)), "full_name holds at most MaxFullName characters")
		})
	}
}
