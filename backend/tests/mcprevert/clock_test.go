//go:build integration_testdb

package mcprevert

import (
	"testing"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/cadence"
	"personal-crm/backend/internal/config"
	"personal-crm/backend/internal/consumer"
	"personal-crm/backend/internal/repository"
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

// TestRevertRestoresAClockTheCadenceChangeLeftOnItsDate reverts a cadence
// change whose new cadence gave the due date the contact already had: the
// clock is recorded all the same, since setting the cadence back rewrites
// it, and the revert puts back the date Spencer set.
func TestRevertRestoresAClockTheCadenceChangeLeftOnItsDate(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t, factory.WithCadence("monthly"))
	// Spencer set the due date to the one a weekly cadence gives, as a
	// Todoist deadline edit does.
	due := cadence.CalculateContactBy(c.CreatedAt, cadence.CadenceWeekly)
	updater := consumer.NewCadenceUpdater(repository.NewEventConsumerClaimRepository(f.h.Database().Queries), f.h.ContactRepo(),
		f.h.Database().Queries, consumer.CadenceModeCutover, false, config.TestConfig().Watchdog)
	tx, err := f.h.Database().Pool.Begin(f.ctx)
	require.NoError(t, err)
	require.NoError(t, updater.ApplyContactByDirectSet(f.ctx, tx, c.ID, due))
	require.NoError(t, tx.Commit(f.ctx))
	before := service.ContactClockOf(f.contact(t, c.ID))

	call := f.write(t, "update_contact", `"contact_id":"`+c.ID.String()+`","cadence":"weekly"`, &struct{}{})
	require.Equal(t, before, service.ContactClockOf(f.contact(t, c.ID)), "the weekly cadence gave the same date")

	// spec: MCP-027.clock
	var fields []string
	for _, ch := range f.LastCall(t).Changes {
		fields = append(fields, ch.Field)
	}
	assert.Equal(t, []string{"clock", "cadence"}, fields)

	// spec: MCP-041.clock-restored
	f.revert(t, call)
	assert.Equal(t, before, service.ContactClockOf(f.contact(t, c.ID)), "Spencer's date is back, not the monthly one")
}

// TestRevertRefusesACadenceChangeWithAConversation observes that a batch
// that changed a contact's cadence and logged a conversation with them is
// refused whole, and everything stays as the batch and what followed left
// it (decision 20261216T050958Z-927188e41432).
func TestRevertRefusesACadenceChangeWithAConversation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	now := accelerated.GetCurrentTime().UTC().Truncate(time.Second)
	batch := func(t *testing.T, id uuid.UUID) string {
		t.Helper()
		contactID := `"contact_id":"` + id.String() + `"`
		call := f.write(t, "batch", `"operations":[
			{"tool":"update_contact","arguments":{`+contactID+`,"cadence":"weekly"}},
			{"tool":"log_interaction","arguments":{`+contactID+`,"direction":"mutual","occurred_at":"`+now.Add(-3*time.Hour).Format(time.RFC3339)+`","description":"Coffee"}}
		]`, &struct{}{})

		// spec: MCP-027.clock
		var logged []string
		for _, op := range f.LastCall(t).Operations {
			if op.Tool == "log_interaction" {
				for _, ch := range op.Changes {
					logged = append(logged, ch.Entity+"/"+ch.Field)
				}
			}
		}
		assert.Equal(t, []string{"contact/interaction_clock", "interaction/row"}, logged, "the clock the conversation left comes before the interaction")
		return call
	}
	// unchanged requires the refusal and that nothing it could reverse moved.
	unchanged := func(t *testing.T, id uuid.UUID, call string) {
		t.Helper()
		before := f.contact(t, id)
		participation, err := f.h.InteractionRepo().ListEffectiveParticipation(f.ctx, id)
		require.NoError(t, err)

		// spec: MCP-042.cadence-with-interaction-refused
		message := f.refused(t, call)
		assert.Contains(t, message, "changed the cadence of contact "+id.String()+" and logged an interaction")
		assert.Contains(t, message, "correct it in the GUI")
		after := f.contact(t, id)
		require.NotNil(t, after.Cadence)
		assert.Equal(t, "weekly", *after.Cadence)
		assert.Equal(t, service.ContactClockOf(before), service.ContactClockOf(after))
		assert.Equal(t, before.AwaitingReplyUntil, after.AwaitingReplyUntil)
		assert.Equal(t, before.LastContacted, after.LastContacted)
		still, err := f.h.InteractionRepo().ListEffectiveParticipation(f.ctx, id)
		require.NoError(t, err)
		assert.Len(t, still, len(participation), "the logged conversation stays")
	}

	t.Run("after an unanswered message", func(t *testing.T) {
		c := f.seed(t, factory.WithCadence("monthly"))
		_, err := f.h.ManualInteractionHandler().Run(f.ctx, c.ID, repository.InteractionDirectionOutbound, now.Add(-24*time.Hour), "A message")
		require.NoError(t, err)
		call := batch(t, c.ID)
		unchanged(t, c.ID, call)
	})

	t.Run("followed by a later conversation", func(t *testing.T) {
		c := f.seed(t, factory.WithCadence("monthly"))
		_, err := f.h.ManualInteractionHandler().Run(f.ctx, c.ID, repository.InteractionDirectionMutual, now.Add(-14*24*time.Hour), "Lunch")
		require.NoError(t, err)
		call := batch(t, c.ID)
		_, err = f.h.ManualInteractionHandler().Run(f.ctx, c.ID, repository.InteractionDirectionMutual, now, "Dinner")
		require.NoError(t, err)
		unchanged(t, c.ID, call)
	})
}

// TestRevertKeepsAnAwaitingReplyWindow reverts cadence changes around a
// message awaiting a reply: the due date and the skip come back, and the
// window, which no cadence change writes, stays as the message left it.
func TestRevertKeepsAnAwaitingReplyWindow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	message := func(t *testing.T, contactID uuid.UUID) *time.Time {
		t.Helper()
		_, err := f.h.ManualInteractionHandler().Run(f.ctx, contactID, repository.InteractionDirectionOutbound,
			accelerated.GetCurrentTime().UTC().Add(-time.Hour).Truncate(time.Second), "A message")
		require.NoError(t, err)
		window := f.contact(t, contactID).AwaitingReplyUntil
		require.NotNil(t, window, "the message awaits a reply")
		return window
	}

	t.Run("a message sent after the cadence change", func(t *testing.T) {
		// spec: MCP-041.clock-restored
		c := f.seed(t, factory.WithCadence("monthly"))
		_, err := f.h.ContactService().SkipCycle(f.ctx, c.ID)
		require.NoError(t, err)
		before := service.ContactClockOf(f.contact(t, c.ID))
		call := f.write(t, "update_contact", `"contact_id":"`+c.ID.String()+`","cadence":"weekly"`, &struct{}{})
		window := message(t, c.ID)
		require.Nil(t, f.contact(t, c.ID).LastSkippedAt)

		f.revert(t, call)
		contact := f.contact(t, c.ID)
		assert.Equal(t, before, service.ContactClockOf(contact), "the due date and the skip are back")
		assert.Equal(t, window, contact.AwaitingReplyUntil, "the window stays")
	})

	t.Run("a skip and a window before the cadence change", func(t *testing.T) {
		// spec: MCP-041.clock-restored, MCP-041.batch-whole
		c := f.seed(t, factory.WithCadence("monthly"))
		_, err := f.h.ContactService().SkipCycle(f.ctx, c.ID)
		require.NoError(t, err)
		window := message(t, c.ID)
		before := service.ContactClockOf(f.contact(t, c.ID))
		require.NotNil(t, before.LastSkippedAt, "the message left the skip in effect")
		contactID := `"contact_id":"` + c.ID.String() + `"`
		call := f.write(t, "batch", `"operations":[
			{"tool":"update_contact","arguments":{`+contactID+`,"cadence":"weekly"}},
			{"tool":"append_to_notepad","arguments":{`+contactID+`,"text":"Weekly now."}}
		]`, &struct{}{})

		f.revert(t, call)
		contact := f.contact(t, c.ID)
		assert.Equal(t, before, service.ContactClockOf(contact))
		assert.Equal(t, window, contact.AwaitingReplyUntil)
	})
}

// TestRevertOfALoggedConversationAndTheClock observes how reverting a logged
// conversation treats the contact's clock: a skip made since refuses it, and
// otherwise the clock is what the GUI's removal recomputes, recorded in the
// revert's call.
func TestRevertOfALoggedConversationAndTheClock(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	now := accelerated.GetCurrentTime().UTC().Truncate(time.Second)
	// seeded is a monthly contact Spencer last talked with two weeks ago.
	seeded := func(t *testing.T) uuid.UUID {
		t.Helper()
		c := f.seed(t, factory.WithCadence("monthly"))
		_, err := f.h.ManualInteractionHandler().Run(f.ctx, c.ID, repository.InteractionDirectionMutual, now.Add(-14*24*time.Hour), "Lunch")
		require.NoError(t, err)
		return c.ID
	}
	logConversation := func(t *testing.T, id uuid.UUID, at time.Time) string {
		t.Helper()
		return f.write(t, "log_interaction", `"contact_id":"`+id.String()+`","direction":"mutual","occurred_at":"`+at.Format(time.RFC3339)+`","description":"Coffee"`, &struct{}{})
	}

	t.Run("a skip made since", func(t *testing.T) {
		// spec: MCP-042.changed-since-refused, MCP-027.clock
		id := seeded(t)
		call := logConversation(t, id, now.Add(-3*time.Hour))
		_, err := f.h.ContactService().SkipCycle(f.ctx, id)
		require.NoError(t, err)
		message := f.refused(t, call)
		assert.Contains(t, message, "the interaction_clock of contact "+id.String())
		assert.NotNil(t, f.contact(t, id).LastSkippedAt, "Spencer's skip stays")
	})

	t.Run("a later conversation sets the date", func(t *testing.T) {
		// spec: MCP-041.interaction-side-effects
		id := seeded(t)
		call := logConversation(t, id, now.Add(-3*time.Hour))
		_, err := f.h.ManualInteractionHandler().Run(f.ctx, id, repository.InteractionDirectionMutual, now, "Dinner")
		require.NoError(t, err)
		before := f.contact(t, id)

		f.revert(t, call)
		after := f.contact(t, id)
		assert.Equal(t, service.ContactClockOf(before), service.ContactClockOf(after), "the later conversation still sets the due date")
		require.NotNil(t, after.LastContacted)
		assert.True(t, now.Equal(*after.LastContacted))
	})

	t.Run("the recomputed clock is recorded", func(t *testing.T) {
		// spec: MCP-041.recorded-as-a-call, MCP-041.result-names-changes
		id := seeded(t)
		before := service.ContactClockOf(f.contact(t, id))
		call := logConversation(t, id, now.Add(-3*time.Hour))
		moved := service.ContactClockOf(f.contact(t, id))
		require.NotEqual(t, before, moved, "the conversation moved the due date")

		got := f.revert(t, call)
		assert.Equal(t, before, service.ContactClockOf(f.contact(t, id)))
		var fields []string
		for _, ch := range got.Changes {
			fields = append(fields, ch.Entity+"/"+ch.Field)
		}
		assert.Contains(t, fields, "contact/clock", "the result names the recomputed clock")
		var recorded bool
		for _, ch := range f.LastCall(t).Changes {
			if ch.Entity == "contact" && ch.Field == "clock" && ch.EntityID == id {
				recorded = true
			}
		}
		assert.True(t, recorded, "the revert's call records the recomputed clock")
	})
}

// TestRevertOfSkipCycleAndUndoSkip observes reverting skip_cycle and undo_skip
// calls through revert_call, and refusal when the contact's clock changed since.
func TestRevertOfSkipCycleAndUndoSkip(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("reverting skip_cycle restores the pre-skip clock", func(t *testing.T) {
		// spec: MCP-044.clock-recorded-and-revertible, MCP-041.clock-restored
		c := f.seed(t, factory.WithCadence("monthly"))
		before := service.ContactClockOf(f.contact(t, c.ID))

		call := f.write(t, "skip_cycle", `"contact_id":"`+c.ID.String()+`"`, &struct{}{})
		afterSkip := service.ContactClockOf(f.contact(t, c.ID))
		require.NotEqual(t, before, afterSkip)
		require.NotNil(t, afterSkip.LastSkippedAt)

		f.revert(t, call)
		assert.Equal(t, before, service.ContactClockOf(f.contact(t, c.ID)))
	})

	t.Run("reverting undo_skip restores the skipped clock", func(t *testing.T) {
		// spec: MCP-044.clock-recorded-and-revertible, MCP-041.clock-restored
		c := f.seed(t, factory.WithCadence("monthly"))
		_, err := f.h.ContactService().SkipCycle(f.ctx, c.ID)
		require.NoError(t, err)
		skipped := service.ContactClockOf(f.contact(t, c.ID))
		require.NotNil(t, skipped.LastSkippedAt)

		call := f.write(t, "undo_skip", `"contact_id":"`+c.ID.String()+`"`, &struct{}{})
		assert.Nil(t, f.contact(t, c.ID).LastSkippedAt)

		f.revert(t, call)
		assert.Equal(t, skipped, service.ContactClockOf(f.contact(t, c.ID)))
	})

	t.Run("reverting skip_cycle is refused when the clock changed since", func(t *testing.T) {
		// spec: MCP-044.clock-recorded-and-revertible, MCP-042.changed-since-refused
		c := f.seed(t, factory.WithCadence("monthly"))
		call := f.write(t, "skip_cycle", `"contact_id":"`+c.ID.String()+`"`, &struct{}{})
		_, err := f.h.ContactService().UndoSkip(f.ctx, c.ID)
		require.NoError(t, err)

		message := f.refused(t, call)
		assert.Contains(t, message, "the clock of contact "+c.ID.String())
	})

	seedWindow := func(t *testing.T, id uuid.UUID, outbound, expiry time.Time) {
		t.Helper()
		repo := repository.NewContactRepository(f.h.Database().Queries)
		repo.SetPool(f.h.Database().Pool)
		require.NoError(t, repo.TestSeedContactCadenceFields(f.ctx, id, repository.TestCadenceSeed{
			LastOutreachAt:     &outbound,
			AwaitingReplyUntil: &expiry,
		}))
	}

	t.Run("reverting skip_cycle on an awaiting-reply contact with no follow-up task restores awaiting_reply_until", func(t *testing.T) {
		// spec: MCP-044.clock-recorded-and-revertible, MCP-041.clock-restored, MCP-027.clock
		c := f.seed(t, factory.WithCadence("monthly"))
		now := accelerated.GetCurrentTime()
		seedWindow(t, c.ID, now.Add(-time.Hour), cadence.Today(now).AddDate(0, 0, 7))

		before := f.contact(t, c.ID)
		require.NotNil(t, before.AwaitingReplyUntil)
		beforeClock := service.ContactClockOf(before)
		beforeWindow := service.UTCPtr(before.AwaitingReplyUntil)

		call := f.write(t, "skip_cycle", `"contact_id":"`+c.ID.String()+`"`, &struct{}{})
		afterSkip := f.contact(t, c.ID)
		assert.Nil(t, afterSkip.AwaitingReplyUntil, "skip_cycle clears awaiting_reply_until")

		f.revert(t, call)
		restored := f.contact(t, c.ID)
		assert.Equal(t, beforeClock, service.ContactClockOf(restored))
		assert.Equal(t, beforeWindow, service.UTCPtr(restored.AwaitingReplyUntil))
	})

	t.Run("reverting skip_cycle is refused when awaiting_reply_until changed since", func(t *testing.T) {
		// spec: MCP-044.clock-recorded-and-revertible, MCP-042.changed-since-refused
		c := f.seed(t, factory.WithCadence("monthly"))
		now := accelerated.GetCurrentTime()
		seedWindow(t, c.ID, now.Add(-2*time.Hour), cadence.Today(now).AddDate(0, 0, 7))

		call := f.write(t, "skip_cycle", `"contact_id":"`+c.ID.String()+`"`, &struct{}{})
		require.Nil(t, f.contact(t, c.ID).AwaitingReplyUntil)

		newWindow := cadence.Today(now).AddDate(0, 0, 5)
		tx, err := f.h.Database().Pool.Begin(f.ctx)
		require.NoError(t, err)
		_, err = f.h.ContactService().RestoreAwaitingReplyUntilTx(f.ctx, tx, c.ID, &newWindow)
		require.NoError(t, err)
		require.NoError(t, tx.Commit(f.ctx))

		message := f.refused(t, call)
		assert.Contains(t, message, "the awaiting_reply_until of contact "+c.ID.String())
	})

	t.Run("reverting skip_cycle that closed a pending follow-up reminder is refused", func(t *testing.T) {
		// spec: MCP-044.clock-recorded-and-revertible, MCP-041.clock-restored, MCP-027.clock
		c := f.seed(t, factory.WithCadence("monthly"))
		now := accelerated.GetCurrentTime()
		// Recording an outbound interaction opens both awaiting_reply_until and a pending follow-up task.
		_, err := f.h.ManualInteractionHandler().Run(f.ctx, c.ID, repository.InteractionDirectionOutbound, now.Add(-time.Hour), "Ping")
		require.NoError(t, err)

		call := f.write(t, "skip_cycle", `"contact_id":"`+c.ID.String()+`"`, &struct{}{})
		skippedClock := service.ContactClockOf(f.contact(t, c.ID))

		message := f.refused(t, call)
		assert.Contains(t, message, "follow-up reminder")
		assert.Contains(t, message, "undo_skip")
		assert.Equal(t, skippedClock, service.ContactClockOf(f.contact(t, c.ID)), "nothing changed on refusal")
	})
}
