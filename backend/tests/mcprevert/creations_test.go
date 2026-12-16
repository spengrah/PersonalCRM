//go:build integration_testdb

package mcprevert

import (
	"strconv"
	"testing"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWritesRecordTheRowsTheyCreate observes the change rows of writes that
// create rows: each created row, as written, and an append's notepad body
// before and after.
func TestWritesRecordTheRowsTheyCreate(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)

	t.Run("create_contact", func(t *testing.T) {
		// spec: MCP-027.creations
		var created struct {
			ID      uuid.UUID `json:"id"`
			Methods []struct {
				ID uuid.UUID `json:"id"`
			} `json:"methods"`
		}
		f.write(t, "create_contact", `"full_name":"New Person","methods":[{"type":"email","value":"new-`+uuid.NewString()[:8]+`@example.com"}]`, &created)
		call := f.LastCall(t)
		require.Len(t, call.Changes, 2)
		assert.Equal(t, "contact", call.Changes[0].Entity)
		assert.Equal(t, created.ID, call.Changes[0].EntityID)
		assert.Equal(t, "row", call.Changes[0].Field)
		assert.Nil(t, call.Changes[0].Previous)
		assert.Equal(t, map[string]any{
			"full_name": "New Person", "cadence": nil, "profile_photo": nil, "location": nil, "birthday": nil, "how_met": nil,
		}, call.Changes[0].Current)
		assert.Equal(t, "contact_method", call.Changes[1].Entity)
		assert.Equal(t, created.Methods[0].ID, call.Changes[1].EntityID)
	})

	t.Run("append_to_notepad", func(t *testing.T) {
		// spec: MCP-027.notepad-body
		f.write(t, "append_to_notepad", `"contact_id":"`+c.ID.String()+`","text":"First"`, &struct{}{})
		created := f.LastCall(t)
		require.Len(t, created.Changes, 1)
		assert.Equal(t, "note", created.Changes[0].Entity)
		assert.Equal(t, "body", created.Changes[0].Field)
		assert.Nil(t, created.Changes[0].Previous, "the append created the notepad")
		assert.Equal(t, "First", created.Changes[0].Current)

		f.write(t, "append_to_notepad", `"contact_id":"`+c.ID.String()+`","text":"Second"`, &struct{}{})
		appended := f.LastCall(t)
		require.Len(t, appended.Changes, 1)
		assert.Equal(t, "First", appended.Changes[0].Previous)
		assert.Equal(t, "First\n\nSecond", appended.Changes[0].Current)
	})
}

// TestRevertRemovesACreatedContact reverts create_contact: its methods are
// removed and the contact soft-deleted, unless it gained something since.
func TestRevertRemovesACreatedContact(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	create := func(t *testing.T) (string, uuid.UUID) {
		var created struct {
			ID uuid.UUID `json:"id"`
		}
		call := f.write(t, "create_contact", `"full_name":"Created Person","methods":[{"type":"email","value":"created-`+uuid.NewString()[:8]+`@example.com","is_primary":true}]`, &created)
		return call, created.ID
	}

	t.Run("untouched", func(t *testing.T) {
		// spec: MCP-041.created-rows-removed
		call, id := create(t)
		got := f.revert(t, call)
		require.Len(t, got.Changes, 2)
		assert.Equal(t, "contact_method", got.Changes[0].Entity, "the method goes before the contact")
		assert.Equal(t, "contact", got.Changes[1].Entity)
		_, err := f.h.ContactService().GetContact(f.ctx, id)
		assert.ErrorIs(t, err, db.ErrNotFound)
	})

	t.Run("its profile edited since", func(t *testing.T) {
		// spec: MCP-042.changed-since-refused
		call, id := create(t)
		photo := "https://example.com/photo.jpg"
		_, err := f.h.ContactService().UpdateContact(f.ctx, id, repository.UpdateContactRequest{FullName: "Created Person", ProfilePhoto: &photo})
		require.NoError(t, err)
		message := f.refused(t, call)
		assert.Contains(t, message, id.String())
		assert.Len(t, f.contact(t, id).Methods, 1, "the method the call created stays")
	})

	t.Run("gained a note since", func(t *testing.T) {
		// spec: MCP-042.created-row-holdings-refused
		call, id := create(t)
		_, err := f.deps.Notes.SaveContactNotepad(f.ctx, id, "Spencer's note")
		require.NoError(t, err)
		message := f.refused(t, call)
		assert.Contains(t, message, id.String())
		assert.Contains(t, message, "notes")
		assert.Len(t, f.contact(t, id).Methods, 1, "the method the call created stays")
	})

	t.Run("gained an interaction since", func(t *testing.T) {
		// spec: MCP-042.created-row-holdings-refused
		call, id := create(t)
		f.write(t, "log_interaction", `"contact_id":"`+id.String()+`","direction":"mutual","description":"Coffee"`, &struct{}{})
		message := f.refused(t, call)
		assert.Contains(t, message, id.String())
		assert.Contains(t, message, "interactions")
	})

	t.Run("its interaction reverted first", func(t *testing.T) {
		// spec: MCP-042.created-row-holdings-refused, MCP-041.created-rows-removed
		call, id := create(t)
		logged := f.write(t, "log_interaction", `"contact_id":"`+id.String()+`","direction":"mutual","description":"Coffee"`, &struct{}{})
		f.revert(t, logged)
		f.revert(t, call)
		_, err := f.h.ContactService().GetContact(f.ctx, id)
		assert.ErrorIs(t, err, db.ErrNotFound)
	})
}

// TestRevertRestoresTheNotepad reverts append_to_notepad: an append to a
// notepad restores its body, and an append that created the notepad deletes
// it as an empty save does.
func TestRevertRestoresTheNotepad(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	created := f.write(t, "append_to_notepad", `"contact_id":"`+c.ID.String()+`","text":"First"`, &struct{}{})
	appended := f.write(t, "append_to_notepad", `"contact_id":"`+c.ID.String()+`","text":"Second"`, &struct{}{})

	// spec: MCP-042.changed-since-refused
	f.refused(t, created)

	// spec: MCP-041.values-restored
	f.revert(t, appended)
	notepad, err := f.deps.Notes.GetContactNotepad(f.ctx, c.ID)
	require.NoError(t, err)
	assert.Equal(t, "First", notepad.Body)

	// spec: MCP-041.created-rows-removed
	f.revert(t, created)
	notepad, err = f.deps.Notes.GetContactNotepad(f.ctx, c.ID)
	require.NoError(t, err)
	assert.Nil(t, notepad)
}

// TestRevertRemovesAHouseholdACardWriteCreated reverts set_holiday_card
// for a contact in no household: the card state, the membership and the
// one-person household all go.
func TestRevertRemovesAHouseholdACardWriteCreated(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	var card struct {
		HouseholdID uuid.UUID `json:"household_id"`
	}
	year := accelerated.GetCurrentTime().Year()
	call := f.write(t, "set_holiday_card", `"contact_id":"`+c.ID.String()+`","year":`+strconv.Itoa(year)+`,"received":true`, &card)
	require.NotEqual(t, uuid.Nil, card.HouseholdID)

	// spec: MCP-041.created-rows-removed, MCP-041.values-restored
	f.revert(t, call)
	ch, err := f.deps.Contacts.Households.GetContactHousehold(f.ctx, c.ID)
	require.NoError(t, err)
	assert.Nil(t, ch.Household, "the contact is in no household again")
	_, err = f.deps.Contacts.Households.GetHousehold(f.ctx, card.HouseholdID)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

// TestRevertRestoresAPrimaryMethod reverts update_contact_method's
// make_primary: the method that was primary is primary again.
func TestRevertRestoresAPrimaryMethod(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t, factory.WithEmail(), factory.WithPrimaryMethod("email"))
	var primary uuid.UUID
	for _, m := range f.contact(t, c.ID).Methods {
		if m.IsPrimary {
			primary = m.ID
		}
	}
	require.NotEqual(t, uuid.Nil, primary)
	var added struct {
		Method struct {
			ID uuid.UUID `json:"id"`
		} `json:"method"`
	}
	f.write(t, "add_contact_method", `"contact_id":"`+c.ID.String()+`","type":"email","value":"second-`+uuid.NewString()[:8]+`@example.com"`, &added)
	call := f.write(t, "update_contact_method", `"contact_id":"`+c.ID.String()+`","method_id":"`+added.Method.ID.String()+`","make_primary":true`, &struct{}{})

	// spec: MCP-041.values-restored
	f.revert(t, call)
	for _, m := range f.contact(t, c.ID).Methods {
		assert.Equal(t, m.ID == primary, m.IsPrimary, "method %s", m.ID)
	}
}

// TestRevertKeepsAContactAMoveTookFromAnotherHousehold reverts
// update_household's addition of a contact from another household: the
// contact goes back to the household it left.
func TestRevertKeepsAContactAMoveTookFromAnotherHousehold(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	households := f.deps.Contacts.Households
	from, err := households.CreateHousehold(f.ctx, service.HouseholdInput{EnvelopeName: "The First", ContactIDs: []uuid.UUID{c.ID}})
	require.NoError(t, err)
	to, err := households.CreateHousehold(f.ctx, service.HouseholdInput{EnvelopeName: "The Second"})
	require.NoError(t, err)
	call := f.write(t, "update_household", `"household_id":"`+to.ID.String()+`","add_contact_ids":["`+c.ID.String()+`"]`, &struct{}{})

	// spec: MCP-041.values-restored
	f.revert(t, call)
	assert.Len(t, f.household(t, from.ID).Members, 1)
	assert.Empty(t, f.household(t, to.ID).Members)
}

// TestRevertTakesAHouseholdOffAYearsList reverts set_holiday_card on a
// household with no card for the year: its stored values go back and the
// card row the write created goes, so the household is not on that year's
// list.
func TestRevertTakesAHouseholdOffAYearsList(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	households := f.deps.Contacts.Households
	h, err := households.CreateHousehold(f.ctx, service.HouseholdInput{EnvelopeName: "The Card Household", ContactIDs: []uuid.UUID{c.ID}})
	require.NoError(t, err)
	year := accelerated.GetCurrentTime().Year()
	onList := func(t *testing.T) bool {
		t.Helper()
		list, err := households.GetYear(f.ctx, year)
		require.NoError(t, err)
		for _, r := range list.Rows {
			if r.HouseholdID == h.ID {
				return true
			}
		}
		return false
	}
	require.False(t, onList(t))
	call := f.write(t, "set_holiday_card", `"household_id":"`+h.ID.String()+`","year":`+strconv.Itoa(year)+`,"sending":true`, &struct{}{})
	require.True(t, onList(t))

	// spec: MCP-041.values-restored, MCP-041.created-rows-removed, MCP-041.result-names-changes
	got := f.revert(t, call)
	assert.False(t, onList(t), "the household left the year's list")
	require.Len(t, got.Changes, 2)
	for _, c := range got.Changes {
		assert.Equal(t, "holiday_card", c.Entity)
		assert.Equal(t, year, c.Year, "each card value names its year")
	}
}

// TestRevertOfABatchThatChangedWhatItCreated reverts batches whose later
// operations changed a row an earlier one created: the created row is
// compared with what the whole batch left there.
func TestRevertOfABatchThatChangedWhatItCreated(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("a household created, then its state line set", func(t *testing.T) {
		// spec: MCP-041.batch-whole, MCP-041.created-rows-removed
		c := f.seed(t)
		contactID := `"contact_id":"` + c.ID.String() + `"`
		call := f.write(t, "batch", `"operations":[
			{"tool":"set_mailing_address","arguments":{`+contactID+`,"city":"Springfield"}},
			{"tool":"set_mailing_address","arguments":{`+contactID+`,"state":"IL"}}
		]`, &struct{}{})
		f.revert(t, call)
		ch, err := f.deps.Contacts.Households.GetContactHousehold(f.ctx, c.ID)
		require.NoError(t, err)
		assert.Nil(t, ch.Household)
	})

	t.Run("a fact created, then superseded", func(t *testing.T) {
		// spec: MCP-041.batch-whole, MCP-041.facts-ended
		c := f.seed(t)
		contactID := `"contact_id":"` + c.ID.String() + `"`
		var out struct {
			Results []struct {
				ID uuid.UUID `json:"id"`
			} `json:"results"`
		}
		call := f.write(t, "batch", `"operations":[
			{"tool":"assert_fact","arguments":{`+contactID+`,"predicate":"job_title","value":"Engineer"}},
			{"tool":"assert_fact","arguments":{`+contactID+`,"predicate":"job_title","value":"Manager"}}
		]`, &out)
		assertions := repository.NewAssertionRepository(f.h.Database().Queries)
		first, err := assertions.GetAssertion(f.ctx, out.Results[0].ID)
		require.NoError(t, err)
		require.Equal(t, repository.AssertionStatusSuperseded, first.Status, "the second operation superseded the first one's fact")
		f.revert(t, call)
		first, err = assertions.GetAssertion(f.ctx, out.Results[0].ID)
		require.NoError(t, err)
		assert.Equal(t, repository.AssertionStatusSuperseded, first.Status, "the fact the batch ended stays ended")
		second, err := assertions.GetAssertion(f.ctx, out.Results[1].ID)
		require.NoError(t, err)
		assert.Equal(t, repository.AssertionStatusRetracted, second.Status)
	})

	t.Run("a fact created, then widened", func(t *testing.T) {
		// spec: MCP-041.batch-whole, MCP-041.facts-ended
		c := f.seed(t)
		contactID := `"contact_id":"` + c.ID.String() + `"`
		var out struct {
			Results []struct {
				ID uuid.UUID `json:"id"`
			} `json:"results"`
		}
		call := f.write(t, "batch", `"operations":[
			{"tool":"assert_fact","arguments":{`+contactID+`,"predicate":"job_title","value":"Engineer","valid_from":"2020-01-01"}},
			{"tool":"assert_fact","arguments":{`+contactID+`,"predicate":"job_title","value":"Engineer","valid_from":"2018-01-01"}}
		]`, &out)
		require.Equal(t, out.Results[0].ID, out.Results[1].ID, "the second operation widened the first one's fact")
		f.revert(t, call)
		a, err := repository.NewAssertionRepository(f.h.Database().Queries).GetAssertion(f.ctx, out.Results[0].ID)
		require.NoError(t, err)
		assert.Equal(t, repository.AssertionStatusRetracted, a.Status)
	})
}

// TestRevertKeepsAHouseholdWithACardRowAddedSince observes that a household
// the write created is not deleted once a card row puts it on a year's
// list, even a row that stores nothing.
func TestRevertKeepsAHouseholdWithACardRowAddedSince(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	var created struct {
		ID uuid.UUID `json:"id"`
	}
	call := f.write(t, "create_household", `"envelope_name":"The Listed Household"`, &created)
	year := accelerated.GetCurrentTime().Year()
	households := f.deps.Contacts.Households
	_, err := households.SetCard(f.ctx, created.ID, year, service.CardPatch{Received: ptr(true)})
	require.NoError(t, err)
	_, err = households.SetCard(f.ctx, created.ID, year, service.CardPatch{Received: ptr(false)})
	require.NoError(t, err)

	// spec: MCP-042.created-row-holdings-refused
	message := f.refused(t, call)
	assert.Contains(t, message, created.ID.String())
	_, err = households.GetHousehold(f.ctx, created.ID)
	assert.NoError(t, err)
}

// TestRevertRefusesACardChangeWhoseRowWasDeleted observes that a card value
// change whose card row a revert of an earlier write deleted is refused, and
// that the check inserts no card row.
func TestRevertRefusesACardChangeWhoseRowWasDeleted(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	households := f.deps.Contacts.Households
	h, err := households.CreateHousehold(f.ctx, service.HouseholdInput{EnvelopeName: "The Twice Carded Household", ContactIDs: []uuid.UUID{c.ID}})
	require.NoError(t, err)
	year := accelerated.GetCurrentTime().Year()
	card := func(received bool) string {
		return `"household_id":"` + h.ID.String() + `","year":` + strconv.Itoa(year) + `,"received":` + strconv.FormatBool(received)
	}
	created := f.write(t, "set_holiday_card", card(true), &struct{}{})
	cleared := f.write(t, "set_holiday_card", card(false), &struct{}{})
	_, err = households.SetCard(f.ctx, h.ID, year, service.CardPatch{Received: ptr(true)})
	require.NoError(t, err)

	f.revert(t, created)
	// spec: MCP-042.changed-since-refused
	message := f.refused(t, cleared)
	assert.Contains(t, message, "holiday card of household "+h.ID.String()+" was deleted")
	_, err = repository.NewHouseholdRepository(f.h.Database().Queries).LockExistingCard(f.ctx, h.ID, int32(year))
	assert.ErrorIs(t, err, db.ErrNotFound, "the refused revert inserted no card row")
}

// TestFactWritesRecordTheEntitiesTheyCreate observes that assert_fact
// records a knowledge entity its label created, and that a revert leaves it.
func TestFactWritesRecordTheEntitiesTheyCreate(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	label := "Kite surfing " + uuid.NewString()[:8]
	call := f.write(t, "assert_fact", `"contact_id":"`+c.ID.String()+`","predicate":"interested_in","label":"`+label+`"`, &struct{}{})

	// spec: MCP-027.creations
	var entities []mcptest.Change
	for _, ch := range f.LastCall(t).Changes {
		if ch.Entity == "entity" {
			entities = append(entities, ch)
		}
	}
	require.Len(t, entities, 1)
	assert.Equal(t, "row", entities[0].Field)
	assert.Nil(t, entities[0].Previous)
	assert.Equal(t, label, entities[0].Current.(map[string]any)["label"])

	t.Run("a label it reused", func(t *testing.T) {
		// spec: MCP-027.creations
		other := f.seed(t)
		f.write(t, "assert_fact", `"contact_id":"`+other.ID.String()+`","predicate":"interested_in","label":"`+label+`"`, &struct{}{})
		for _, ch := range f.LastCall(t).Changes {
			assert.NotEqual(t, "entity", ch.Entity, "a reused entity is not recorded as created")
		}
	})

	// spec: MCP-041.facts-ended
	f.revert(t, call)
	_, err := repository.NewNodeRepository(f.h.Database().Queries).GetNode(f.ctx, entities[0].EntityID)
	assert.NoError(t, err, "the entity stays")
}

// TestRevertKeepsAnEmptyNotepad reverts an append to an empty notepad, which
// an earlier contact merge can leave: the notepad stays, empty, rather than
// being deleted as the GUI deletes one saved empty.
func TestRevertKeepsAnEmptyNotepad(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.seed(t)
	empty, err := repository.NewNoteRepository(f.h.Database().Queries).UpsertNotepad(f.ctx, c.ID, "")
	require.NoError(t, err)
	call := f.write(t, "append_to_notepad", `"contact_id":"`+c.ID.String()+`","text":"A paragraph."`, &struct{}{})

	// spec: MCP-041.values-restored
	f.revert(t, call)
	notepad, err := f.deps.Notes.GetContactNotepad(f.ctx, c.ID)
	require.NoError(t, err)
	require.NotNil(t, notepad)
	assert.Equal(t, empty.ID, notepad.ID)
	assert.Equal(t, "", notepad.Body)
}
