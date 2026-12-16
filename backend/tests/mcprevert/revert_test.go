//go:build integration_testdb

package mcprevert

import (
	"encoding/json"
	"math/rand/v2"
	"strconv"
	"testing"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcprevert"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRevertRestoresAMailingAddressField reverts the staging mistake that
// motivated revert_call: a city written into an empty state line, which no
// write tool can clear. The revert is itself a call whose change rows say
// what it restored.
func TestRevertRestoresAMailingAddressField(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	h, err := f.deps.Contacts.Households.CreateHousehold(f.ctx, service.HouseholdInput{
		EnvelopeName: "The Example Household", ContactIDs: []uuid.UUID{c.ID},
		Address: service.Address{Address1: "1 Main St", City: "Springfield"},
	})
	require.NoError(t, err)

	mistake := f.write(t, "set_mailing_address", `"contact_id":"`+c.ID.String()+`","state":"Springfield"`, &struct{}{})
	require.Equal(t, "Springfield", f.household(t, h.ID).Address.State)

	// spec: MCP-041.values-restored, MCP-041.result-names-changes
	got := f.revert(t, mistake)
	assert.Equal(t, "set_mailing_address", got.Tool)
	require.Len(t, got.Changes, 1)
	assert.Equal(t, "household", got.Changes[0].Entity)
	assert.Equal(t, h.ID, got.Changes[0].ID)
	assert.Equal(t, "state", got.Changes[0].Field)
	stored := f.household(t, h.ID)
	assert.Empty(t, stored.Address.State, "the state line is empty again")
	assert.Equal(t, "Springfield", stored.Address.City, "a value the write left alone stays")

	// spec: MCP-041.recorded-as-a-call
	call := f.LastCall(t)
	assert.Equal(t, "revert_call", call.Tool)
	assert.Equal(t, "ok", call.Outcome)
	require.Len(t, call.Changes, 1)
	assert.Equal(t, mcptest.Change{Entity: "household", EntityID: h.ID, Field: "state", Previous: "Springfield", Current: ""}, call.Changes[0])
	calls, err := f.srv.Calls().ListCalls(f.ctx, repository.MCPCallFilter{AgentID: &f.AgentID, Tool: ptr("revert_call"), Limit: 10})
	require.NoError(t, err)
	require.Len(t, calls, 1)
	original := f.originalCall(t, mistake)
	require.NotNil(t, calls[0].Reverts)
	assert.Equal(t, original, *calls[0].Reverts, "the revert names the call it reverted")
}

// originalCall is the id of the agent's ok call that owns requestID.
func (f *fixture) originalCall(t *testing.T, requestID string) uuid.UUID {
	t.Helper()
	calls, err := f.srv.Calls().ListCalls(f.ctx, repository.MCPCallFilter{AgentID: &f.AgentID, Outcome: ptr("ok"), Limit: 25})
	require.NoError(t, err)
	for _, c := range calls {
		if c.RequestID != nil && *c.RequestID == requestID {
			return c.ID
		}
	}
	require.FailNow(t, "no ok call owns the request id")
	return uuid.Nil
}

// TestRevertRemovesAnAddedNote reverts add_note: the note is deleted, as a
// note with no soft-delete column is.
func TestRevertRemovesAnAddedNote(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	var note struct {
		ID uuid.UUID `json:"id"`
	}
	added := f.write(t, "add_note", `"contact_id":"`+c.ID.String()+`","text":"Met at the conference"`, &note)

	// spec: MCP-041.created-rows-removed, MCP-041.result-names-changes
	got := f.revert(t, added)
	require.Len(t, got.Changes, 1)
	assert.Equal(t, "note", got.Changes[0].Entity)
	assert.Equal(t, note.ID, got.Changes[0].ID)
	assert.True(t, got.Changes[0].Removed)
	_, err := f.deps.Notes.GetNote(f.ctx, note.ID)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

// TestRevertRemovesALoggedInteraction reverts log_interaction through the
// GUI's removal, which recomputes the contact's cadence fields from what
// participation is left.
func TestRevertRemovesALoggedInteraction(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t, factory.WithCadence("monthly"))
	// Spencer logged an earlier conversation in the GUI, then a message that
	// awaits a reply.
	now := accelerated.GetCurrentTime().UTC().Truncate(time.Second)
	earlier := now.Add(-48 * time.Hour)
	_, err := f.h.ManualInteractionHandler().Run(f.ctx, c.ID, repository.InteractionDirectionMutual, earlier, "Lunch")
	require.NoError(t, err)
	_, err = f.h.ManualInteractionHandler().Run(f.ctx, c.ID, repository.InteractionDirectionOutbound, now.Add(-time.Hour), "A message")
	require.NoError(t, err)
	before := repository.ContactCadenceFieldsFromContact(f.contact(t, c.ID))
	require.NotNil(t, before.LastContacted)
	tasks := repository.NewContactTaskRepository(f.h.Database().Queries)
	followUp, err := tasks.FindPendingFollowUp(f.ctx, c.ID)
	require.NoError(t, err)
	require.NotNil(t, followUp, "the earlier message awaits a reply")

	var logged struct {
		ID uuid.UUID `json:"id"`
	}
	call := f.write(t, "log_interaction", `"contact_id":"`+c.ID.String()+`","direction":"mutual","description":"Coffee"`, &logged)
	require.NotNil(t, f.contact(t, c.ID).LastContacted, "the logged interaction set last contacted")
	_, err = tasks.FindPendingFollowUp(f.ctx, c.ID)
	require.ErrorIs(t, err, db.ErrNotFound, "the logged conversation answered the follow-up")

	// spec: MCP-041.created-rows-removed, MCP-041.interaction-side-effects
	got := f.revert(t, call)
	var removed []uuid.UUID
	for _, ch := range got.Changes {
		if ch.Entity == "interaction" && ch.Removed {
			removed = append(removed, ch.ID)
		}
	}
	assert.Equal(t, []uuid.UUID{logged.ID}, removed)
	after := repository.ContactCadenceFieldsFromContact(f.contact(t, c.ID))
	require.NotNil(t, after.LastContacted)
	assert.True(t, earlier.Equal(*after.LastContacted), "last contacted is the earlier conversation again")
	assert.Equal(t, before, after)
	participation, err := f.h.InteractionRepo().ListEffectiveParticipation(f.ctx, c.ID)
	require.NoError(t, err)
	require.Len(t, participation, 2, "only the earlier conversation and message remain")
	// spec: MCP-041.interaction-side-effects, MCP-027.creations
	var corrections []mcptest.Change
	for _, ch := range f.LastCall(t).Changes {
		if ch.Entity == "assertion" && ch.Field == "row" {
			corrections = append(corrections, ch)
		}
	}
	require.NotEmpty(t, corrections, "the revert records the correction assertions its removal wrote")
	for _, ch := range corrections {
		assert.Equal(t, "removed_for_everyone", ch.Current.(map[string]any)["predicate_key"])
	}
	restored, err := tasks.FindPendingFollowUp(f.ctx, c.ID)
	require.NoError(t, err)
	require.NotNil(t, restored, "the follow-up awaits a reply again")
	assert.Equal(t, followUp.Metadata["due_date"], restored.Metadata["due_date"])
}

// TestRevertRemovesAnAddedContactMethod reverts add_contact_method.
func TestRevertRemovesAnAddedContactMethod(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	methodsBefore := len(f.contact(t, c.ID).Methods)
	var added struct {
		Outcome string `json:"outcome"`
		Method  struct {
			ID uuid.UUID `json:"id"`
		} `json:"method"`
	}
	call := f.write(t, "add_contact_method", `"contact_id":"`+c.ID.String()+`","type":"email","value":"revert-`+uuid.NewString()[:8]+`@example.com"`, &added)
	require.Equal(t, service.MethodOutcomeCreated, added.Outcome)

	// spec: MCP-041.created-rows-removed
	got := f.revert(t, call)
	require.NotEmpty(t, got.Changes)
	assert.Equal(t, "contact_method", got.Changes[0].Entity)
	assert.Equal(t, added.Method.ID, got.Changes[0].ID)
	assert.True(t, got.Changes[0].Removed)
	stored := f.contact(t, c.ID)
	assert.Len(t, stored.Methods, methodsBefore)
	for _, m := range stored.Methods {
		assert.NotEqual(t, added.Method.ID, m.ID)
	}
}

// TestRevertEndsAnAssertedFact reverts assert_fact on a predicate that holds
// several values: the fact is retracted, not deleted.
func TestRevertEndsAnAssertedFact(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	var fact struct {
		ID     uuid.UUID `json:"id"`
		Status string    `json:"status"`
	}
	call := f.write(t, "assert_fact", `"contact_id":"`+c.ID.String()+`","predicate":"interested_in","label":"Sailing"`, &fact)
	require.Equal(t, repository.AssertionStatusAccepted, fact.Status)

	// spec: MCP-041.facts-ended
	got := f.revert(t, call)
	require.Len(t, got.Changes, 1)
	assert.Equal(t, "assertion", got.Changes[0].Entity)
	assert.Equal(t, fact.ID, got.Changes[0].ID)
	assert.Equal(t, "state", got.Changes[0].Field)
	stored, err := repository.NewAssertionRepository(f.h.Database().Queries).GetAssertion(f.ctx, fact.ID)
	require.NoError(t, err)
	assert.Equal(t, repository.AssertionStatusRetracted, stored.Status)
}

// TestRevertRefusesAFactWriteThatChangedAnExistingFact observes that a
// write that changed a fact that existed before it is not reverted, and the
// fact is left as the write left it: a supersession, a corroboration, a
// proposal an assert_fact promoted, and a fact a contact merge moved.
func TestRevertRefusesAFactWriteThatChangedAnExistingFact(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	type fact struct {
		ID     uuid.UUID `json:"id"`
		Status string    `json:"status"`
	}
	assertions := repository.NewAssertionRepository(f.h.Database().Queries)
	status := func(t *testing.T, id uuid.UUID) string {
		t.Helper()
		a, err := assertions.GetAssertion(f.ctx, id)
		require.NoError(t, err)
		return a.Status
	}
	jobTitle := func(c uuid.UUID, value string) string {
		return `"contact_id":"` + c.String() + `","predicate":"job_title","value":"` + value + `"`
	}

	t.Run("a supersession", func(t *testing.T) {
		// spec: MCP-042.existing-facts-refused
		c := f.seed(t)
		var first, second fact
		f.write(t, "assert_fact", jobTitle(c.ID, "Engineer"), &first)
		call := f.write(t, "assert_fact", jobTitle(c.ID, "Manager"), &second)
		message := f.refused(t, call)
		assert.Contains(t, message, first.ID.String())
		assert.Contains(t, message, "assert_fact")
		assert.Equal(t, repository.AssertionStatusSuperseded, status(t, first.ID))
		assert.Equal(t, repository.AssertionStatusAccepted, status(t, second.ID), "nothing was reverted")
	})

	t.Run("a corroboration retracts nothing", func(t *testing.T) {
		// spec: MCP-042.nothing-to-revert-refused
		c := f.seed(t)
		var first, again fact
		f.write(t, "assert_fact", jobTitle(c.ID, "Engineer"), &first)
		call := f.write(t, "assert_fact", jobTitle(c.ID, "Engineer"), &again)
		require.Equal(t, first.ID, again.ID, "the write corroborated the stored fact")
		f.refused(t, call)
		assert.Equal(t, repository.AssertionStatusAccepted, status(t, first.ID))
	})

	t.Run("a proposal an assert_fact promoted", func(t *testing.T) {
		// spec: MCP-042.existing-facts-refused
		c := f.seed(t)
		value := "Engineer"
		proposal, err := f.deps.Assert.Assert(f.ctx, service.AssertRequest{
			SubjectNodeID: c.ID, PredicateKey: "job_title", ValueText: &value, Confidence: 90, ForceConfirm: true,
			Locators: []service.ProvenanceLocator{{SourceKind: repository.SourceKindUser, SourceID: "user:" + uuid.NewString(), ProducerKind: repository.ProducerKindUser}},
		})
		require.NoError(t, err)
		require.Equal(t, repository.AssertionStatusProposed, proposal.Status)
		var got fact
		call := f.write(t, "assert_fact", jobTitle(c.ID, value), &got)
		require.Equal(t, proposal.ID, got.ID, "the write corroborated the proposal")
		require.Equal(t, repository.AssertionStatusAccepted, status(t, proposal.ID))
		message := f.refused(t, call)
		assert.Contains(t, message, proposal.ID.String())
		assert.Equal(t, repository.AssertionStatusAccepted, status(t, proposal.ID), "a proposal the agent neither created nor reviewed stays")
	})

	t.Run("a fact a merge moved to another contact", func(t *testing.T) {
		// spec: MCP-042.changed-since-refused
		source, target := f.seed(t), f.seed(t)
		var got fact
		call := f.write(t, "assert_fact", `"contact_id":"`+source.ID.String()+`","predicate":"interested_in","label":"Sailing"`, &got)
		_, err := f.h.ContactService().MergeContacts(f.ctx, service.MergeContactsRequest{SourceContactID: source.ID, TargetContactID: target.ID})
		require.NoError(t, err)
		moved, err := assertions.GetAssertion(f.ctx, got.ID)
		require.NoError(t, err)
		require.Equal(t, target.ID, moved.SubjectNodeID, "the merge moved the fact in place")
		message := f.refused(t, call)
		assert.Contains(t, message, got.ID.String())
		assert.Equal(t, repository.AssertionStatusAccepted, status(t, got.ID))
	})
}

// TestRevertRevertsABatchWhole reverts a batch's operations together.
func TestRevertRevertsABatchWhole(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	name := c.FullName
	var out struct {
		Results []struct {
			ID     uuid.UUID `json:"id"`
			Method struct {
				ID uuid.UUID `json:"id"`
			} `json:"method"`
		} `json:"results"`
	}
	contactID := `"contact_id":"` + c.ID.String() + `"`
	call := f.write(t, "batch", `"operations":[
		{"tool":"add_note","arguments":{`+contactID+`,"text":"From the batch"}},
		{"tool":"add_contact_method","arguments":{`+contactID+`,"type":"email","value":"batch-`+uuid.NewString()[:8]+`@example.com"}},
		{"tool":"update_contact","arguments":{`+contactID+`,"full_name":"A Wrong Name","cadence":"weekly"}}
	]`, &out)
	require.Len(t, out.Results, 3)
	require.Equal(t, "A Wrong Name", f.contact(t, c.ID).FullName)

	// spec: MCP-041.batch-whole, MCP-041.values-restored
	got := f.revert(t, call)
	assert.Equal(t, "batch", got.Tool)
	stored := f.contact(t, c.ID)
	assert.Equal(t, name, stored.FullName)
	assert.Nil(t, stored.Cadence, "a cadence that was unset is unset again")
	_, err := f.deps.Notes.GetNote(f.ctx, out.Results[0].ID)
	assert.ErrorIs(t, err, db.ErrNotFound)
	for _, m := range stored.Methods {
		assert.NotEqual(t, out.Results[1].Method.ID, m.ID)
	}
}

// TestRevertRefusesWhenARowChangedSince observes that a revert changes
// nothing, a batch's other operations included, when a row the write changed
// was changed since, and names the row.
func TestRevertRefusesWhenARowChangedSince(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	h, err := f.deps.Contacts.Households.CreateHousehold(f.ctx, service.HouseholdInput{
		EnvelopeName: "The Example Household", ContactIDs: []uuid.UUID{c.ID},
		Address: service.Address{Address1: "1 Main St", City: "Springfield"},
	})
	require.NoError(t, err)
	var out struct {
		Results []struct {
			ID uuid.UUID `json:"id"`
		} `json:"results"`
	}
	contactID := `"contact_id":"` + c.ID.String() + `"`
	call := f.write(t, "batch", `"operations":[
		{"tool":"add_note","arguments":{`+contactID+`,"text":"From the batch"}},
		{"tool":"set_mailing_address","arguments":{`+contactID+`,"state":"IL"}}
	]`, &out)

	// Spencer corrects the state line in the household editor.
	_, err = f.deps.Contacts.Households.UpdateHousehold(f.ctx, h.ID, service.HouseholdInput{
		EnvelopeName: "The Example Household", ContactIDs: []uuid.UUID{c.ID},
		Address: service.Address{Address1: "1 Main St", City: "Springfield", State: "Illinois"},
	})
	require.NoError(t, err)

	// spec: MCP-042.changed-since-refused
	message := f.refused(t, call)
	assert.Contains(t, message, h.ID.String())
	assert.Contains(t, message, "state")
	assert.Equal(t, "Illinois", f.household(t, h.ID).Address.State)
	_, err = f.deps.Notes.GetNote(f.ctx, out.Results[0].ID)
	assert.NoError(t, err, "the batch's note was not removed")
	call2 := f.LastCall(t)
	assert.Equal(t, "tool_error", call2.Outcome)
	assert.Empty(t, call2.Changes)
}

// TestRevertRefusesAnotherAgentsCall observes that an agent can name only
// its own writes.
func TestRevertRefusesAnotherAgentsCall(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	other := f.srv.Agent(t, "crm:read", "crm:write").Client(t)
	requestID := uuid.NewString()
	var note struct {
		ID uuid.UUID `json:"id"`
	}
	write(t, other, "add_note", requestID, `"contact_id":"`+c.ID.String()+`","text":"The other agent's note"`, &note)

	// spec: MCP-042.unknown-or-other-agent-refused
	message := f.refused(t, requestID)
	assert.Contains(t, message, "No write of yours")
	_, err := f.deps.Notes.GetNote(f.ctx, note.ID)
	assert.NoError(t, err)
	f.refused(t, uuid.NewString())
}

// TestRevertRefusesAReadCall observes that a request id the agent gave a
// read names nothing to revert.
func TestRevertRefusesAReadCall(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	requestID := uuid.NewString()
	// A read takes no request id, so the call is malformed and recorded with
	// the id it carried.
	_, _ = f.Do(f.ctx, "get_contact", `{"intent":"look","request_id":"`+requestID+`","contact_id":"`+c.ID.String()+`"}`)
	require.Equal(t, "get_contact", f.LastCall(t).Tool)

	// spec: MCP-042.read-refused
	message := f.refused(t, requestID)
	assert.Contains(t, message, "a read")
	assert.Contains(t, message, "Give the request_id of the write")
}

// TestRevertRefusesAFailedCall observes that a write that failed, and so
// claimed its request id for nothing, is not reverted.
func TestRevertRefusesAFailedCall(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	requestID := uuid.NewString()
	f.Refused(t, "add_note", `{"intent":"note","request_id":"`+requestID+`","contact_id":"`+uuid.NewString()+`","text":"lost"}`)

	// spec: MCP-042.failed-refused
	message := f.refused(t, requestID)
	assert.Contains(t, message, "failed")
	assert.Contains(t, message, "Give the request_id of a write of yours that succeeded")
}

// TestRevertRefusesASecondRevert observes that a call is reverted once, and
// that a revert is never reverted.
func TestRevertRefusesASecondRevert(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	added := f.write(t, "add_note", `"contact_id":"`+c.ID.String()+`","text":"Once"`, &struct{}{})
	revertID := uuid.NewString()
	f.OK(t, "revert_call", `{"intent":"undo","request_id":"`+revertID+`","target_request_id":"`+added+`"}`, &reverted{})

	t.Run("a second revert", func(t *testing.T) {
		// spec: MCP-042.already-reverted-refused
		message := f.refused(t, added)
		assert.Contains(t, message, "already reverted")
	})

	t.Run("a revert of the revert", func(t *testing.T) {
		// spec: MCP-042.not-revertible-refused
		message := f.refused(t, revertID)
		assert.Contains(t, message, "revert_call calls cannot be reverted")
	})
}

// TestRevertRefusesResearch observes that a submit_research call is not
// reverted, even by an agent whose grants changed so it may revert.
func TestRevertRefusesResearch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	researcher := f.srv.Agent(t, "research:submit")
	session := researcher.Client(t)
	requestID := uuid.NewString()
	email := "research-" + uuid.NewString()[:8] + "@example.com"
	session.OK(t, "submit_research", `{"intent":"research","request_id":"`+requestID+`","person":{"name":"Research Person","emails":["`+email+`"]}}`, &struct{}{})
	require.NoError(t, f.srv.Calls().SetGrants(f.ctx, researcher.ID, []string{"crm:read", "crm:write"}))

	// spec: MCP-027.creations
	calls, err := f.srv.Calls().ListCalls(f.ctx, repository.MCPCallFilter{AgentID: &researcher.ID, Tool: ptr("submit_research"), Limit: 1})
	require.NoError(t, err)
	require.Len(t, calls, 1)
	detail, err := f.srv.Calls().GetCall(f.ctx, calls[0].ID)
	require.NoError(t, err)
	require.Len(t, detail.Changes, 2, "the created contact and its method")
	assert.Equal(t, "contact", detail.Changes[0].Entity)
	assert.Equal(t, "row", detail.Changes[0].Field)
	assert.Equal(t, "contact_method", detail.Changes[1].Entity)

	t.Run("a matched contact's method and the note", func(t *testing.T) {
		// spec: MCP-027.creations
		require.NoError(t, f.srv.Calls().SetGrants(f.ctx, researcher.ID, []string{"research:submit"}))
		defer func() {
			require.NoError(t, f.srv.Calls().SetGrants(f.ctx, researcher.ID, []string{"crm:read", "crm:write"}))
		}()
		var got struct {
			Status string `json:"status"`
		}
		session.OK(t, "submit_research", `{"intent":"research","request_id":"`+uuid.NewString()+`","person":{"name":"Research Person","emails":["`+email+`"],"phones":["+1 415 555 `+strconv.Itoa(1000+rand.IntN(8999))+`"]},"note":"Met at a conference."}`, &got)
		assert.Equal(t, "received", got.Status, "the response is unchanged")
		calls, err := f.srv.Calls().ListCalls(f.ctx, repository.MCPCallFilter{AgentID: &researcher.ID, Tool: ptr("submit_research"), Limit: 1})
		require.NoError(t, err)
		detail, err := f.srv.Calls().GetCall(f.ctx, calls[0].ID)
		require.NoError(t, err)
		var entities []string
		for _, ch := range detail.Changes {
			assert.Equal(t, "row", ch.Field)
			entities = append(entities, ch.Entity)
		}
		assert.Equal(t, []string{"contact_method", "note"}, entities, "the phone the matched contact lacked and the note")
	})

	t.Run("alone", func(t *testing.T) {
		// spec: MCP-042.not-revertible-refused
		message := session.Refused(t, "revert_call", revertArgs(requestID))
		assert.Contains(t, message, "submit_research calls cannot be reverted")
	})

	t.Run("in a batch", func(t *testing.T) {
		// spec: MCP-042.not-revertible-refused
		batchID := uuid.NewString()
		require.NoError(t, f.srv.Calls().SetGrants(f.ctx, researcher.ID, []string{"research:submit"}))
		session.OK(t, "batch", `{"intent":"research","request_id":"`+batchID+`","operations":[{"tool":"submit_research","arguments":{"person":{"name":"Batch Person","emails":["batch-`+uuid.NewString()[:8]+`@example.com"]}}}]}`, &struct{}{})
		require.NoError(t, f.srv.Calls().SetGrants(f.ctx, researcher.ID, []string{"crm:read", "crm:write"}))
		message := session.Refused(t, "revert_call", revertArgs(batchID))
		assert.Contains(t, message, "submit_research calls cannot be reverted")
	})
}

// TestRevertRefusesACallMadeBeforeCreationsWereRecorded observes that a
// call whose row predates the recording of created rows is refused.
func TestRevertRefusesACallMadeBeforeCreationsWereRecorded(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	var note struct {
		ID uuid.UUID `json:"id"`
	}
	added := f.write(t, "add_note", `"contact_id":"`+c.ID.String()+`","text":"Old"`, &note)

	// spec: MCP-027.creations-recorded-flag
	written, err := f.srv.Calls().GetCall(f.ctx, f.originalCall(t, added))
	require.NoError(t, err)
	assert.True(t, written.Call.RecordsCreations, "a call written now says its change rows record what it created")
	require.NoError(t, db.New(f.h.Database().Pool).TestMarkMCPCallBeforeCreationsRecorded(f.ctx, f.originalCall(t, added)))

	// spec: MCP-042.before-recording-refused, MCP-027.creations-recorded-flag
	message := f.refused(t, added)
	assert.Contains(t, message, "before revert_call existed")
	_, err = f.deps.Notes.GetNote(f.ctx, note.ID)
	assert.NoError(t, err)
}

// TestBatchRefusesRevertCall observes that a batch may not hold revert_call.
func TestBatchRefusesRevertCall(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// spec: MCP-035.no-reads-no-nesting
	_, err := f.Do(f.ctx, "batch", `{"intent":"undo","request_id":"`+uuid.NewString()+`","operations":[{"tool":"revert_call","arguments":{"target_request_id":"x"}}]}`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a write tool you can batch")
}

// TestRevertOfAProposalReview observes ruling (2) and (3): an acceptance
// that replaced nothing is retracted, and a rejection, which the knowledge
// store cannot undo, is refused.
func TestRevertOfAProposalReview(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	propose := func(t *testing.T, value string) uuid.UUID {
		t.Helper()
		a, err := f.deps.Assert.Assert(f.ctx, service.AssertRequest{
			SubjectNodeID: c.ID, PredicateKey: "job_title", ValueText: &value, Confidence: 90, ForceConfirm: true,
			Locators: []service.ProvenanceLocator{{SourceKind: repository.SourceKindUser, SourceID: "user:" + uuid.NewString(), ProducerKind: repository.ProducerKindUser}},
		})
		require.NoError(t, err)
		require.Equal(t, repository.AssertionStatusProposed, a.Status)
		return a.ID
	}
	status := func(t *testing.T, id uuid.UUID) string {
		t.Helper()
		a, err := repository.NewAssertionRepository(f.h.Database().Queries).GetAssertion(f.ctx, id)
		require.NoError(t, err)
		return a.Status
	}

	t.Run("an acceptance that replaced nothing", func(t *testing.T) {
		// spec: MCP-041.facts-ended
		id := propose(t, "Engineer")
		call := f.write(t, "review_proposal", `"proposal_id":"`+id.String()+`","accept":true,"replaces":[]`, &struct{}{})
		require.Equal(t, repository.AssertionStatusAccepted, status(t, id))
		// spec: MCP-027.reviewed
		var reviewed []mcptest.Change
		for _, c := range f.LastCall(t).Changes {
			if c.Field == "reviewed" {
				reviewed = append(reviewed, c)
			}
		}
		require.Len(t, reviewed, 1)
		assert.Equal(t, id, reviewed[0].EntityID)
		assert.Equal(t, c.ID.String(), reviewed[0].Current.(map[string]any)["subject_node_id"])
		assert.Equal(t, repository.AssertionStatusAccepted, reviewed[0].Current.(map[string]any)["status"])
		f.revert(t, call)
		assert.Equal(t, repository.AssertionStatusRetracted, status(t, id))
	})

	t.Run("a rejection", func(t *testing.T) {
		// spec: MCP-042.existing-facts-refused
		id := propose(t, "Manager")
		call := f.write(t, "review_proposal", `"proposal_id":"`+id.String()+`","accept":false`, &struct{}{})
		f.refused(t, call)
		assert.Equal(t, repository.AssertionStatusRejected, status(t, id))
	})

	t.Run("an acceptance that replaced a current fact", func(t *testing.T) {
		// spec: MCP-042.existing-facts-refused
		other := f.seed(t)
		value := "Engineer"
		current, err := f.deps.Assert.Assert(f.ctx, service.AssertRequest{
			SubjectNodeID: other.ID, PredicateKey: "job_title", ValueText: &value, Confidence: 90,
			Locators: []service.ProvenanceLocator{{SourceKind: repository.SourceKindUser, SourceID: "user:" + uuid.NewString(), ProducerKind: repository.ProducerKindUser}},
		})
		require.NoError(t, err)
		require.Equal(t, repository.AssertionStatusAccepted, current.Status)
		next := "Director"
		proposal, err := f.deps.Assert.Assert(f.ctx, service.AssertRequest{
			SubjectNodeID: other.ID, PredicateKey: "job_title", ValueText: &next, Confidence: 90, ForceConfirm: true,
			Locators: []service.ProvenanceLocator{{SourceKind: repository.SourceKindUser, SourceID: "user:" + uuid.NewString(), ProducerKind: repository.ProducerKindUser}},
		})
		require.NoError(t, err)
		call := f.write(t, "review_proposal", `"proposal_id":"`+proposal.ID.String()+`","accept":true,"replaces":["`+current.ID.String()+`"]`, &struct{}{})
		replaced, accepted := status(t, current.ID), status(t, proposal.ID)
		require.NotEqual(t, repository.AssertionStatusAccepted, replaced, "the acceptance replaced the current fact")
		message := f.refused(t, call)
		assert.Contains(t, message, current.ID.String())
		assert.Equal(t, replaced, status(t, current.ID), "nothing was reverted")
		assert.Equal(t, accepted, status(t, proposal.ID))
	})

	t.Run("an acceptance a later operation widened", func(t *testing.T) {
		// spec: MCP-042.existing-facts-refused
		other := f.seed(t)
		value := "Analyst"
		from := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		proposal, err := f.deps.Assert.Assert(f.ctx, service.AssertRequest{
			SubjectNodeID: other.ID, PredicateKey: "job_title", ValueText: &value, ValidFrom: &from, Confidence: 90, ForceConfirm: true,
			Locators: []service.ProvenanceLocator{{SourceKind: repository.SourceKindUser, SourceID: "user:" + uuid.NewString(), ProducerKind: repository.ProducerKindUser}},
		})
		require.NoError(t, err)
		var out struct {
			Results []struct {
				ID uuid.UUID `json:"id"`
			} `json:"results"`
		}
		call := f.write(t, "batch", `"operations":[
			{"tool":"review_proposal","arguments":{"proposal_id":"`+proposal.ID.String()+`","accept":true,"replaces":[]}},
			{"tool":"assert_fact","arguments":{"contact_id":"`+other.ID.String()+`","predicate":"job_title","value":"Analyst","valid_from":"2018-01-01"}}
		]`, &out)
		require.Equal(t, proposal.ID, out.Results[1].ID, "the second operation widened the accepted proposal")
		message := f.refused(t, call)
		assert.Contains(t, message, proposal.ID.String())
		assert.Contains(t, message, "existed before it", "refused as a change to an existing fact")
		assert.Equal(t, repository.AssertionStatusAccepted, status(t, proposal.ID), "nothing was reverted")
	})

	t.Run("an acceptance the store merged into an existing fact", func(t *testing.T) {
		// spec: MCP-042.existing-facts-refused
		other := f.seed(t)
		value := "Architect"
		locator := func() []service.ProvenanceLocator {
			return []service.ProvenanceLocator{{SourceKind: repository.SourceKindUser, SourceID: "user:" + uuid.NewString(), ProducerKind: repository.ProducerKindUser}}
		}
		since2020 := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		survivor, err := f.deps.Assert.Assert(f.ctx, service.AssertRequest{
			SubjectNodeID: other.ID, PredicateKey: "job_title", ValueText: &value, ValidFrom: &since2020, Confidence: 90, Locators: locator(),
		})
		require.NoError(t, err)
		require.Equal(t, repository.AssertionStatusAccepted, survivor.Status)
		since2021 := time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)
		proposal, err := f.deps.Assert.Assert(f.ctx, service.AssertRequest{
			SubjectNodeID: other.ID, PredicateKey: "job_title", ValueText: &value, ValidFrom: &since2021, Confidence: 90, ForceConfirm: true, Locators: locator(),
		})
		require.NoError(t, err)
		require.Equal(t, repository.AssertionStatusProposed, proposal.Status)
		var out struct {
			Results []struct {
				ID uuid.UUID `json:"id"`
			} `json:"results"`
		}
		call := f.write(t, "batch", `"operations":[
			{"tool":"review_proposal","arguments":{"proposal_id":"`+proposal.ID.String()+`","accept":true,"replaces":[]}},
			{"tool":"add_note","arguments":{"contact_id":"`+other.ID.String()+`","text":"Promoted."}}
		]`, &out)
		require.Equal(t, repository.AssertionStatusSuperseded, status(t, proposal.ID), "the acceptance merged the proposal into the existing fact")
		message := f.refused(t, call)
		assert.Contains(t, message, "existed before it")
		_, err = f.deps.Notes.GetNote(f.ctx, out.Results[1].ID)
		assert.NoError(t, err, "nothing was reverted")
	})

	t.Run("a proposal the call created", func(t *testing.T) {
		// An agent with crm:write lands its facts accepted (MCP-040), so the
		// reverser is given a creation change row for a real proposal.
		// spec: MCP-041.facts-ended
		id := propose(t, "Consultant")
		a, err := repository.NewAssertionRepository(f.h.Database().Queries).GetAssertion(f.ctx, id)
		require.NoError(t, err)
		row, err := json.Marshal(mcp.AssertionRowOf(a))
		require.NoError(t, err)
		reverser := mcprevert.New(mcprevert.Deps{
			Contacts: f.deps.Contacts.Contacts, Methods: f.deps.Contacts.Methods, Notes: f.deps.Notes,
			Corrections: f.deps.Corrections, Assert: f.deps.Assert, Households: f.deps.Contacts.Households,
		})
		tx, err := f.h.Database().Pool.Begin(f.ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(f.ctx) }()
		var recorded []mcp.Change
		require.NoError(t, reverser.Revert(f.ctx, mcp.WriteEnv{Tx: tx, Record: func(c mcp.Change) { recorded = append(recorded, c) }},
			[]repository.MCPChange{{Entity: string(mcp.EntityAssertion), EntityID: id, Field: mcp.FieldRow, Previous: json.RawMessage("null"), Current: row}}))
		require.NoError(t, tx.Commit(f.ctx))
		assert.Equal(t, repository.AssertionStatusRejected, status(t, id))
		require.Len(t, recorded, 1)
		assert.Equal(t, mcp.FieldAssertionState, recorded[0].Field)
	})
}

// TestRevertOfAMethodChangedSince observes that a method value change is not
// restored onto a method that changed since in a way the earlier value no
// longer fits, and that the refusal names the method.
func TestRevertOfAMethodChangedSince(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	add := func(t *testing.T, contactID uuid.UUID, kind, value string) uuid.UUID {
		t.Helper()
		var out struct {
			Method struct {
				ID uuid.UUID `json:"id"`
			} `json:"method"`
		}
		f.write(t, "add_contact_method", `"contact_id":"`+contactID.String()+`","type":"`+kind+`","value":"`+value+`"`, &out)
		return out.Method.ID
	}
	unique := func() string { return uuid.NewString()[:8] }

	t.Run("its type changed", func(t *testing.T) {
		// spec: MCP-042.changed-since-refused
		c := f.seed(t)
		handle := "@handle" + unique()
		id := add(t, c.ID, "telegram", handle)
		email := "handle-" + unique() + "@example.com"
		call := f.write(t, "update_contact_method", `"contact_id":"`+c.ID.String()+`","method_id":"`+id.String()+`","value":"`+email+`"`, &struct{}{})
		_, err := f.deps.Contacts.Methods.ApplyOperations(f.ctx, c.ID, []service.ContactMethodOperation{
			{Op: service.MethodOpUpdate, MethodID: &id, Type: "email", Value: email},
		})
		require.NoError(t, err)
		message := f.refused(t, call)
		assert.Contains(t, message, "contact method "+id.String()+" is now of type email")
	})

	t.Run("another method holds its earlier value", func(t *testing.T) {
		// spec: MCP-042.changed-since-refused
		c := f.seed(t)
		first := "first-" + unique() + "@example.com"
		id := add(t, c.ID, "email", first)
		call := f.write(t, "update_contact_method", `"contact_id":"`+c.ID.String()+`","method_id":"`+id.String()+`","value":"second-`+unique()+`@example.com"`, &struct{}{})
		_, err := f.deps.Contacts.Methods.ApplyOperations(f.ctx, c.ID, []service.ContactMethodOperation{
			{Op: service.MethodOpAdd, Type: "email", Value: first},
		})
		require.NoError(t, err)
		message := f.refused(t, call)
		assert.Contains(t, message, "contact method "+id.String()+" cannot be restored")
		assert.Contains(t, message, "duplicate")
	})
}
