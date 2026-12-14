package mcp_test

import (
	"testing"

	"personal-crm/backend/internal/mcp"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestValidateGrants observes each rule of the spec's "Valid grant sets":
// crm:write and messages:read each need crm:read, research:submit stands
// alone, and a string outside the closed set is dropped before the rules run.
// That the server logs such a string is TestStoredGrantSets' (tests/mcpserver).
//
// spec: MCP-004.write-needs-read, MCP-004.messages-needs-read, MCP-004.research-alone
func TestValidateGrants(t *testing.T) {
	t.Parallel()

	invalid := []struct {
		name   string
		stored []string
		// alone lists, for a set breaking several rules, a set breaking each
		// of those rules alone; a set it leaves nil breaks one rule.
		alone [][]string
	}{
		{"crm:write without crm:read", []string{"crm:write"}, nil},
		{"messages:read without crm:read", []string{"messages:read"}, nil},
		{"research:submit beside another permission", []string{"research:submit", "crm:read"}, nil},
		{"crm:write and messages:read without crm:read", []string{"crm:write", "messages:read"},
			[][]string{{"crm:write"}, {"messages:read"}}},
		// research:submit beside crm:write breaks research-alone, and crm:write
		// without crm:read breaks write-needs-read.
		{"research:submit beside crm:write", []string{"research:submit", "crm:write"},
			[][]string{{"research:submit", "crm:read"}, {"crm:write"}}},
		{"calls:read beside research:submit", []string{"calls:read", "research:submit"}, nil},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			check := mcp.ValidateGrants(tc.stored)
			assert.ElementsMatch(t, permissions(tc.stored), check.Permissions, "an invalid set still reports what it holds")
			assert.Empty(t, check.Unknown)
			if tc.alone == nil {
				assert.Len(t, check.Problems, 1, "problems: %v", check.Problems)
				return
			}
			var want []string
			for _, set := range tc.alone {
				problems := mcp.ValidateGrants(set).Problems
				require.Len(t, problems, 1, "set %v breaks one rule", set)
				assert.NotContains(t, want, problems[0], "each rule reports its own problem")
				want = append(want, problems[0])
			}
			assert.ElementsMatch(t, want, check.Problems)
		})
	}

	readSets := [][]string{
		{"crm:read"},
		{"crm:read", "crm:write"},
		{"crm:read", "messages:read"},
		{"crm:read", "crm:write", "messages:read"},
	}
	valid := [][]string{{}, {"calls:read"}, {"research:submit"}}
	for _, set := range readSets {
		valid = append(valid, set, append([]string{"calls:read"}, set...))
	}
	for _, stored := range valid {
		t.Run("valid", func(t *testing.T) {
			t.Parallel()
			check := mcp.ValidateGrants(stored)
			assert.Empty(t, check.Problems, "stored %v", stored)
			assert.Empty(t, check.Unknown)
			assert.ElementsMatch(t, permissions(stored), check.Permissions)
		})
	}

	t.Run("the research:submit problem beside calls:read", func(t *testing.T) {
		t.Parallel()
		check := mcp.ValidateGrants([]string{"calls:read", "research:submit"})
		assert.Equal(t, mcp.ValidateGrants([]string{"crm:read", "research:submit"}).Problems, check.Problems)
	})

	t.Run("an unknown string beside a valid set", func(t *testing.T) {
		t.Parallel()
		check := mcp.ValidateGrants([]string{"crm:read", "crm:admin", "crm:write"})
		assert.Empty(t, check.Problems)
		assert.Equal(t, []string{"crm:admin"}, check.Unknown)
		assert.ElementsMatch(t, []mcp.Permission{mcp.PermissionCRMRead, mcp.PermissionCRMWrite}, check.Permissions)
	})

	t.Run("an unknown string beside research:submit", func(t *testing.T) {
		t.Parallel()
		check := mcp.ValidateGrants([]string{"research:submit", "crm:admin"})
		assert.Empty(t, check.Problems)
		assert.Equal(t, []string{"crm:admin"}, check.Unknown)
		assert.Equal(t, []mcp.Permission{mcp.PermissionResearchSubmit}, check.Permissions)
	})

	t.Run("an unknown string never stands in for crm:read", func(t *testing.T) {
		t.Parallel()
		check := mcp.ValidateGrants([]string{"crm:write", "crm:admin"})
		assert.Len(t, check.Problems, 1)
		assert.Equal(t, []string{"crm:admin"}, check.Unknown)
		assert.Equal(t, []mcp.Permission{mcp.PermissionCRMWrite}, check.Permissions)
	})

	t.Run("the empty set", func(t *testing.T) {
		t.Parallel()
		check := mcp.ValidateGrants(nil)
		assert.Empty(t, check.Problems)
		assert.Empty(t, check.Unknown)
		assert.Empty(t, check.Permissions)
	})
}

func permissions(stored []string) []mcp.Permission {
	out := make([]mcp.Permission, 0, len(stored))
	for _, s := range stored {
		out = append(out, mcp.Permission(s))
	}
	return out
}
