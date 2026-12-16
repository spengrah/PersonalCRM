//go:build integration_testdb

package mcprevert

import (
	"testing"

	"personal-crm/backend/internal/db"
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

	// spec: MCP-040.values-restored, MCP-040.result-names-changes
	got := f.revert(t, mistake)
	assert.Equal(t, "set_mailing_address", got.Tool)
	require.Len(t, got.Changes, 1)
	assert.Equal(t, "household", got.Changes[0].Entity)
	assert.Equal(t, h.ID, got.Changes[0].ID)
	assert.Equal(t, "state", got.Changes[0].Field)
	stored := f.household(t, h.ID)
	assert.Empty(t, stored.Address.State, "the state line is empty again")
	assert.Equal(t, "Springfield", stored.Address.City, "a value the write left alone stays")

	// spec: MCP-040.recorded-as-a-call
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

	// spec: MCP-040.created-rows-removed, MCP-040.result-names-changes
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
	before := repository.ContactCadenceFieldsFromContact(f.contact(t, c.ID))
	require.Nil(t, before.LastContacted)

	var logged struct {
		ID uuid.UUID `json:"id"`
	}
	call := f.write(t, "log_interaction", `"contact_id":"`+c.ID.String()+`","direction":"mutual","description":"Coffee"`, &logged)
	require.NotNil(t, f.contact(t, c.ID).LastContacted, "the logged interaction set last contacted")

	// spec: MCP-040.created-rows-removed, MCP-040.interaction-side-effects
	got := f.revert(t, call)
	require.Len(t, got.Changes, 1)
	assert.Equal(t, "interaction", got.Changes[0].Entity)
	assert.Equal(t, logged.ID, got.Changes[0].ID)
	assert.True(t, got.Changes[0].Removed)
	after := repository.ContactCadenceFieldsFromContact(f.contact(t, c.ID))
	assert.Nil(t, after.LastContacted, "last contacted is recomputed without the interaction")
	assert.Equal(t, before, after)
	participation, err := f.h.InteractionRepo().ListEffectiveParticipation(f.ctx, c.ID)
	require.NoError(t, err)
	assert.Empty(t, participation)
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

	// spec: MCP-040.created-rows-removed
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

	// spec: MCP-040.facts-ended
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
// write that superseded or corroborated a fact that existed before it is not
// reverted, and the earlier fact is left as the write left it.
func TestRevertRefusesAFactWriteThatChangedAnExistingFact(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	var first, second struct {
		ID     uuid.UUID `json:"id"`
		Status string    `json:"status"`
	}
	f.write(t, "assert_fact", `"contact_id":"`+c.ID.String()+`","predicate":"job_title","value":"Engineer"`, &first)

	t.Run("a supersession", func(t *testing.T) {
		// spec: MCP-041.existing-facts-refused
		call := f.write(t, "assert_fact", `"contact_id":"`+c.ID.String()+`","predicate":"job_title","value":"Manager"`, &second)
		message := f.refused(t, call)
		assert.Contains(t, message, first.ID.String())
		assert.Contains(t, message, "assert_fact")
		assertions := repository.NewAssertionRepository(f.h.Database().Queries)
		old, err := assertions.GetAssertion(f.ctx, first.ID)
		require.NoError(t, err)
		assert.Equal(t, repository.AssertionStatusSuperseded, old.Status)
		current, err := assertions.GetAssertion(f.ctx, second.ID)
		require.NoError(t, err)
		assert.Equal(t, repository.AssertionStatusAccepted, current.Status, "nothing was reverted")
	})

	t.Run("a corroboration retracts nothing", func(t *testing.T) {
		// spec: MCP-041.nothing-to-revert-refused
		var again struct {
			ID uuid.UUID `json:"id"`
		}
		call := f.write(t, "assert_fact", `"contact_id":"`+c.ID.String()+`","predicate":"job_title","value":"Manager"`, &again)
		require.Equal(t, second.ID, again.ID, "the write corroborated the stored fact")
		f.refused(t, call)
		stored, err := repository.NewAssertionRepository(f.h.Database().Queries).GetAssertion(f.ctx, second.ID)
		require.NoError(t, err)
		assert.Equal(t, repository.AssertionStatusAccepted, stored.Status)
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

	// spec: MCP-040.batch-whole, MCP-040.values-restored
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

	// spec: MCP-041.changed-since-refused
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

	// spec: MCP-041.unknown-or-other-agent-refused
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

	// spec: MCP-041.read-refused
	message := f.refused(t, requestID)
	assert.Contains(t, message, "a read")
}

// TestRevertRefusesAFailedCall observes that a write that failed, and so
// claimed its request id for nothing, is not reverted.
func TestRevertRefusesAFailedCall(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	requestID := uuid.NewString()
	f.Refused(t, "add_note", `{"intent":"note","request_id":"`+requestID+`","contact_id":"`+uuid.NewString()+`","text":"lost"}`)

	// spec: MCP-041.failed-refused
	message := f.refused(t, requestID)
	assert.Contains(t, message, "failed")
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
		// spec: MCP-041.already-reverted-refused
		message := f.refused(t, added)
		assert.Contains(t, message, "already reverted")
	})

	t.Run("a revert of the revert", func(t *testing.T) {
		// spec: MCP-041.not-revertible-refused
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
	session.OK(t, "submit_research", `{"intent":"research","request_id":"`+requestID+`","person":{"name":"Research Person","emails":["research-`+uuid.NewString()[:8]+`@example.com"]}}`, &struct{}{})
	require.NoError(t, f.srv.Calls().SetGrants(f.ctx, researcher.ID, []string{"crm:read", "crm:write"}))

	// spec: MCP-041.not-revertible-refused
	message := session.Refused(t, "revert_call", revertArgs(requestID))
	assert.Contains(t, message, "submit_research calls cannot be reverted")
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
	require.NoError(t, db.New(f.h.Database().Pool).TestMarkMCPCallBeforeCreationsRecorded(f.ctx, f.originalCall(t, added)))

	// spec: MCP-041.before-recording-refused
	message := f.refused(t, added)
	assert.Contains(t, message, "before revert_call existed")
	_, err := f.deps.Notes.GetNote(f.ctx, note.ID)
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
		// spec: MCP-040.facts-ended
		id := propose(t, "Engineer")
		call := f.write(t, "review_proposal", `"proposal_id":"`+id.String()+`","accept":true,"replaces":[]`, &struct{}{})
		require.Equal(t, repository.AssertionStatusAccepted, status(t, id))
		f.revert(t, call)
		assert.Equal(t, repository.AssertionStatusRetracted, status(t, id))
	})

	t.Run("a rejection", func(t *testing.T) {
		// spec: MCP-041.existing-facts-refused
		id := propose(t, "Manager")
		call := f.write(t, "review_proposal", `"proposal_id":"`+id.String()+`","accept":false`, &struct{}{})
		f.refused(t, call)
		assert.Equal(t, repository.AssertionStatusRejected, status(t, id))
	})
}
