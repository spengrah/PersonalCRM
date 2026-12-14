//go:build integration_testdb

package mcphouseholds

import (
	"encoding/json"
	"testing"
	"time"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// householdChange is a household field change row's expected values.
func householdChange(householdID uuid.UUID, field, previous, current string) mcptest.Change {
	return mcptest.Change{Entity: string(mcp.EntityHousehold), EntityID: householdID, Field: field, Previous: previous, Current: current}
}

// memberChange is a household_member change row's expected values: the
// contact moved from previous, or from no household when previous is nil.
func memberChange(contactID uuid.UUID, previous *uuid.UUID, current uuid.UUID) mcptest.Change {
	var p any
	if previous != nil {
		p = previous.String()
	}
	return mcptest.Change{Entity: string(mcp.EntityHouseholdMember), EntityID: contactID, Field: mcp.FieldHouseholdMemberHouseholdID, Previous: p, Current: current.String()}
}

type gotMember struct {
	ID       uuid.UUID `json:"id"`
	FullName string    `json:"full_name"`
}

// TestSetMailingAddress observes set_mailing_address writing the address
// lines to the contact's household, which every member shares, or to a new
// one-person household, saying who shares it, leaving Location alone, and
// recording each changed line with the value the service replaced.
func TestSetMailingAddress(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("a contact in a two-person household", func(t *testing.T) {
		// spec: MCP-032.sets-household-address, MCP-032.result-says-shared, MCP-032.location-unchanged
		// TODO: cite MCP-027.kinds in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		c := f.seed(t, factory.WithLocation("Springfield, IL"))
		partner := f.seed(t)
		hid := f.household(t, "The Two", service.Address{Address1: "1 Old Road", City: "Springfield", State: "IL"}, c.ID, partner.ID)
		before := f.untouched(t, c.ID)

		var got struct {
			Household struct {
				ID uuid.UUID `json:"id"`
			} `json:"household"`
			SharedWith []gotMember `json:"shared_with"`
		}
		call := f.write(t, "set_mailing_address", `"contact_id":"`+c.ID.String()+`","address_1":"2 New Street","city":"Shelbyville"`, &got)
		assert.Equal(t, hid, got.Household.ID)
		assert.Equal(t, []gotMember{{ID: partner.ID, FullName: partner.FullName}}, got.SharedWith)
		assert.ElementsMatch(t, []mcptest.Change{
			householdChange(hid, mcp.FieldHouseholdAddress1, "1 Old Road", "2 New Street"),
			householdChange(hid, mcp.FieldHouseholdCity, "Springfield", "Shelbyville"),
		}, call.Changes)

		stored := f.householdOf(t, partner.ID)
		require.NotNil(t, stored)
		assert.Equal(t, service.Address{Address1: "2 New Street", City: "Shelbyville", State: "IL"}, stored.Address)
		assert.Equal(t, before, f.untouched(t, c.ID))
	})

	t.Run("a contact in no household", func(t *testing.T) {
		// spec: MCP-032.creates-one-person-household, MCP-032.result-says-shared
		c := f.seed(t)
		var got struct {
			Household struct {
				ID           uuid.UUID `json:"id"`
				EnvelopeName string    `json:"envelope_name"`
			} `json:"household"`
			SharedWith []gotMember `json:"shared_with"`
		}
		call := f.write(t, "set_mailing_address", `"contact_id":"`+c.ID.String()+`","address_1":"3 First Ave","city":"Ogdenville"`, &got)
		stored := f.householdOf(t, c.ID)
		require.NotNil(t, stored)
		assert.Equal(t, stored.ID, got.Household.ID)
		assert.Equal(t, c.FullName, stored.EnvelopeName)
		assert.Equal(t, []uuid.UUID{c.ID}, memberIDs(stored))
		assert.Equal(t, service.Address{Address1: "3 First Ave", City: "Ogdenville"}, stored.Address)
		assert.Empty(t, got.SharedWith)
		assert.Equal(t, []mcptest.Change{memberChange(c.ID, nil, stored.ID)}, call.Changes)
	})

	t.Run("a line set to its stored value records no row", func(t *testing.T) {
		// TODO: cite MCP-027.kinds in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		c := f.seed(t)
		hid := f.household(t, "The Same", service.Address{Address1: "4 Same St", City: "Capital City"}, c.ID)
		call := f.write(t, "set_mailing_address", `"contact_id":"`+c.ID.String()+`","address_1":"4 Same St","zip":"00004"`, &struct{}{})
		assert.Equal(t, []mcptest.Change{householdChange(hid, mcp.FieldHouseholdZip, "", "00004")}, call.Changes)
	})

	t.Run("a GUI change of the address between the agent's read and its write: the row records the GUI's value as previous", func(t *testing.T) {
		// TODO: cite MCP-027.previous-from-service in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		c := f.seed(t)
		hid := f.household(t, "The Raced", service.Address{Address1: "5 Read St", City: "North Haverbrook"}, c.ID)
		f.OK(t, "get_contact", `{"intent":"read the address","contact_id":"`+c.ID.String()+`"}`, &struct{}{})
		_, err := f.gui.SetContactMailingAddress(f.ctx, c.ID, service.Address{Address1: "6 GUI St", City: "North Haverbrook"})
		require.NoError(t, err)

		call := f.write(t, "set_mailing_address", `"contact_id":"`+c.ID.String()+`","address_1":"7 Agent St"`, &struct{}{})
		assert.Equal(t, []mcptest.Change{householdChange(hid, mcp.FieldHouseholdAddress1, "6 GUI St", "7 Agent St")}, call.Changes)
	})
}

// gotHousehold is create_household's and update_household's result as the
// agent receives it.
type gotHousehold struct {
	ID           uuid.UUID         `json:"id"`
	EnvelopeName string            `json:"envelope_name"`
	Address      map[string]string `json:"address"`
	Members      []gotMember       `json:"members"`
}

// TestCreateAndUpdateHousehold observes create_household and
// update_household changing only the fields a call gives, clearing nothing,
// only adding members, moving an added contact out of its other household,
// recording each changed field and each move, and leaving every contact's
// interactions, cadence and Location alone.
func TestCreateAndUpdateHousehold(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("create with no contacts", func(t *testing.T) {
		// spec: MCP-033.create
		var got gotHousehold
		call := f.write(t, "create_household", `"envelope_name":"  The Empty Household ","city":"Springfield"`, &got)
		assert.Equal(t, "The Empty Household", got.EnvelopeName)
		assert.Equal(t, map[string]string{"city": "Springfield"}, got.Address)
		assert.Empty(t, got.Members)
		assert.Empty(t, call.Changes)
		stored := f.stored(t, got.ID)
		assert.Equal(t, "The Empty Household", stored.EnvelopeName)
		assert.Empty(t, stored.Members)
	})

	t.Run("create with a blank envelope name", func(t *testing.T) {
		// spec: MCP-033.create
		text := f.refusedWrite(t, "create_household", `"envelope_name":"   "`)
		assert.Contains(t, text, "envelope_name")
	})

	t.Run("create with a contact from another household", func(t *testing.T) {
		// spec: MCP-033.create, MCP-033.adding-moves, MCP-033.no-interaction
		// TODO: cite MCP-027.kinds in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		c := f.seed(t, factory.WithLocation("Springfield"), factory.WithCadence("monthly"))
		left := f.household(t, "The Old Household", service.Address{}, c.ID)
		before := f.untouched(t, c.ID)

		var got gotHousehold
		call := f.write(t, "create_household", `"envelope_name":"The New Household","contact_ids":["`+c.ID.String()+`"]`, &got)
		assert.Equal(t, []gotMember{{ID: c.ID, FullName: c.FullName}}, got.Members)
		assert.Equal(t, []mcptest.Change{memberChange(c.ID, &left, got.ID)}, call.Changes)
		assert.Empty(t, f.stored(t, left).Members)
		assert.Equal(t, before, f.untouched(t, c.ID))
	})

	t.Run("create with a contact whose first household another transaction commits meanwhile", func(t *testing.T) {
		// spec: MCP-033.create, MCP-033.adding-moves
		// TODO: cite MCP-027.previous-from-service in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		c := f.seed(t)
		// The GUI's first addition of the contact, left uncommitted.
		tx, err := f.h.Database().Pool.Begin(f.ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(f.ctx) }()
		gui := repository.NewHouseholdRepository(db.New(tx))
		first, err := gui.Create(f.ctx, repository.HouseholdFields{EnvelopeName: "The First Household"})
		require.NoError(t, err)
		require.NoError(t, gui.AddMembers(f.ctx, first.ID, []uuid.UUID{c.ID}))
		pid, err := db.New(tx).TestBackendPID(f.ctx)
		require.NoError(t, err)

		type answer struct {
			res *sdkmcp.CallToolResult
			err error
		}
		done := make(chan answer, 1)
		go func() {
			res, err := f.Do(f.ctx, "create_household", `{"intent":"keep households current","request_id":"`+uuid.NewString()+`","envelope_name":"The Second Household","contact_ids":["`+c.ID.String()+`"]}`)
			done <- answer{res, err}
		}()
		// The call waits on the uncommitted membership; without the wait the
		// commit below would not race it.
		require.Eventually(t, func() bool {
			n, err := f.h.Database().Queries.TestCountBackendsBlockedBy(f.ctx, pid)
			return err == nil && n == 1
		}, 5*time.Second, 10*time.Millisecond, "create_household never waited on the uncommitted membership")
		require.NoError(t, tx.Commit(f.ctx))

		a := <-done
		text, isError := mcptest.Result(t, a.res, a.err)
		require.False(t, isError, text)
		var got gotHousehold
		require.NoError(t, json.Unmarshal([]byte(text), &got))
		assert.Equal(t, []gotMember{{ID: c.ID, FullName: c.FullName}}, got.Members)
		assert.Equal(t, []mcptest.Change{memberChange(c.ID, &first.ID, got.ID)}, f.LastCall(t).Changes)
		assert.Empty(t, f.stored(t, first.ID).Members)
	})

	t.Run("update adding a contact that another transaction deletes meanwhile is refused and recorded", func(t *testing.T) {
		// spec: MCP-028.one-row-per-attempt, MCP-033.members-added-only
		stays := f.seed(t)
		deleted := f.seed(t)
		hid := f.household(t, "The Stayers", service.Address{}, stays.ID)
		f.household(t, "The Deleted's", service.Address{}, deleted.ID)
		// The GUI's deletion of the contact, left uncommitted. Its soft delete
		// drops the contact's membership.
		tx, err := f.h.Database().Pool.Begin(f.ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(f.ctx) }()
		require.NoError(t, db.New(tx).SoftDeleteContact(f.ctx, deleted.ID))
		pid, err := db.New(tx).TestBackendPID(f.ctx)
		require.NoError(t, err)

		type answer struct {
			res *sdkmcp.CallToolResult
			err error
		}
		done := make(chan answer, 1)
		go func() {
			res, err := f.Do(f.ctx, "update_household", `{"intent":"keep households current","request_id":"`+uuid.NewString()+`","household_id":"`+hid.String()+`","add_contact_ids":["`+deleted.ID.String()+`"]}`)
			done <- answer{res, err}
		}()
		// The call waits on the membership the deletion drops; without the
		// wait the commit below would not race it.
		require.Eventually(t, func() bool {
			n, err := f.h.Database().Queries.TestCountBackendsBlockedBy(f.ctx, pid)
			return err == nil && n == 1
		}, 5*time.Second, 10*time.Millisecond, "update_household never waited on the deletion")
		require.NoError(t, tx.Commit(f.ctx))

		var a answer
		select {
		case a = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("update_household did not answer after the deletion committed")
		}
		text, isError := mcptest.Result(t, a.res, a.err)
		require.True(t, isError, text)
		call := f.LastCall(t)
		assert.Equal(t, "update_household", call.Tool)
		assert.Equal(t, "tool_error", call.Outcome)
		assert.Equal(t, "contact_not_found", call.ErrorCode)
		assert.Empty(t, call.Changes)
		assert.Equal(t, []uuid.UUID{stays.ID}, memberIDs(f.stored(t, hid)))
	})

	t.Run("update of the envelope name alone records its previous value", func(t *testing.T) {
		// spec: MCP-033.update-patch
		// TODO: cite MCP-027.kinds in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		hid := f.household(t, "Old Name", service.Address{Address1: "8 Kept St", City: "Kept City"})
		call := f.write(t, "update_household", `"household_id":"`+hid.String()+`","envelope_name":"New Name"`, &struct{}{})
		assert.Equal(t, []mcptest.Change{householdChange(hid, mcp.FieldHouseholdEnvelopeName, "Old Name", "New Name")}, call.Changes)
		stored := f.stored(t, hid)
		assert.Equal(t, "New Name", stored.EnvelopeName)
		assert.Equal(t, service.Address{Address1: "8 Kept St", City: "Kept City"}, stored.Address)
	})

	t.Run("update of an address line", func(t *testing.T) {
		// spec: MCP-033.update-patch
		// TODO: cite MCP-027.kinds in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		hid := f.household(t, "The Movers", service.Address{Address1: "9 Kept St", City: "Old City", Zip: "00009"})
		call := f.write(t, "update_household", `"household_id":"`+hid.String()+`","city":"New City"`, &struct{}{})
		assert.Equal(t, []mcptest.Change{householdChange(hid, mcp.FieldHouseholdCity, "Old City", "New City")}, call.Changes)
		assert.Equal(t, service.Address{Address1: "9 Kept St", City: "New City", Zip: "00009"}, f.stored(t, hid).Address)
	})

	t.Run("an update setting a field to its stored value records no row", func(t *testing.T) {
		// TODO: cite MCP-027.kinds in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		hid := f.household(t, "Same Name", service.Address{City: "Same City"})
		call := f.write(t, "update_household", `"household_id":"`+hid.String()+`","envelope_name":"Same Name","city":"Same City"`, &struct{}{})
		assert.Empty(t, call.Changes)
	})

	t.Run("update adding a member from another household", func(t *testing.T) {
		// spec: MCP-033.members-added-only, MCP-033.adding-moves, MCP-033.no-interaction
		// TODO: cite MCP-027.kinds in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		stays := f.seed(t)
		joins := f.seed(t, factory.WithLocation("Shelbyville"), factory.WithCadence("weekly"))
		hid := f.household(t, "The Joined", service.Address{}, stays.ID)
		left := f.household(t, "The Left", service.Address{}, joins.ID)
		before := f.untouched(t, joins.ID)

		var got gotHousehold
		call := f.write(t, "update_household", `"household_id":"`+hid.String()+`","add_contact_ids":["`+joins.ID.String()+`"]`, &got)
		assert.ElementsMatch(t, []uuid.UUID{stays.ID, joins.ID}, memberIDs(f.stored(t, hid)))
		assert.Len(t, got.Members, 2)
		assert.Equal(t, []mcptest.Change{memberChange(joins.ID, &left, hid)}, call.Changes)
		assert.Empty(t, f.stored(t, left).Members)
		assert.Equal(t, before, f.untouched(t, joins.ID))
	})

	t.Run("a GUI change of the envelope name between the agent's read and its write: the row records the GUI's value as previous", func(t *testing.T) {
		// TODO: cite MCP-027.previous-from-service in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
		hid := f.household(t, "Read Name", service.Address{})
		f.OK(t, "get_holiday_cards", `{"intent":"read the household","household_id":"`+hid.String()+`"}`, &struct{}{})
		_, err := f.gui.UpdateHousehold(f.ctx, hid, service.HouseholdInput{EnvelopeName: "GUI Name"})
		require.NoError(t, err)

		call := f.write(t, "update_household", `"household_id":"`+hid.String()+`","envelope_name":"Agent Name"`, &struct{}{})
		assert.Equal(t, []mcptest.Change{householdChange(hid, mcp.FieldHouseholdEnvelopeName, "GUI Name", "Agent Name")}, call.Changes)
	})

	t.Run("an empty value for a field", func(t *testing.T) {
		// spec: MCP-033.update-patch
		hid := f.household(t, "Kept Name", service.Address{Address2: "Unit 1"})
		text := f.refusedWrite(t, "update_household", `"household_id":"`+hid.String()+`","address_2":" "`)
		assert.Contains(t, text, "address_2")
		assert.Equal(t, "Unit 1", f.stored(t, hid).Address.Address2)
	})

	t.Run("an attempt to pass a whole member list", func(t *testing.T) {
		// spec: MCP-033.members-added-only
		member := f.seed(t)
		hid := f.household(t, "The Whole List", service.Address{}, member.ID)
		f.Malformed(t, "update_household", `{"intent":"keep households current","request_id":"`+uuid.NewString()+`","household_id":"`+hid.String()+`","contact_ids":[]}`)
		assert.Equal(t, []uuid.UUID{member.ID}, memberIDs(f.stored(t, hid)))
	})
}
