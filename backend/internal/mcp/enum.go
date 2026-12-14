package mcp

import "personal-crm/backend/internal/service"

// Outcome is how one tools/call attempt ended: the value of mcp_call.outcome
// (spec "Call log, feedback and idempotency"). Migration 111's check
// constraint on mcp_call.outcome is the database's one copy of this set.
type Outcome string

const (
	OutcomeOK        Outcome = "ok"
	OutcomeReplayed  Outcome = "replayed"
	OutcomeToolError Outcome = "tool_error"
	OutcomeRefused   Outcome = "refused"
	OutcomeDenied    Outcome = "denied"
	OutcomeMalformed Outcome = "malformed"
)

// Entity is the kind of row a change row names: the value of
// mcp_change.entity (spec "Overwrites and the change log"). Migration 111's
// check constraint on mcp_change.entity is the database's one copy of this
// set.
type Entity string

const (
	EntityContact         Entity = "contact"
	EntityContactMethod   Entity = "contact_method"
	EntityAssertion       Entity = "assertion"
	EntityHousehold       Entity = "household"
	EntityHouseholdMember Entity = "household_member"
	EntityHolidayCard     Entity = "holiday_card"
)

// The fields a change row may name, by entity (arc section 4). A field a
// service's overwrite names is that service's constant, so the field a tool
// records is the one the service writes.
const (
	// FieldContactFullName and FieldContactCadence are fields of EntityContact.
	FieldContactFullName = service.ContactFieldFullName
	FieldContactCadence  = service.ContactFieldCadence

	// FieldMethodValue and FieldMethodIsPrimary are fields of
	// EntityContactMethod.
	FieldMethodValue     = service.MethodFieldValue
	FieldMethodIsPrimary = service.MethodFieldIsPrimary

	// FieldAssertionState is the field of EntityAssertion. Its previous and
	// current values are the assertion store's AssertionState.
	FieldAssertionState = "state"

	// The fields of EntityHousehold.
	FieldHouseholdEnvelopeName = service.HouseholdFieldEnvelopeName
	FieldHouseholdAddress1     = service.HouseholdFieldAddress1
	FieldHouseholdAddress2     = service.HouseholdFieldAddress2
	FieldHouseholdCity         = service.HouseholdFieldCity
	FieldHouseholdState        = service.HouseholdFieldState
	FieldHouseholdZip          = service.HouseholdFieldZip
	FieldHouseholdCountry      = service.HouseholdFieldCountry

	// FieldHouseholdMemberHouseholdID is the field of EntityHouseholdMember,
	// whose entity id is the contact's id. Its previous value is the
	// household the contact left, or null.
	FieldHouseholdMemberHouseholdID = "household_id"

	// The fields of EntityHolidayCard, whose entity id is the household's id.
	// Previous and current values are {"year": <year>, "value": <bool or null>}.
	FieldHolidayCardSending  = service.CardFieldSending
	FieldHolidayCardSent     = service.CardFieldSent
	FieldHolidayCardReceived = service.CardFieldReceived
)
