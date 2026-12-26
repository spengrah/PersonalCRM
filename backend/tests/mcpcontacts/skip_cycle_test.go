//go:build integration_testdb

package mcpcontacts

import (
	"testing"
	"time"

	"personal-crm/backend/internal/synthetic/factory"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type clockOut struct {
	ContactID     uuid.UUID  `json:"contact_id"`
	Cadence       *string    `json:"cadence"`
	ContactBy     *string    `json:"contact_by"`
	LastSkippedAt *time.Time `json:"last_skipped_at"`
}

func TestSkipCycleAndUndoSkip(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("skip_cycle advances contact_by and undo_skip restores it", func(t *testing.T) {
		// spec: MCP-044.skip-advances-clock, MCP-044.undo-restores-clock
		c := f.seed(t, factory.WithCadence("monthly"))
		before := f.stored(t, c.ID)
		require.NotNil(t, before.ContactBy)
		beforeContactBy := before.ContactBy.Format(time.DateOnly)

		var skipped clockOut
		f.OK(t, "skip_cycle", `{"intent":"skip this month","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`"}`, &skipped)
		assert.Equal(t, c.ID, skipped.ContactID)
		require.NotNil(t, skipped.Cadence)
		assert.Equal(t, "monthly", *skipped.Cadence)
		require.NotNil(t, skipped.ContactBy)
		assert.Greater(t, *skipped.ContactBy, beforeContactBy)
		require.NotNil(t, skipped.LastSkippedAt)

		var undone clockOut
		f.OK(t, "undo_skip", `{"intent":"undo the skip","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`"}`, &undone)
		assert.Equal(t, c.ID, undone.ContactID)
		require.NotNil(t, undone.ContactBy)
		assert.Equal(t, beforeContactBy, *undone.ContactBy)
		assert.Nil(t, undone.LastSkippedAt)

		// Second undo_skip is refused because no skip is active.
		f.Refused(t, "undo_skip", `{"intent":"undo again","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`"}`)
	})

	t.Run("skip_cycle refuses contacts without a cadence", func(t *testing.T) {
		// spec: MCP-044.skip-advances-clock
		c := f.seed(t)
		msg := f.Refused(t, "skip_cycle", `{"intent":"skip no cadence","request_id":"`+requestID()+`","contact_id":"`+c.ID.String()+`"}`)
		assert.Contains(t, msg, "cadence")
	})

	t.Run("unknown and soft-deleted contacts are refused", func(t *testing.T) {
		// spec: MCP-044.skip-advances-clock, MCP-044.undo-restores-clock
		unknown := uuid.New()
		f.Refused(t, "skip_cycle", `{"intent":"skip unknown","request_id":"`+requestID()+`","contact_id":"`+unknown.String()+`"}`)
		f.Refused(t, "undo_skip", `{"intent":"undo unknown","request_id":"`+requestID()+`","contact_id":"`+unknown.String()+`"}`)

		deleted := f.seed(t, factory.WithCadence("weekly"))
		require.NoError(t, f.h.ContactService().DeleteContact(f.ctx, deleted.ID))
		f.Refused(t, "skip_cycle", `{"intent":"skip deleted","request_id":"`+requestID()+`","contact_id":"`+deleted.ID.String()+`"}`)
		f.Refused(t, "undo_skip", `{"intent":"undo deleted","request_id":"`+requestID()+`","contact_id":"`+deleted.ID.String()+`"}`)
	})
}
