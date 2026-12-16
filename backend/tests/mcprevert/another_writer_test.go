//go:build integration_testdb

package mcprevert

import (
	"testing"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createContact calls create_contact as the fixture's agent and returns the
// request id and the contact's id.
func (f *fixture) createContact(t *testing.T, fullName, email string) (string, uuid.UUID) {
	t.Helper()
	var created struct {
		ID uuid.UUID `json:"id"`
	}
	call := f.write(t, "create_contact", `"full_name":"`+fullName+`","methods":[{"type":"email","value":"`+email+`"}]`, &created)
	return call, created.ID
}

// participation reads the contact's effective participation as the contact
// page shows it.
func (f *fixture) participation(t *testing.T, id uuid.UUID) []repository.EffectiveParticipation {
	t.Helper()
	p, err := f.h.InteractionRepo().ListEffectiveParticipation(f.ctx, id)
	require.NoError(t, err)
	return p
}

// TestRevertKeepsAnInteractionSpencerLoggedAgain observes the sequence where
// Spencer logs in the GUI, within the dedup window, an interaction the agent
// logged: his log folds into the agent's row, so neither the agent's
// log_interaction nor the create_contact before it can be reverted.
func TestRevertKeepsAnInteractionSpencerLoggedAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	created, id := f.createContact(t, "Folded Person", "folded-"+uuid.NewString()[:8]+"@example.com")
	at := accelerated.GetCurrentTime().UTC().Truncate(time.Second).Add(-time.Hour)
	var logged struct {
		ID uuid.UUID `json:"id"`
	}
	call := f.write(t, "log_interaction", `"contact_id":"`+id.String()+`","direction":"mutual","occurred_at":"`+at.Format(time.RFC3339)+`","description":"Coffee"`, &logged)

	spencers, err := f.h.ManualInteractionHandler().Run(f.ctx, id, repository.InteractionDirectionMutual, at.Add(10*time.Minute), "Coffee downtown")
	require.NoError(t, err)
	// spec: ING-018.window-hit-folds
	assert.Equal(t, logged.ID, spencers.ID, "Spencer's log folds into the agent's row")
	assert.Equal(t, int32(1), spencers.FoldedLogs)
	require.Len(t, f.participation(t, id), 1, "one interaction for one event")

	// spec: MCP-042.changed-since-refused
	message := f.refused(t, call)
	assert.Contains(t, message, logged.ID.String())
	assert.Contains(t, message, "logged again")
	require.Len(t, f.participation(t, id), 1, "the interaction Spencer logged stays")

	// spec: MCP-042.created-row-holdings-refused
	message = f.refused(t, created)
	assert.Contains(t, message, id.String())
	assert.Contains(t, message, "gained interactions")
	f.contact(t, id)
}

// TestRevertKeepsAnInteractionAnotherAgentLogged observes the same sequence
// with another agent's log_interaction in place of Spencer's GUI log. An
// agent's log carries its call's source_ref, so it writes a row of its own:
// the revert removes only the reverting agent's row.
func TestRevertKeepsAnInteractionAnotherAgentLogged(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	created, id := f.createContact(t, "Shared Person", "shared-"+uuid.NewString()[:8]+"@example.com")
	at := accelerated.GetCurrentTime().UTC().Truncate(time.Second).Add(-time.Hour)
	var mine, theirs struct {
		ID uuid.UUID `json:"id"`
	}
	call := f.write(t, "log_interaction", `"contact_id":"`+id.String()+`","direction":"mutual","occurred_at":"`+at.Format(time.RFC3339)+`","description":"Coffee"`, &mine)
	other := f.srv.Agent(t, "crm:read", "crm:write").Client(t)
	write(t, other, "log_interaction", uuid.NewString(), `"contact_id":"`+id.String()+`","direction":"mutual","occurred_at":"`+at.Add(10*time.Minute).Format(time.RFC3339)+`","description":"Coffee downtown"`, &theirs)
	require.NotEqual(t, mine.ID, theirs.ID)

	// spec: MCP-041.created-rows-removed
	got := f.revert(t, call)
	var removed []uuid.UUID
	for _, ch := range got.Changes {
		if ch.Entity == "interaction" && ch.Removed {
			removed = append(removed, ch.ID)
		}
	}
	assert.Equal(t, []uuid.UUID{mine.ID}, removed)
	left := f.participation(t, id)
	require.Len(t, left, 1, "the other agent's interaction stays")
	require.Len(t, left[0].Members, 1)
	assert.Equal(t, theirs.ID, left[0].Members[0].ObservationID)

	// spec: MCP-042.created-row-holdings-refused
	message := f.refused(t, created)
	assert.Contains(t, message, "gained interactions")
	f.contact(t, id)
}

// TestRevertNamesARemovalFromAMeeting observes that a contact the agent
// created, which Spencer then logged a meeting with and removed from it, is
// kept, and that the refusal names the removal rather than facts, which
// list_facts would not show.
func TestRevertNamesARemovalFromAMeeting(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	created, id := f.createContact(t, "Removed Person", "removed-"+uuid.NewString()[:8]+"@example.com")
	meeting, err := f.h.ManualInteractionHandler().Run(f.ctx, id, repository.InteractionDirectionMutual, accelerated.GetCurrentTime().Add(-time.Hour), "Team meeting")
	require.NoError(t, err)
	require.NotNil(t, meeting.InteractionNodeID)
	require.NoError(t, f.h.InteractionCorrectionService().Remove(f.ctx, service.InteractionRemovalRequest{
		InteractionID: *meeting.InteractionNodeID,
		ContactIDs:    []uuid.UUID{id},
		Reason:        service.RemovalReasonDidNotAttend,
	}))
	require.Empty(t, f.participation(t, id))

	// spec: MCP-042.created-row-holdings-refused
	message := f.refused(t, created)
	assert.Contains(t, message, id.String())
	assert.Contains(t, message, "was removed from an interaction")
	assert.NotContains(t, message, "facts")
	f.contact(t, id)
}

// TestALogAfterARemovalIsNotFoldedIntoIt observes that a log within the
// dedup window of an interaction a correction removed writes an interaction
// of its own, which the contact page shows, whether a revert or Spencer's
// removal removed the earlier one.
func TestALogAfterARemovalIsNotFoldedIntoIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	at := accelerated.GetCurrentTime().UTC().Truncate(time.Second).Add(-time.Hour)

	t.Run("after a revert", func(t *testing.T) {
		// spec: ING-018.window-skips-excluded
		c := f.seed(t)
		var logged struct {
			ID uuid.UUID `json:"id"`
		}
		call := f.write(t, "log_interaction", `"contact_id":"`+c.ID.String()+`","direction":"mutual","occurred_at":"`+at.Format(time.RFC3339)+`","description":"Coffee"`, &logged)
		f.revert(t, call)
		spencers, err := f.h.ManualInteractionHandler().Run(f.ctx, c.ID, repository.InteractionDirectionMutual, at.Add(10*time.Minute), "Coffee downtown")
		require.NoError(t, err)
		assert.NotEqual(t, logged.ID, spencers.ID)
		left := f.participation(t, c.ID)
		require.Len(t, left, 1, "Spencer's log shows")
		assert.Equal(t, spencers.ID, left[0].Members[0].ObservationID)
	})

	t.Run("after Spencer's removal", func(t *testing.T) {
		// spec: ING-018.window-skips-excluded
		c := f.seed(t)
		first, err := f.h.ManualInteractionHandler().Run(f.ctx, c.ID, repository.InteractionDirectionMutual, at, "Lunch")
		require.NoError(t, err)
		require.NotNil(t, first.InteractionNodeID)
		require.NoError(t, f.h.InteractionCorrectionService().Remove(f.ctx, service.InteractionRemovalRequest{
			InteractionID: *first.InteractionNodeID,
			Everyone:      true,
			Reason:        service.RemovalReasonDidNotHappen,
		}))
		again, err := f.h.ManualInteractionHandler().Run(f.ctx, c.ID, repository.InteractionDirectionMutual, at.Add(10*time.Minute), "Lunch, logged again")
		require.NoError(t, err)
		assert.NotEqual(t, first.ID, again.ID)
		require.Len(t, f.participation(t, c.ID), 1, "the second log shows")
	})
}
