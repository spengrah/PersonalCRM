//go:build integration_testdb

package mcpserver

import (
	"bytes"
	"testing"

	"personal-crm/backend/internal/logger"
	"personal-crm/backend/internal/mcp"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStoredGrantSets observes that an agent whose stored grant set is
// invalid lists and can call only send_feedback, and that a stored string
// outside the permission set is ignored while the remaining set applies, and
// that the server logs each.
//
//nolint:paralleltest // captures the process-wide logger with logger.SetOutput
func TestStoredGrantSets(t *testing.T) {
	f := newFixture(t)

	// listed connects as a and returns the tools it lists and what the
	// server logged while it connected and listed.
	listed := func(t *testing.T, a *agent) ([]string, string) {
		t.Helper()
		var buf bytes.Buffer
		restore := logger.SetOutput(&buf)
		defer restore()
		names := toolNames(t, f.session(t, a.token))
		return names, buf.String()
	}

	// Each case's probe is a schema-valid call of a tool that a permission
	// the stored set names would admit if the server honored the set.
	for _, tc := range []struct {
		name        string
		stored      []string
		probe, args string
	}{
		{
			"a stored crm:write without crm:read", []string{"crm:write"},
			"create_contact", `{"intent":"add","request_id":"w","full_name":"Someone New"}`,
		},
		{
			"a stored research:submit beside crm:read", []string{"research:submit", "crm:read"},
			"get_contact", `{"intent":"read","contact_id":"` + uuid.NewString() + `"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// spec: MCP-004.invalid-stored-set-grants-nothing
			a := f.agent(t, tc.stored...)
			names, logged := listed(t, a)
			assert.Equal(t, []string{"send_feedback"}, names)
			assert.Contains(t, logged, a.id.String())
			problems := mcp.ValidateGrants(tc.stored).Problems
			require.NotEmpty(t, problems)
			for _, why := range problems {
				assert.Contains(t, logged, why)
			}

			session := f.session(t, a.token)
			res, err := callTool(t, session, "send_feedback", `{"intent":"report","request_id":"f","text":"no tool fits"}`)
			require.NoError(t, err)
			assert.False(t, res.IsError)
			_, err = callTool(t, session, tc.probe, tc.args)
			requireRPCError(t, err)
			rows := f.calls(t, a)
			require.NotEmpty(t, rows)
			assert.Equal(t, tc.probe, rows[0].Tool)
			assert.Equal(t, "denied", rows[0].Outcome)
		})
	}

	t.Run("a stored unknown string beside crm:read", func(t *testing.T) {
		// spec: MCP-004.unknown-string-ignored
		a := f.agent(t, "crm:read", "crm:admin")
		names, logged := listed(t, a)
		readOnly, _ := listed(t, f.agent(t, "crm:read"))
		assert.ElementsMatch(t, readOnly, names, "the agent lists what an agent holding crm:read alone lists")
		assert.Contains(t, logged, a.id.String())
		assert.Contains(t, logged, "crm:admin")

		res, err := callTool(t, f.session(t, a.token), "search_contacts", `{"intent":"find","query":"anyone"}`)
		require.NoError(t, err)
		assert.False(t, res.IsError, resultText(t, res))
	})
}
