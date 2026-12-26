//go:build integration_testdb

package mcpserver

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpserver"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// validSets are the valid grant sets of MCP-004: the empty set, calls:read
// alone, research:submit alone, and crm:read alone, with crm:write, with
// messages:read and with both, each of those four also with calls:read.
var validSets = []struct {
	name string
	set  []mcp.Permission
}{
	{"the empty set", nil},
	{"calls:read alone", []mcp.Permission{mcp.PermissionCallsRead}},
	{"research:submit alone", []mcp.Permission{mcp.PermissionResearchSubmit}},
	{"crm:read alone", []mcp.Permission{mcp.PermissionCRMRead}},
	{"crm:read with crm:write", []mcp.Permission{mcp.PermissionCRMRead, mcp.PermissionCRMWrite}},
	{"crm:read with messages:read", []mcp.Permission{mcp.PermissionCRMRead, mcp.PermissionMessagesRead}},
	{"crm:read with crm:write and messages:read", []mcp.Permission{mcp.PermissionCRMRead, mcp.PermissionCRMWrite, mcp.PermissionMessagesRead}},
	{"crm:read with calls:read", []mcp.Permission{mcp.PermissionCRMRead, mcp.PermissionCallsRead}},
	{"crm:read with crm:write and calls:read", []mcp.Permission{mcp.PermissionCRMRead, mcp.PermissionCRMWrite, mcp.PermissionCallsRead}},
	{"crm:read with messages:read and calls:read", []mcp.Permission{mcp.PermissionCRMRead, mcp.PermissionMessagesRead, mcp.PermissionCallsRead}},
	{"crm:read with crm:write, messages:read and calls:read", []mcp.Permission{mcp.PermissionCRMRead, mcp.PermissionCRMWrite, mcp.PermissionMessagesRead, mcp.PermissionCallsRead}},
}

// admits is the access table's rule (models, section 1.1): an AnyAgent tool
// admits every set, and any other tool admits a set holding any one of its
// declared permissions.
func admits(d mcp.Declaration, set []mcp.Permission) bool {
	return d.AnyAgent || slices.ContainsFunc(d.Permissions, func(p mcp.Permission) bool { return slices.Contains(set, p) })
}

// toolPolicy is the design's policy table for the registered tools, stated
// here rather than read from the tools' declarations: the permissions any one
// of which lists each tool, and none for send_feedback, which every agent
// lists. batch is listed with the permission of any tool a batch may hold
// (ruling R12): crm:write while only crm:write tools are batchable, and
// research:submit beside it once submit_research is registered.
var toolPolicy = map[string][]mcp.Permission{
	"search_contacts":          {mcp.PermissionCRMRead},
	"get_contact":              {mcp.PermissionCRMRead},
	"list_contacts":            {mcp.PermissionCRMRead},
	"list_birthdays":           {mcp.PermissionCRMRead},
	"create_contact":           {mcp.PermissionCRMWrite},
	"update_contact":           {mcp.PermissionCRMWrite},
	"skip_cycle":               {mcp.PermissionCRMWrite},
	"undo_skip":                {mcp.PermissionCRMWrite},
	"add_contact_method":       {mcp.PermissionCRMWrite},
	"update_contact_method":    {mcp.PermissionCRMWrite},
	"batch":                    {mcp.PermissionCRMWrite, mcp.PermissionResearchSubmit},
	"list_calls":               {mcp.PermissionCRMRead, mcp.PermissionCallsRead},
	"get_call":                 {mcp.PermissionCRMRead, mcp.PermissionCallsRead},
	"list_import_candidates":   {mcp.PermissionCRMRead},
	"send_feedback":            nil,
	"list_facts":               {mcp.PermissionCRMRead},
	"find_contacts_by_fact":    {mcp.PermissionCRMRead},
	"list_proposals":           {mcp.PermissionCRMWrite},
	"assert_fact":              {mcp.PermissionCRMWrite},
	"review_proposal":          {mcp.PermissionCRMWrite},
	"submit_research":          {mcp.PermissionResearchSubmit},
	"list_notes":               {mcp.PermissionCRMRead},
	"get_note":                 {mcp.PermissionCRMRead},
	"list_interactions":        {mcp.PermissionCRMRead},
	"list_recent_interactions": {mcp.PermissionCRMRead},
	"get_holiday_cards":        {mcp.PermissionCRMRead},
	"list_holiday_cards":       {mcp.PermissionCRMRead},
	"export_holiday_cards":     {mcp.PermissionCRMRead},
	"search_households":        {mcp.PermissionCRMRead},
	"add_note":                 {mcp.PermissionCRMWrite},
	"append_to_notepad":        {mcp.PermissionCRMWrite},
	"log_interaction":          {mcp.PermissionCRMWrite},
	"set_mailing_address":      {mcp.PermissionCRMWrite},
	"create_household":         {mcp.PermissionCRMWrite},
	"update_household":         {mcp.PermissionCRMWrite},
	"set_holiday_card":         {mcp.PermissionCRMWrite},
	"mark_all_cards_sent":      {mcp.PermissionCRMWrite},
	"revert_call":              {mcp.PermissionCRMWrite},
}

// TestAccessOverTheRegistry observes, for every valid grant set and every
// tool of the registry mcpserver.Tools assembles, batch included, that an
// agent holding the set lists the tool and can call it exactly when the
// tool's declared policy admits the set, a forbidden call answering as a
// nonexistent tool does; and that toolPolicy states every registered tool and
// the tools are listed as it states.
//
// spec: MCP-005
func TestAccessOverTheRegistry(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	declarations := mcp.Declarations(mcpserver.Tools(f.deps))
	registered := make([]string, 0, len(declarations))
	for _, d := range declarations {
		registered = append(registered, d.Name)
	}
	policyNames := make([]string, 0, len(toolPolicy))
	for name := range toolPolicy {
		policyNames = append(policyNames, name)
	}
	require.ElementsMatch(t, policyNames, registered, "toolPolicy states every tool the registry assembles, and no other")

	var mu sync.Mutex
	observed := map[string]map[bool]bool{}
	observe := func(tool string, admitted bool) {
		mu.Lock()
		defer mu.Unlock()
		if observed[tool] == nil {
			observed[tool] = map[bool]bool{}
		}
		observed[tool][admitted] = true
	}

	t.Run("sets", func(t *testing.T) {
		for _, vs := range validSets {
			t.Run(vs.name, func(t *testing.T) {
				t.Parallel()
				grants := make([]string, 0, len(vs.set))
				for _, p := range vs.set {
					grants = append(grants, string(p))
				}
				a := f.agent(t, grants...)
				session := f.session(t, a.token)
				listed := toolNames(t, session)

				var want []string
				for _, d := range declarations {
					if admits(d, vs.set) {
						want = append(want, d.Name)
					}
				}
				assert.ElementsMatch(t, want, listed, "tools/list derives from the declarations")

				var stated []string
				for name, ps := range toolPolicy {
					if ps == nil || slices.ContainsFunc(ps, func(p mcp.Permission) bool { return slices.Contains(vs.set, p) }) {
						stated = append(stated, name)
					}
				}
				assert.ElementsMatch(t, stated, listed, "every listed tool as toolPolicy states it, against arc section 4's table")

				_, err := callTool(t, session, "no_such_tool", `{"intent":"probe"}`)
				unknown := rpcError(t, err)
				for _, d := range declarations {
					admitted := admits(d, vs.set)
					observe(d.Name, admitted)
					_, err := callTool(t, session, d.Name, `{"intent":"probe"}`)
					if admitted {
						// The call passed the permission check: any JSON-RPC
						// error it got is not the nonexistent tool's.
						var message string
						if err != nil {
							message = rpcError(t, err).Message
						}
						assert.NotEqual(t, strings.ReplaceAll(unknown.Message, "no_such_tool", d.Name), message, d.Name)
						continue
					}
					forbidden := rpcError(t, err)
					assert.Equal(t, unknown.Code, forbidden.Code, d.Name)
					assert.Equal(t, strings.ReplaceAll(unknown.Message, "no_such_tool", d.Name), forbidden.Message, d.Name)
				}

				// One row per call: the nonexistent tool's and each
				// forbidden tool's denied, every admitted tool's not.
				outcomes := map[string]string{}
				for _, row := range f.calls(t, a) {
					outcomes[row.Tool] = row.Outcome
				}
				assert.Equal(t, "denied", outcomes["no_such_tool"])
				for _, d := range declarations {
					require.Contains(t, outcomes, d.Name)
					assert.Equal(t, !admits(d, vs.set), outcomes[d.Name] == "denied", d.Name)
				}
			})
		}
	})

	for _, d := range declarations {
		if d.AnyAgent {
			assert.Equal(t, map[bool]bool{true: true}, observed[d.Name], "%s admits every set", d.Name)
			continue
		}
		assert.Equal(t, map[bool]bool{true: true, false: true}, observed[d.Name], "%s's policy is observed admitting and refusing", d.Name)
	}
}
