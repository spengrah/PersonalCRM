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

// TestRevertOfABatchThatChangedTheCadenceAndLoggedAConversation reverts a
// batch whose logged conversation moved the clock its cadence change left:
// the batch's own clock is compared, and the clock before the batch comes
// back.
func TestRevertOfABatchThatChangedTheCadenceAndLoggedAConversation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t, factory.WithCadence("monthly"))
	// Spencer logged the previous conversation two weeks ago.
	_, err := f.h.ManualInteractionHandler().Run(f.ctx, c.ID, repository.InteractionDirectionMutual,
		accelerated.GetCurrentTime().UTC().Add(-14*24*time.Hour).Truncate(time.Second), "Lunch")
	require.NoError(t, err)
	before := service.ContactClockOf(f.contact(t, c.ID))
	contactID := `"contact_id":"` + c.ID.String() + `"`
	call := f.write(t, "batch", `"operations":[
		{"tool":"update_contact","arguments":{`+contactID+`,"cadence":"weekly"}},
		{"tool":"log_interaction","arguments":{`+contactID+`,"direction":"mutual","description":"Coffee"}}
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
	assert.Equal(t, []string{"contact/clock", "interaction/row"}, logged, "the clock the conversation moved comes before the interaction")

	// spec: MCP-041.batch-whole, MCP-041.clock-restored
	f.revert(t, call)
	contact := f.contact(t, c.ID)
	require.NotNil(t, contact.Cadence)
	assert.Equal(t, "monthly", *contact.Cadence)
	assert.Equal(t, before, service.ContactClockOf(contact))
}

// TestRevertRefusesACadenceChangeAfterAnAwaitedMessage observes that a
// message awaiting a reply, logged after a cadence change, refuses the
// revert, which would otherwise end its window by restoring a skip.
func TestRevertRefusesACadenceChangeAfterAnAwaitedMessage(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t, factory.WithCadence("monthly"))
	_, err := f.h.ContactService().SkipCycle(f.ctx, c.ID)
	require.NoError(t, err)
	call := f.write(t, "update_contact", `"contact_id":"`+c.ID.String()+`","cadence":"weekly"`, &struct{}{})
	_, err = f.h.ManualInteractionHandler().Run(f.ctx, c.ID, repository.InteractionDirectionOutbound,
		accelerated.GetCurrentTime().UTC().Add(-time.Hour).Truncate(time.Second), "A message")
	require.NoError(t, err)
	window := f.contact(t, c.ID).AwaitingReplyUntil
	require.NotNil(t, window, "the message awaits a reply")

	// spec: MCP-042.changed-since-refused
	message := f.refused(t, call)
	assert.Contains(t, message, "the clock of contact "+c.ID.String())
	assert.Equal(t, window, f.contact(t, c.ID).AwaitingReplyUntil, "the window stays")
}
