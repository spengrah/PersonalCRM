//go:build integration_testdb

package mcpcontacts

import (
	"testing"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// methodOf returns the contact's stored method of the given type.
func methodOf(t *testing.T, c *repository.Contact, methodType string) repository.ContactMethod {
	t.Helper()
	for _, m := range c.Methods {
		if m.Type == methodType {
			return m
		}
	}
	t.Fatalf("contact has no %s method", methodType)
	return repository.ContactMethod{}
}

// TestOverwriteChanges observes each overwrite of a contact or a method
// committing one change row per field, with the previous value the service
// read, readable whole through get_call.
func TestOverwriteChanges(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	update := func(t *testing.T, contactID uuid.UUID, fields string) mcptest.Call {
		t.Helper()
		f.OK(t, "update_contact", `{"intent":"keep the profile current","request_id":"`+requestID()+`","contact_id":"`+contactID.String()+`",`+fields+`}`, &createdContact{})
		call := f.LastCall(t)
		require.Equal(t, "update_contact", call.Tool)
		require.Equal(t, "ok", call.Outcome)
		return call
	}

	t.Run("name", func(t *testing.T) {
		// spec: MCP-014.patch-not-replace
		// TODO: cite MCP-027.same-transaction, MCP-027.kinds in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		c := f.seed(t)
		call := update(t, c.ID, `"full_name":"Renamed Example"`)
		assert.Equal(t, []mcptest.Change{{
			Entity: string(mcp.EntityContact), EntityID: c.ID, Field: mcp.FieldContactFullName, Previous: c.FullName, Current: "Renamed Example",
		}}, call.Changes)
		assert.Equal(t, "Renamed Example", f.stored(t, c.ID).FullName)
	})

	t.Run("cadence", func(t *testing.T) {
		// TODO: cite MCP-027.same-transaction, MCP-027.kinds in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		c := f.seed(t, factory.WithCadence("monthly"))
		call := update(t, c.ID, `"cadence":"quarterly"`)
		assert.Equal(t, []mcptest.Change{{
			Entity: string(mcp.EntityContact), EntityID: c.ID, Field: mcp.FieldContactCadence, Previous: "monthly", Current: "quarterly",
		}}, call.Changes)
	})

	t.Run("both in one call", func(t *testing.T) {
		// TODO: cite MCP-027.same-transaction, MCP-027.kinds in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		c := f.seed(t)
		call := update(t, c.ID, `"full_name":"Both Example","cadence":"weekly"`)
		assert.ElementsMatch(t, []mcptest.Change{
			{Entity: string(mcp.EntityContact), EntityID: c.ID, Field: mcp.FieldContactFullName, Previous: c.FullName, Current: "Both Example"},
			{Entity: string(mcp.EntityContact), EntityID: c.ID, Field: mcp.FieldContactCadence, Previous: nil, Current: "weekly"},
		}, call.Changes)
	})

	t.Run("a name set to its stored value", func(t *testing.T) {
		// TODO: cite MCP-027.kinds in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		c := f.seed(t)
		call := update(t, c.ID, `"full_name":`+mcptest.JSONString(c.FullName))
		assert.Empty(t, call.Changes)
	})

	t.Run("a GUI change committed between the agent's read and its write: the row records the GUI's value as previous", func(t *testing.T) {
		// TODO: cite MCP-027.previous-from-service in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		c := f.seed(t)
		f.OK(t, "get_contact", `{"intent":"read before renaming","contact_id":"`+c.ID.String()+`"}`, &map[string]any{})
		_, err := f.h.ContactService().UpdateContact(f.ctx, c.ID, repository.UpdateContactRequest{FullName: "GUI Example"})
		require.NoError(t, err)

		call := update(t, c.ID, `"full_name":"Agent Example"`)
		assert.Equal(t, []mcptest.Change{{
			Entity: string(mcp.EntityContact), EntityID: c.ID, Field: mcp.FieldContactFullName, Previous: "GUI Example", Current: "Agent Example",
		}}, call.Changes)
	})

	t.Run("a method's value", func(t *testing.T) {
		// spec: MCP-015.change
		// TODO: cite MCP-027.same-transaction, MCP-027.kinds in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		c := f.seed(t, factory.WithEmail())
		email := methodOf(t, c, "email")
		var got methodResult
		f.OK(t, "update_contact_method", `{"intent":"new address","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`","method_id":"`+email.ID.String()+`","value":"moved@example.test"}`, &got)
		assert.Equal(t, gotMethod{ID: email.ID, Type: "email", Value: "moved@example.test", IsPrimary: email.IsPrimary}, got.Method)
		assert.Equal(t, []mcptest.Change{{
			Entity: string(mcp.EntityContactMethod), EntityID: email.ID, Field: mcp.FieldMethodValue, Previous: email.Value, Current: "moved@example.test",
		}}, f.LastCall(t).Changes)
		assert.Equal(t, "moved@example.test", methodOf(t, f.stored(t, c.ID), "email").Value)
	})

	t.Run("make primary", func(t *testing.T) {
		// spec: MCP-015.change
		// TODO: cite MCP-027.same-transaction, MCP-027.kinds in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		c := f.seed(t, factory.WithEmail(), factory.WithPhone())
		email, phone := methodOf(t, c, "email"), methodOf(t, c, "phone")
		require.True(t, email.IsPrimary)
		var got methodResult
		f.OK(t, "update_contact_method", `{"intent":"prefers texts","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`","method_id":"`+phone.ID.String()+`","make_primary":true}`, &got)
		assert.True(t, got.Method.IsPrimary)
		assert.ElementsMatch(t, []mcptest.Change{
			{Entity: string(mcp.EntityContactMethod), EntityID: phone.ID, Field: mcp.FieldMethodIsPrimary, Previous: false, Current: true},
			{Entity: string(mcp.EntityContactMethod), EntityID: email.ID, Field: mcp.FieldMethodIsPrimary, Previous: true, Current: false},
		}, f.LastCall(t).Changes)
		stored := f.stored(t, c.ID)
		require.NotNil(t, stored.PrimaryMethod)
		assert.Equal(t, phone.ID, stored.PrimaryMethod.ID)
	})

	t.Run("a batch whose last operation fails after earlier contact overwrites", func(t *testing.T) {
		// TODO: cite MCP-027.same-transaction in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		c := f.seed(t, factory.WithEmail(), factory.WithCadence("monthly"))
		email := methodOf(t, c, "email")
		before := f.stored(t, c.ID)

		text := f.Refused(t, "batch", `{"intent":"tidy a contact","request_id":"`+requestID()+`","operations":[`+
			`{"tool":"update_contact","arguments":{"contact_id":"`+c.ID.String()+`","full_name":"Batch Example"}},`+
			`{"tool":"update_contact_method","arguments":{"contact_id":"`+c.ID.String()+`","method_id":"`+email.ID.String()+`","value":"batch@example.test"}},`+
			`{"tool":"update_contact","arguments":{"contact_id":"`+c.ID.String()+`","cadence":"daily"}}]}`)
		assert.Contains(t, text, "operations[2]", "the result names the failing operation's index")

		call := f.LastCall(t)
		assert.Equal(t, "batch", call.Tool)
		assert.Equal(t, "tool_error", call.Outcome)
		assert.Empty(t, call.Changes)
		for _, op := range call.Operations {
			assert.Empty(t, op.Changes)
		}
		after := f.stored(t, c.ID)
		assert.Equal(t, before.FullName, after.FullName)
		assert.Equal(t, before.Cadence, after.Cadence)
		assert.ElementsMatch(t, before.Methods, after.Methods)
	})
}
