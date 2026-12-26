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
// mcp_change.entity (spec "Overwrites and the change log"). The check
// constraint on mcp_change.entity, last set by migration 113, is the
// database's one copy of this set.
type Entity string

const (
	EntityContact         Entity = "contact"
	EntityContactMethod   Entity = "contact_method"
	EntityAssertion       Entity = "assertion"
	EntityHousehold       Entity = "household"
	EntityHouseholdMember Entity = "household_member"
	EntityHolidayCard     Entity = "holiday_card"
	EntityNote            Entity = "note"
	EntityInteraction     Entity = "interaction"
	// EntityKnowledgeEntity is a knowledge store entity, the node a fact's
	// label names. revert_call leaves one a call created in place: no GUI
	// path removes an entity, and assertion history names it.
	EntityKnowledgeEntity Entity = "entity"
)

// The fields a change row may name, by entity (arc section 4). A field a
// service's overwrite names is that service's constant, so the field a tool
// records is the one the service writes.
const (
	// FieldRow is the field of a change row that records a whole row: one a
	// call created, with previous null and current the row as the call wrote
	// it, or one a revert_call call removed, with previous the row and
	// current null. Every entity but household_member may name it; the row's
	// value is the entity's type in rows.go.
	FieldRow = "row"

	// FieldNoteBody is the field of EntityNote that records a notepad body an
	// append changed. Its previous value is null when the append created the
	// notepad.
	FieldNoteBody = "body"

	// FieldContactFullName and FieldContactCadence are fields of EntityContact.
	FieldContactFullName = service.ContactFieldFullName
	FieldContactCadence  = service.ContactFieldCadence
	// FieldContactClock is the field of EntityContact a cadence change's
	// recomputed clock is recorded under. Its previous and current values
	// are service.ContactClock.
	FieldContactClock = service.ContactFieldClock
	// FieldContactAwaitingReplyUntil is the field of EntityContact a
	// skip_cycle records when it clears an active awaiting-reply window.
	FieldContactAwaitingReplyUntil = service.ContactFieldAwaitingReplyUntil
	// FieldContactFollowUpClosed is the field of EntityContact a skip_cycle
	// records when it completes a pending follow-up task; revert_call refuses
	// to reverse such a call because a closed reminder cannot be reopened.
	FieldContactFollowUpClosed = service.ContactFieldFollowUpClosed
	// FieldContactInteractionClock is the field of EntityContact a logged
	// interaction records the clock under, before and after, whether or not
	// it moved. revert_call compares it as the contact's clock but does not
	// restore it: removing the interaction recomputes the clock as the GUI's
	// removal does.
	FieldContactInteractionClock = "interaction_clock"

	// FieldMethodValue and FieldMethodIsPrimary are fields of
	// EntityContactMethod.
	FieldMethodValue     = service.MethodFieldValue
	FieldMethodIsPrimary = service.MethodFieldIsPrimary

	// FieldAssertionState is the field of EntityAssertion. Its previous and
	// current values are the assertion store's AssertionState.
	FieldAssertionState = "state"

	// FieldAssertionReviewed is the field of EntityAssertion that records a
	// proposal review_proposal accepted: previous and current are the
	// proposal's AssertionRow before and after. It is the only record that
	// lets revert_call end an assertion the call did not create.
	FieldAssertionReviewed = "reviewed"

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
