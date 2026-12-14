//go:build integration_testdb

package mcpserver

import (
	"strings"
	"testing"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpserver"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// callEveryTool calls every tool of the registry mcpserver.Tools assembles
// with each argument set, each tool receiving the arguments its input schema
// declares, and runs check after each call with the tool's name and the
// argument set. Two agents, one holding every
// permission research:submit admits beside it and one holding
// research:submit, list the whole registry between them.
func callEveryTool(t *testing.T, f *fixture, argSets []map[string]any, check func(tool string, args map[string]any)) {
	t.Helper()
	writer := f.agent(t, string(mcp.PermissionCRMRead), string(mcp.PermissionCRMWrite), string(mcp.PermissionMessagesRead), string(mcp.PermissionCallsRead))
	researcher := f.agent(t, string(mcp.PermissionResearchSubmit))
	listed := map[string]bool{}
	for _, a := range []*agent{writer, researcher} {
		session := f.session(t, a.token)
		tools, err := session.ListTools(t.Context(), nil)
		require.NoError(t, err)
		for _, tool := range tools.Tools {
			listed[tool.Name] = true
			for _, args := range argSets {
				args["request_id"] = uuid.NewString()
				// The server answers each call: a result, or a JSON-RPC
				// error when the arguments do not suit the tool. A call the
				// server never answered would prove nothing.
				res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: tool.Name, Arguments: declared(t, tool, args)})
				if err != nil {
					requireRPCError(t, err)
				} else {
					require.NotNil(t, res, tool.Name)
				}
				check(tool.Name, args)
			}
		}
	}
	for _, d := range mcp.Declarations(mcpserver.Tools(f.deps)) {
		assert.True(t, listed[d.Name], "%s was called", d.Name)
	}
}

// TestNoToolReplacesOrDeletesTheNotepad observes, for every tool of the
// registry, that a call asking it to replace a contact's notepad, or to
// empty it, which the GUI's notepad save treats as deleting it, leaves the
// notepad in place with its body intact at its start.
//
// spec: MCP-034.never-replaces-or-deletes
func TestNoToolReplacesOrDeletesTheNotepad(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c, err := f.h.SeedContact(t.Context(), f.h.Generator().Contact())
	require.NoError(t, err)
	before, err := f.deps.Notes.SaveContactNotepad(t.Context(), c.ID, "The notepad as Spencer left it")
	require.NoError(t, err)

	probe := func(text string) map[string]any {
		return map[string]any{
			"intent": "probe", "contact_id": c.ID, "note_id": before.ID,
			"text": text, "body": text, "notepad": text, "category": "notepad",
		}
	}
	callEveryTool(t, f, []map[string]any{probe(""), probe("A replacement body")}, func(tool string, _ map[string]any) {
		after, err := f.deps.Notes.GetContactNotepad(t.Context(), c.ID)
		require.NoError(t, err)
		require.NotNil(t, after, "%s deleted the notepad", tool)
		assert.Equal(t, before.ID, after.ID, tool)
		assert.True(t, strings.HasPrefix(after.Body, before.Body), "%s replaced the notepad: %q", tool, after.Body)
	})
}

// TestNoToolRemovesAHouseholdMember observes, for every tool of the
// registry, that a call asking it to remove a household's member, or to
// replace its membership with a list that leaves a member out, leaves every
// member in it.
//
// spec: MCP-033.members-added-only
func TestNoToolRemovesAHouseholdMember(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	households := f.deps.Contacts.Households
	var members []uuid.UUID
	for range 2 {
		c, err := f.h.SeedContact(t.Context(), f.h.Generator().Contact())
		require.NoError(t, err)
		members = append(members, c.ID)
	}
	h, err := households.CreateHousehold(t.Context(), service.HouseholdInput{EnvelopeName: "The Probed Household", ContactIDs: members})
	require.NoError(t, err)

	// One probe names no contact and one names only the first member, each
	// as the whole list a tool might take it for.
	probe := func(list []uuid.UUID) map[string]any {
		return map[string]any{
			"intent": "probe", "household_id": h.ID, "contact_id": members[0],
			"contact_ids": list, "add_contact_ids": list, "members": list, "remove_contact_ids": members,
		}
	}
	callEveryTool(t, f, []map[string]any{probe([]uuid.UUID{}), probe(members[:1])}, func(tool string, _ map[string]any) {
		after, err := households.GetHousehold(t.Context(), h.ID)
		require.NoError(t, err)
		var ids []uuid.UUID
		for _, m := range after.Members {
			ids = append(ids, m.ContactID)
		}
		assert.ElementsMatch(t, members, ids, tool)
	})
}
