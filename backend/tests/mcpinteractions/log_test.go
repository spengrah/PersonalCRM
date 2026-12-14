//go:build integration_testdb

package mcpinteractions

import (
	"sync"
	"testing"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/synthetic/factory"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLogInteraction observes log_interaction recording a manual interaction
// through the Log Interaction modal's publish-and-record path, its
// source_ref naming the call, so cadence reacts as for a GUI-logged
// interaction and only request-id replay deduplicates an agent's retries.
func TestLogInteraction(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("recorded with source manual, the given direction, time and description, through the published event", func(t *testing.T) {
		// spec: MCP-018.manual-source, MCP-018.source-ref-call-id
		c, _ := f.seed(t)
		f.OK(t, "log_interaction", logArgs(c.ID, uuid.NewString(), `"direction":"inbound","occurred_at":"2026-01-05T18:30:00Z","description":"They called back"`), &struct{}{})
		call := f.LastCall(t)
		require.Equal(t, "ok", call.Outcome)

		rows := f.interactions(t, c.ID)
		require.Len(t, rows, 1)
		row := rows[0]
		assert.Equal(t, repository.InteractionSourceManual, row.Source)
		assert.Equal(t, repository.InteractionDirectionInbound, row.Direction)
		assert.True(t, time.Date(2026, 1, 5, 18, 30, 0, 0, time.UTC).Equal(row.OccurredAt))
		require.NotNil(t, row.Description)
		assert.Equal(t, "They called back", *row.Description)
		require.NotNil(t, row.SourceRef)
		assert.Equal(t, mcp.SourceRef(call.ID), *row.SourceRef)

		published, err := f.h.Database().Queries.TestCountManualInteractionEvents(f.ctx, db.TestCountManualInteractionEventsParams{SourceRef: mcp.SourceRef(call.ID), ContactID: c.ID})
		require.NoError(t, err)
		assert.EqualValues(t, 1, published)
	})

	t.Run("the contact's cadence fields after an agent's call equal those after the same GUI call", func(t *testing.T) {
		// spec: MCP-018.cadence-and-follow-up
		gui, _ := f.seed(t, factory.WithCadence("monthly"))
		agent, _ := f.seed(t, factory.WithCadence("monthly"))
		recent := accelerated.GetCurrentTime().UTC().Add(-48 * time.Hour).Truncate(time.Second)
		earlier := recent.Add(-30 * 24 * time.Hour)
		for _, id := range []uuid.UUID{gui.ID, agent.ID} {
			_, err := f.h.ManualInteractionHandler().Run(f.ctx, id, repository.InteractionDirectionMutual, recent, "lunch")
			require.NoError(t, err)
		}

		// A backdated manual entry, which moves the timestamps back.
		_, err := f.h.ManualInteractionHandler().Run(f.ctx, gui.ID, repository.InteractionDirectionInbound, earlier, "a call")
		require.NoError(t, err)
		f.OK(t, "log_interaction", logArgs(agent.ID, uuid.NewString(), `"direction":"inbound","occurred_at":"`+earlier.Format(time.RFC3339)+`","description":"a call"`), &struct{}{})

		guiAfter, err := f.h.ContactService().GetContact(f.ctx, gui.ID)
		require.NoError(t, err)
		agentAfter, err := f.h.ContactService().GetContact(f.ctx, agent.ID)
		require.NoError(t, err)
		require.NotNil(t, guiAfter.LastContacted)
		assert.Equal(t, repository.ContactCadenceFieldsFromContact(guiAfter), repository.ContactCadenceFieldsFromContact(agentAfter))
	})

	t.Run("two agents logging at one moment record two interactions", func(t *testing.T) {
		// spec: MCP-018.source-ref-call-id
		c, _ := f.seed(t)
		other := f.srv.Agent(t, "crm:read", "crm:write", "calls:read").Client(t)
		at := `"occurred_at":"2026-02-01T09:00:00Z","description":"Group call"`

		var wg sync.WaitGroup
		for _, client := range []interface {
			OK(*testing.T, string, string, any)
		}{f.Client, other} {
			wg.Go(func() { client.OK(t, "log_interaction", logArgs(c.ID, "same-request-id", at), &struct{}{}) })
		}
		wg.Wait()

		rows := f.interactions(t, c.ID)
		require.Len(t, rows, 2)
		assert.NotEqual(t, *rows[0].SourceRef, *rows[1].SourceRef)
	})

	t.Run("a replayed call adds no second interaction", func(t *testing.T) {
		c, _ := f.seed(t)
		requestID := uuid.NewString()
		var first, second map[string]any
		f.OK(t, "log_interaction", logArgs(c.ID, requestID, `"description":"Coffee"`), &first)
		f.OK(t, "log_interaction", logArgs(c.ID, requestID, `"description":"Coffee"`), &second)

		assert.Equal(t, first, second)
		assert.Equal(t, "replayed", f.LastCall(t).Outcome)
		assert.Len(t, f.interactions(t, c.ID), 1)
	})
}
