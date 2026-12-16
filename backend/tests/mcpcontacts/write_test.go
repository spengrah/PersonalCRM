//go:build integration_testdb

package mcpcontacts

import (
	"slices"
	"strings"
	"testing"
	"time"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic/factory"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createdContact is create_contact's and update_contact's result as the
// agent receives it.
type createdContact struct {
	ID       uuid.UUID   `json:"id"`
	FullName string      `json:"full_name"`
	Cadence  *string     `json:"cadence"`
	Methods  []gotMethod `json:"methods"`
}

// methodResult is add_contact_method's and update_contact_method's result.
type methodResult struct {
	Outcome string    `json:"outcome"`
	Method  gotMethod `json:"method"`
}

// methodsOf returns a contact's stored methods as the agent sees them.
func (f *fixture) methodsOf(t *testing.T, id uuid.UUID) []gotMethod {
	t.Helper()
	var out []gotMethod
	for _, m := range f.stored(t, id).Methods {
		out = append(out, gotMethod{ID: m.ID, Type: m.Type, Value: m.Value, IsPrimary: m.IsPrimary})
	}
	return out
}

// TestCreateContact observes create_contact creating a contact under
// CON-002's rules.
func TestCreateContact(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("create with methods", func(t *testing.T) {
		// spec: MCP-014.create-rules
		var got createdContact
		f.OK(t, "create_contact", `{"intent":"met at a dinner","request_id":"`+requestID()+`","full_name":"Ada Example",`+
			`"methods":[{"type":"email","value":"ada@example.test","is_primary":true},{"type":"telegram","value":"@ada_example"}]}`, &got)
		assert.Equal(t, "Ada Example", got.FullName)
		stored := f.stored(t, got.ID)
		assert.Equal(t, "Ada Example", stored.FullName)
		assert.ElementsMatch(t, got.Methods, f.methodsOf(t, got.ID))
		require.Len(t, stored.Methods, 2)
		require.NotNil(t, stored.PrimaryMethod)
		assert.Equal(t, "ada@example.test", stored.PrimaryMethod.Value)
		for _, m := range stored.Methods {
			if m.Type == "telegram" {
				assert.Equal(t, "ada_example", m.Value, "a handle's @ is stripped as the GUI's create strips it")
			}
		}
	})

	t.Run("create without methods", func(t *testing.T) {
		// spec: MCP-014.create-rules
		var got createdContact
		f.OK(t, "create_contact", `{"intent":"met at a dinner","request_id":"`+requestID()+`","full_name":"Bo Example"}`, &got)
		assert.Equal(t, "Bo Example", f.stored(t, got.ID).FullName)
		assert.Empty(t, f.methodsOf(t, got.ID))
	})

	t.Run("create with a name of 255 characters, accepted, and of 256, refused", func(t *testing.T) {
		// spec: MCP-014.create-rules, MCP-007.is-error-result
		name := strings.Repeat("é", 255)
		var got createdContact
		f.OK(t, "create_contact", `{"intent":"met at a dinner","request_id":"`+requestID()+`","full_name":"`+name+`"}`, &got)
		assert.Equal(t, name, f.stored(t, got.ID).FullName)

		text := f.Refused(t, "create_contact", `{"intent":"met at a dinner","request_id":"`+requestID()+`","full_name":"`+name+`e"}`)
		assert.Contains(t, text, "255")
		assert.Equal(t, "tool_error", f.LastCall(t).Outcome)
	})

	t.Run("an empty full_name", func(t *testing.T) {
		// spec: MCP-014.create-rules, MCP-014.no-clearing
		f.Refused(t, "create_contact", `{"intent":"met at a dinner","request_id":"`+requestID()+`","full_name":""}`)
		c := f.seed(t)
		f.Refused(t, "update_contact", `{"intent":"fix a name","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`","full_name":""}`)
		assert.Equal(t, c.FullName, f.stored(t, c.ID).FullName)
	})

	t.Run("a full_name of only whitespace", func(t *testing.T) {
		// spec: MCP-014.no-blank-name, MCP-014.no-clearing
		blank := "   "
		text := f.Refused(t, "create_contact", `{"intent":"met at a dinner","request_id":"`+requestID()+`","full_name":"`+blank+`"}`)
		assert.Contains(t, text, "full_name", "the guidance names the field to correct")
		c := f.seed(t)
		f.Refused(t, "update_contact", `{"intent":"fix a name","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`","full_name":"`+blank+`"}`)
		f.Refused(t, "update_contact", `{"intent":"fix a name","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`","full_name":"\t\n"}`)
		assert.Equal(t, c.FullName, f.stored(t, c.ID).FullName, "the stored name survives")
	})

	t.Run("create with an invalid method value", func(t *testing.T) {
		// spec: MCP-014.create-rules, MCP-007.is-error-result
		m := marker()
		text := f.Refused(t, "create_contact", `{"intent":"met at a dinner","request_id":"`+requestID()+`","full_name":"Cy `+m+`",`+
			`"methods":[{"type":"email","value":"not-an-email"}]}`)
		assert.Contains(t, text, "email")
		assert.Empty(t, f.search(t, `{"intent":"check","query":"`+m+`"}`).Items, "nothing is created")
	})

	t.Run("create with one phone number written with and without a leading +", func(t *testing.T) {
		// spec: MCP-014.create-rules, MCP-007.is-error-result
		// The database's normalization equates the two spellings, which the
		// create path's own duplicate check tells apart.
		m := marker()
		text := f.Refused(t, "create_contact", `{"intent":"met at a dinner","request_id":"`+requestID()+`","full_name":"Di `+m+`",`+
			`"methods":[{"type":"phone","value":"+5055550199"},{"type":"phone","value":"5055550199"}]}`)
		// One of the guidance's sentences tells the agent to give each method
		// once.
		assert.True(t, slices.ContainsFunc(strings.Split(strings.ToLower(text), "."), func(sentence string) bool {
			return strings.Contains(sentence, "each method") && strings.Contains(sentence, "once")
		}), "a sentence tells the agent to give each method once: %q", text)
		call := f.LastCall(t)
		assert.Equal(t, "tool_error", call.Outcome)
		assert.Equal(t, "invalid_method", call.ErrorCode, "a refusal the agent can correct, not a failure to retry")
		assert.Empty(t, f.search(t, `{"intent":"check","query":"`+m+`"}`).Items, "nothing is created")
	})
}

// TestUpdateContact observes update_contact patching full_name and cadence
// and clearing nothing.
func TestUpdateContact(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("a patch of cadence alone", func(t *testing.T) {
		// spec: MCP-014.patch-not-replace
		c := f.seed(t, factory.WithEmail(), factory.WithPhone(), factory.WithCadence("monthly"), factory.WithLocation("Lisbon"))
		var got createdContact
		f.OK(t, "update_contact", `{"intent":"see more often","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`","cadence":"weekly"}`, &got)
		stored := f.stored(t, c.ID)
		require.NotNil(t, stored.Cadence)
		assert.Equal(t, "weekly", *stored.Cadence)
		assert.Equal(t, c.FullName, stored.FullName)
		require.NotNil(t, stored.Location)
		assert.Equal(t, "Lisbon", *stored.Location)
		assert.Len(t, stored.Methods, 2)
	})

	t.Run("full_name omitted: unchanged; full_name null: refused", func(t *testing.T) {
		// spec: MCP-014.patch-not-replace, MCP-014.no-clearing
		c := f.seed(t, factory.WithCadence("monthly"))
		f.OK(t, "update_contact", `{"intent":"see less often","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`","cadence":"annual"}`, &createdContact{})
		assert.Equal(t, c.FullName, f.stored(t, c.ID).FullName)

		f.Malformed(t, "update_contact", `{"intent":"clear a name","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`","full_name":null}`)
		f.Malformed(t, "update_contact", `{"intent":"clear a cadence","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`","cadence":null}`)
		stored := f.stored(t, c.ID)
		assert.Equal(t, c.FullName, stored.FullName)
		require.NotNil(t, stored.Cadence)
		assert.Equal(t, "annual", *stored.Cadence)
	})

	t.Run("an unknown cadence", func(t *testing.T) {
		// spec: MCP-007.is-error-result, MCP-014.no-clearing
		c := f.seed(t, factory.WithCadence("monthly"))
		text := f.Refused(t, "update_contact", `{"intent":"see often","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`","cadence":"daily"}`)
		assert.Contains(t, text, "weekly")
		f.Refused(t, "update_contact", `{"intent":"clear a cadence","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`","cadence":""}`)
		stored := f.stored(t, c.ID)
		require.NotNil(t, stored.Cadence)
		assert.Equal(t, "monthly", *stored.Cadence)
	})
}

// TestContactMethods observes add_contact_method adding a method never as
// primary, and update_contact_method changing a value or the primary.
func TestContactMethods(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("add_contact_method of a new value to a contact with a primary: stored, not primary, the primary unchanged", func(t *testing.T) {
		// spec: MCP-015.add-never-primary
		c := f.seed(t, factory.WithEmail())
		require.NotNil(t, c.PrimaryMethod)
		var got methodResult
		f.OK(t, "add_contact_method", `{"intent":"new number","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`","type":"phone","value":"+15055550123"}`, &got)
		assert.Equal(t, "created", got.Outcome)
		assert.False(t, got.Method.IsPrimary)
		stored := f.stored(t, c.ID)
		require.Len(t, stored.Methods, 2)
		require.NotNil(t, stored.PrimaryMethod)
		assert.Equal(t, c.PrimaryMethod.ID, stored.PrimaryMethod.ID)
		assert.Contains(t, f.methodsOf(t, c.ID), got.Method)
		changes := f.LastCall(t).Changes
		require.Len(t, changes, 1, "the call records the method it created and overwrites nothing")
		assert.Equal(t, "row", changes[0].Field)
		assert.Equal(t, got.Method.ID, changes[0].EntityID)
	})

	t.Run("add_contact_method asking for primary, refused by schema", func(t *testing.T) {
		// spec: MCP-015.add-never-primary
		c := f.seed(t, factory.WithEmail())
		f.Malformed(t, "add_contact_method", `{"intent":"new number","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`","type":"phone","value":"+15055550124","is_primary":true}`)
		assert.Len(t, f.stored(t, c.ID).Methods, 1)
	})

	t.Run("add_contact_method of a value the contact already holds: the existing method returned, no new method, no change row", func(t *testing.T) {
		// spec: MCP-015.add-never-primary
		c := f.seed(t, factory.WithEmail())
		existing := c.Methods[0]
		var got methodResult
		f.OK(t, "add_contact_method", `{"intent":"new email","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`","type":"email","value":"`+strings.ToUpper(existing.Value)+`"}`, &got)
		assert.Equal(t, "matched_existing", got.Outcome)
		assert.Equal(t, existing.ID, got.Method.ID)
		assert.Equal(t, []gotMethod{{ID: existing.ID, Type: existing.Type, Value: existing.Value, IsPrimary: existing.IsPrimary}}, f.methodsOf(t, c.ID))
		call := f.LastCall(t)
		assert.Equal(t, "ok", call.Outcome)
		assert.Empty(t, call.Changes)
	})

	t.Run("update_contact_method to a value another of the contact's methods holds: tool_error, nothing changed", func(t *testing.T) {
		// spec: MCP-015.change, MCP-007.is-error-result
		c := f.seed(t, factory.WithEmail(), factory.WithGChat())
		var email, gchat repository.ContactMethod
		for _, m := range c.Methods {
			switch m.Type {
			case "email":
				email = m
			case "gchat":
				gchat = m
			}
		}
		// A second email holding the gchat address's value.
		var added methodResult
		f.OK(t, "add_contact_method", `{"intent":"work email","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`","type":"email","value":"`+gchat.Value+`"}`, &added)
		before := f.methodsOf(t, c.ID)

		f.Refused(t, "update_contact_method", `{"intent":"fix an email","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`","method_id":"`+email.ID.String()+`","value":"`+strings.ToUpper(gchat.Value)+`"}`)
		call := f.LastCall(t)
		assert.Equal(t, "tool_error", call.Outcome)
		assert.Empty(t, call.Changes)
		assert.ElementsMatch(t, before, f.methodsOf(t, c.ID))
	})

	t.Run("update_contact_method of a value while a GUI change of the method's type commits: tool_error, the GUI's type kept", func(t *testing.T) {
		// spec: MCP-015.change, MCP-007.is-error-result
		c := f.seed(t, factory.WithEmail())
		email := methodOf(t, c, "email")

		// The GUI changes the method's type with the same id, as the contact
		// form does, and has not committed yet.
		gui, err := f.h.Database().Pool.Begin(f.ctx)
		require.NoError(t, err)
		defer func() { _ = gui.Rollback(f.ctx) }()
		_, _, err = f.methods.ApplyOperationsTx(f.ctx, gui, c.ID, []service.ContactMethodOperation{
			{Op: service.MethodOpUpdate, MethodID: &email.ID, Type: "gchat", Value: email.Value},
		})
		require.NoError(t, err)
		guiPID, err := db.New(gui).TestBackendPID(f.ctx)
		require.NoError(t, err)

		type answer struct {
			res *sdkmcp.CallToolResult
			err error
		}
		done := make(chan answer, 1)
		go func() {
			res, err := f.Do(f.ctx, "update_contact_method",
				`{"intent":"new address","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`","method_id":"`+email.ID.String()+`","value":"moved@example.test"}`)
			done <- answer{res, err}
		}()
		// The GUI commits once the call waits on its row lock.
		require.Eventually(t, func() bool {
			n, err := f.h.Database().Queries.TestCountBackendsBlockedBy(f.ctx, guiPID)
			return err == nil && n > 0
		}, 10*time.Second, 10*time.Millisecond)
		require.NoError(t, gui.Commit(f.ctx))

		got := <-done
		require.NoError(t, got.err)
		assert.True(t, got.res.IsError)
		call := f.LastCall(t)
		assert.Equal(t, "tool_error", call.Outcome)
		assert.Equal(t, "method_not_found", call.ErrorCode, "the agent is told to read the method again")
		assert.Empty(t, call.Changes)
		assert.Equal(t, []gotMethod{{ID: email.ID, Type: "gchat", Value: email.Value, IsPrimary: email.IsPrimary}}, f.methodsOf(t, c.ID))
	})
}

// TestGoneContacts observes a soft-deleted or merged contact being not found
// by every contact tool.
func TestGoneContacts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	requireGone := func(t *testing.T, id, methodID uuid.UUID, m string) {
		t.Helper()
		assert.Empty(t, f.search(t, `{"intent":"find","query":"`+m+`"}`).Items, "search does not find it")

		text := f.Refused(t, "get_contact", `{"intent":"read","contact_id":"`+id.String()+`"}`)
		assert.Contains(t, text, "search_contacts", "the guidance names the tool that finds the contact")

		text = f.Refused(t, "update_contact", `{"intent":"rename","request_id":"`+requestID()+`","contact_id":"`+id.String()+`","full_name":"New Name"}`)
		assert.Contains(t, text, "search_contacts", "the guidance names the tool that finds the contact")
		assert.Equal(t, "tool_error", f.LastCall(t).Outcome)

		f.Refused(t, "add_contact_method", `{"intent":"new email","request_id":"`+requestID()+`","contact_id":"`+id.String()+`","type":"email","value":"gone@example.test"}`)
		assert.Equal(t, "tool_error", f.LastCall(t).Outcome)

		// A method id read before the contact went, with a value its type
		// refuses: the contact is not found, and nothing about the method is
		// told.
		f.Refused(t, "update_contact_method", `{"intent":"fix an address","request_id":"`+requestID()+`","contact_id":"`+id.String()+`","method_id":"`+methodID.String()+`","value":"not-an-address"}`)
		call := f.LastCall(t)
		assert.Equal(t, "tool_error", call.Outcome)
		assert.Equal(t, "contact_not_found", call.ErrorCode)
	}

	t.Run("a soft-deleted contact by search, by get_contact and by update_contact", func(t *testing.T) {
		// spec: MCP-009.deleted-not-found, MCP-007.is-error-result
		m := marker()
		c := f.seed(t, factory.WithNameMarker(m), factory.WithEmail())
		require.NoError(t, f.h.SoftDeleteSeededContact(f.ctx, c.ID))
		requireGone(t, c.ID, methodOf(t, c, "email").ID, m)
	})

	t.Run("a merged contact", func(t *testing.T) {
		// spec: MCP-009.deleted-not-found, MCP-007.is-error-result
		m := marker()
		winner := f.seed(t)
		loser := f.seed(t, factory.WithNameMarker(m), factory.WithEmail())
		require.NoError(t, f.h.MergeSeededContacts(f.ctx, winner.ID, loser.ID))
		requireGone(t, loser.ID, methodOf(t, loser, "email").ID, m)
	})
}
