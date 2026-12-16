//go:build integration_testdb

package mcprevert

import (
	"testing"

	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic/factory"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRevertRestoresTheClockACadenceChangeReplaced reverts a cadence change
// made while a skip was in effect: the cadence, the due date and the skip
// come back, and the skip can be undone as the GUI's own can.
func TestRevertRestoresTheClockACadenceChangeReplaced(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// skipped seeds a monthly contact that Spencer skipped in the GUI.
	skipped := func(t *testing.T) (id uuid.UUID, before service.ContactClock) {
		t.Helper()
		c := f.seed(t, factory.WithCadence("monthly"))
		_, err := f.h.ContactService().SkipCycle(f.ctx, c.ID)
		require.NoError(t, err)
		before = service.ContactClockOf(f.contact(t, c.ID))
		require.NotNil(t, before.LastSkippedAt, "the skip is in effect")
		return c.ID, before
	}

	t.Run("restored", func(t *testing.T) {
		id, before := skipped(t)
		call := f.write(t, "update_contact", `"contact_id":"`+id.String()+`","cadence":"weekly"`, &struct{}{})

		// spec: MCP-027.clock
		var fields []string
		for _, c := range f.LastCall(t).Changes {
			fields = append(fields, c.Field)
		}
		assert.Equal(t, []string{"clock", "cadence"}, fields, "the clock is recorded before the cadence")
		contact := f.contact(t, id)
		require.Nil(t, contact.LastSkippedAt, "the cadence change cleared the skip")

		// spec: MCP-041.values-restored, MCP-041.clock-restored
		f.revert(t, call)
		contact = f.contact(t, id)
		require.NotNil(t, contact.Cadence)
		assert.Equal(t, "monthly", *contact.Cadence)
		assert.Equal(t, before, service.ContactClockOf(contact), "the due date and the skip are back")

		undone, err := f.h.ContactService().UndoSkip(f.ctx, contact.ID)
		require.NoError(t, err, "the restored skip can be undone")
		assert.Equal(t, before.LastSkippedContactBy, service.ContactClockOf(undone).ContactBy)
	})

	t.Run("skipped since", func(t *testing.T) {
		// spec: MCP-042.changed-since-refused
		c := f.seed(t, factory.WithCadence("monthly"))
		call := f.write(t, "update_contact", `"contact_id":"`+c.ID.String()+`","cadence":"weekly"`, &struct{}{})
		_, err := f.h.ContactService().SkipCycle(f.ctx, c.ID)
		require.NoError(t, err)
		message := f.refused(t, call)
		assert.Contains(t, message, "the clock of contact "+c.ID.String())
		contact := f.contact(t, c.ID)
		require.NotNil(t, contact.Cadence)
		assert.Equal(t, "weekly", *contact.Cadence, "nothing was reverted")
		assert.NotNil(t, contact.LastSkippedAt, "Spencer's skip stays")
	})
}
