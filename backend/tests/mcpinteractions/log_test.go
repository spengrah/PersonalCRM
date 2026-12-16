//go:build integration_testdb

package mcpinteractions

import (
	"sync"
	"testing"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/cadence"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"
	"personal-crm/backend/tests/zonetest"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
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

		// A backdated manual entry, which moves no timestamp back.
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

	t.Run("an agent's outbound call creates the pending follow-up the same GUI call creates", func(t *testing.T) {
		// spec: MCP-018.cadence-and-follow-up
		gui, _ := f.seed(t, factory.WithCadence("monthly"))
		agent, _ := f.seed(t, factory.WithCadence("monthly"))
		at := accelerated.GetCurrentTime().UTC().Add(-time.Hour).Truncate(time.Second)
		_, err := f.h.ManualInteractionHandler().Run(f.ctx, gui.ID, repository.InteractionDirectionOutbound, at, "a call")
		require.NoError(t, err)
		f.OK(t, "log_interaction", logArgs(agent.ID, uuid.NewString(), `"direction":"outbound","occurred_at":"`+at.Format(time.RFC3339)+`","description":"a call"`), &struct{}{})

		tasks := repository.NewContactTaskRepository(f.h.Database().Queries)
		guiTask, err := tasks.FindPendingFollowUp(f.ctx, gui.ID)
		require.NoError(t, err)
		agentTask, err := tasks.FindPendingFollowUp(f.ctx, agent.ID)
		require.NoError(t, err)
		require.NotNil(t, guiTask)
		require.NotNil(t, agentTask)
		assert.Equal(t, guiTask.Kind, agentTask.Kind)
		assert.Equal(t, guiTask.Lifecycle, agentTask.Lifecycle)
		assert.Equal(t, guiTask.State, agentTask.State)
		assert.Equal(t, guiTask.Metadata["due_date"], agentTask.Metadata["due_date"])
	})

	t.Run("two agents logging at one moment record two interactions", func(t *testing.T) {
		// spec: MCP-018.source-ref-call-id
		c, _ := f.seed(t)
		other := f.srv.Agent(t, "crm:read", "crm:write", "calls:read").Client(t)
		at := `"occurred_at":"2026-02-01T09:00:00Z","description":"Group call"`

		clients := []*mcptest.Client{f.Client, other}
		results := make([]*sdkmcp.CallToolResult, len(clients))
		errs := make([]error, len(clients))
		var wg sync.WaitGroup
		for i, client := range clients {
			wg.Go(func() {
				results[i], errs[i] = client.Do(f.ctx, "log_interaction", logArgs(c.ID, "same-request-id", at))
			})
		}
		wg.Wait()
		for i := range clients {
			text, isError := mcptest.Result(t, results[i], errs[i])
			require.False(t, isError, text)
		}

		rows := f.interactions(t, c.ID)
		require.Len(t, rows, 2)
		assert.NotEqual(t, *rows[0].SourceRef, *rows[1].SourceRef)
	})

	t.Run("an empty direction or occurred_at is refused, as the Log Interaction route refuses it", func(t *testing.T) {
		// spec: MCP-018.manual-source
		c, _ := f.seed(t)
		assert.Contains(t, f.Refused(t, "log_interaction", logArgs(c.ID, uuid.NewString(), `"direction":""`)), "direction")
		assert.Contains(t, f.Refused(t, "log_interaction", logArgs(c.ID, uuid.NewString(), `"occurred_at":""`)), "occurred_at")
		assert.Empty(t, f.interactions(t, c.ID))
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

// TestLogInteractionBackdatedMovesNothingBack observes a contact with a later
// inbound and outbound email getting a backdated manual entry, mutual and then
// outbound, through the Log Interaction modal's path and through
// log_interaction. None of its timestamps, its contact_by or its awaiting-reply
// expiry moves back.
func TestLogInteractionBackdatedMovesNothingBack(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	paths := []struct {
		name string
		log  func(t *testing.T, contactID uuid.UUID, direction string, at time.Time)
	}{
		{"the Log Interaction modal's path", func(t *testing.T, contactID uuid.UUID, direction string, at time.Time) {
			_, err := f.h.ManualInteractionHandler().Run(f.ctx, contactID, direction, at, "lunch")
			require.NoError(t, err)
		}},
		{"log_interaction", func(t *testing.T, contactID uuid.UUID, direction string, at time.Time) {
			f.OK(t, "log_interaction", logArgs(contactID, uuid.NewString(), `"direction":"`+direction+`","occurred_at":"`+at.Format(time.RFC3339)+`","description":"lunch"`), &struct{}{})
		}},
	}
	for _, path := range paths {
		t.Run(path.name, func(t *testing.T) {
			// spec: CAD-063.column-advances-only-when-later, CAD-063.earlier-interaction-keeps-contact-by, CAD-063.earlier-outbound-keeps-awaiting-reply
			// spec: MCP-018.cadence-and-follow-up
			c, spec := f.seed(t, factory.WithEmail(), factory.WithCadence("monthly"))
			gen := f.h.Generator()
			_, err := f.h.ReplayGmail(f.ctx, c.ID, gen.GmailMessage(spec, factory.MatchSeeded))
			require.NoError(t, err)
			_, err = f.h.ReplayGmail(f.ctx, c.ID, gen.GmailMessage(spec, factory.MatchSeeded, factory.WithOutbound()))
			require.NoError(t, err)
			before, err := f.h.ContactService().GetContact(f.ctx, c.ID)
			require.NoError(t, err)
			require.NotNil(t, before.LastContacted)
			require.NotNil(t, before.LastInteractionAt)
			require.NotNil(t, before.LastResponseAt)
			require.NotNil(t, before.LastOutreachAt)
			require.NotNil(t, before.ContactBy)
			require.NotNil(t, before.AwaitingReplyUntil)

			backdated := before.LastContacted.Add(-48 * time.Hour).Truncate(time.Second)
			path.log(t, c.ID, repository.InteractionDirectionMutual, backdated)
			path.log(t, c.ID, repository.InteractionDirectionOutbound, backdated.Add(time.Hour))

			after, err := f.h.ContactService().GetContact(f.ctx, c.ID)
			require.NoError(t, err)
			assert.Equal(t, repository.ContactCadenceFieldsFromContact(before), repository.ContactCadenceFieldsFromContact(after))
			assert.Equal(t, before.LastInteractionAt, after.LastInteractionAt)
		})
	}
}

// TestLogInteractionBackdatedFirstEntryReschedules observes a newly added
// contact getting its first, backdated manual entry through the Log
// Interaction modal's path and through log_interaction: contact_by, derived
// from the contact's creation, is rescheduled from the entry, earlier than it
// was. A contact whose skip is in effect keeps the later date the skip set.
func TestLogInteractionBackdatedFirstEntryReschedules(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	paths := []struct {
		name string
		log  func(t *testing.T, contactID uuid.UUID, at time.Time)
	}{
		{"the Log Interaction modal's path", func(t *testing.T, contactID uuid.UUID, at time.Time) {
			_, err := f.h.ManualInteractionHandler().Run(f.ctx, contactID, repository.InteractionDirectionMutual, at, "lunch")
			require.NoError(t, err)
		}},
		{"log_interaction", func(t *testing.T, contactID uuid.UUID, at time.Time) {
			f.OK(t, "log_interaction", logArgs(contactID, uuid.NewString(), `"direction":"mutual","occurred_at":"`+at.Format(time.RFC3339)+`","description":"lunch"`), &struct{}{})
		}},
	}
	backdated := accelerated.GetCurrentTime().Add(-20 * 24 * time.Hour).Truncate(time.Second)
	for _, path := range paths {
		t.Run(path.name+", derived from creation", func(t *testing.T) {
			// spec: CAD-008.derived-contact-by-follows
			c, _ := f.seed(t, factory.WithCadence("monthly"))
			before, err := f.h.ContactService().GetContact(f.ctx, c.ID)
			require.NoError(t, err)
			require.Nil(t, before.LastContacted)
			require.NotNil(t, before.ContactBy)

			path.log(t, c.ID, backdated)

			after, err := f.h.ContactService().GetContact(f.ctx, c.ID)
			require.NoError(t, err)
			require.NotNil(t, after.LastContacted)
			assert.True(t, backdated.Equal(*after.LastContacted))
			require.NotNil(t, after.ContactBy)
			assert.Equal(t, cadence.CalendarDate(cadence.CalculateContactBy(backdated, cadence.CadenceMonthly)), cadence.CalendarDate(*after.ContactBy),
				"contact_by is rescheduled from the entry")
			assert.True(t, after.ContactBy.Before(*before.ContactBy))
		})
		t.Run(path.name+", skip in effect", func(t *testing.T) {
			// spec: CAD-008.user-set-contact-by-stands
			c, _ := f.seed(t, factory.WithCadence("monthly"))
			skipped, err := f.h.ContactService().SkipCycle(f.ctx, c.ID)
			require.NoError(t, err)
			require.NotNil(t, skipped.ContactBy)

			path.log(t, c.ID, backdated)

			after, err := f.h.ContactService().GetContact(f.ctx, c.ID)
			require.NoError(t, err)
			require.NotNil(t, after.ContactBy)
			assert.Equal(t, cadence.CalendarDate(*skipped.ContactBy), cadence.CalendarDate(*after.ContactBy),
				"a contact_by the skip set, later than the entry derives, stands")
		})
	}
}

// TestLogInteractionDateOnly observes a date-only occurred_at falling on that
// day in the server's time zone, behind UTC and ahead of it: the interaction
// is at 00:00 that day there, and last contacted reads as that day there.
// Each zone's log runs in a child process whose time zone zonetest.InZone
// sets.
func TestLogInteractionDateOnly(t *testing.T) {
	t.Parallel()
	for _, zone := range []string{"Pacific/Pago_Pago", "Pacific/Kiritimati"} {
		t.Run("in "+zone, func(t *testing.T) {
			// spec: MCP-018.date-only-local-day
			t.Parallel()
			zonetest.InZone(t, "TestLogInteractionDateOnlyInZone", zone)
		})
	}
}

// TestLogInteractionDateOnlyInZone is TestLogInteractionDateOnly's log of a
// date-only occurred_at in the time zone TZ gave the process. It runs only
// as that test's child process.
func TestLogInteractionDateOnlyInZone(t *testing.T) {
	zone := zonetest.Zone(t)
	t.Parallel()
	f := newFixture(t)
	c, _ := f.seed(t, factory.WithCadence("monthly"))
	f.OK(t, "log_interaction", logArgs(c.ID, uuid.NewString(), `"direction":"mutual","occurred_at":"2026-03-01"`), &struct{}{})

	rows := f.interactions(t, c.ID)
	require.Len(t, rows, 1)
	midnight := time.Date(2026, 3, 1, 0, 0, 0, 0, zone)
	assert.True(t, midnight.Equal(rows[0].OccurredAt), "00:00 on the day in %s, got %s", zone, rows[0].OccurredAt.In(zone))

	after, err := f.h.ContactService().GetContact(f.ctx, c.ID)
	require.NoError(t, err)
	require.NotNil(t, after.LastContacted)
	assert.Equal(t, "2026-03-01", after.LastContacted.In(zone).Format(time.DateOnly))
}
