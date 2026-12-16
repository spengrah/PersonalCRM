package mcp

import (
	"time"

	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
)

// The rows a FieldRow change row records, one type per entity. A tool that
// creates a row records the type's value built from the row it wrote, and
// revert_call builds the same value from the row stored now: the two compare
// equal exactly when nothing changed the row since. Each constructor is the
// one projection of its row, and times are in UTC, so equal rows encode
// equally.

// ContactRow is a contact as a change row records it: every profile value
// the GUI's contact editor saves.
type ContactRow struct {
	FullName     string     `json:"full_name"`
	Cadence      *string    `json:"cadence"`
	ProfilePhoto *string    `json:"profile_photo"`
	Location     *string    `json:"location"`
	Birthday     *time.Time `json:"birthday"`
	HowMet       *string    `json:"how_met"`
}

// ContactRowOf is c as a change row records it.
func ContactRowOf(c *repository.Contact) ContactRow {
	return ContactRow{
		FullName: c.FullName, Cadence: c.Cadence, ProfilePhoto: c.ProfilePhoto,
		Location: c.Location, Birthday: service.UTCPtr(c.Birthday), HowMet: c.HowMet,
	}
}

// MethodRow is a contact method as a change row records it.
type MethodRow struct {
	ContactID uuid.UUID `json:"contact_id"`
	Type      string    `json:"type"`
	Value     string    `json:"value"`
	IsPrimary bool      `json:"is_primary"`
}

// MethodRowOf is m as a change row records it.
func MethodRowOf(m repository.ContactMethod) MethodRow {
	return MethodRow{ContactID: m.ContactID, Type: m.Type, Value: m.Value, IsPrimary: m.IsPrimary}
}

// NoteRow is a note as a change row records it.
type NoteRow struct {
	ContactID uuid.UUID `json:"contact_id"`
	Category  *string   `json:"category"`
	Body      string    `json:"body"`
}

// NoteRowOf is n as a change row records it.
func NoteRowOf(n *repository.Note) NoteRow {
	return NoteRow{ContactID: n.ContactID, Category: n.Category, Body: n.Body}
}

// InteractionRow is an interaction as a change row records it.
type InteractionRow struct {
	ContactID         uuid.UUID  `json:"contact_id"`
	Source            string     `json:"source"`
	OccurredAt        time.Time  `json:"occurred_at"`
	Direction         string     `json:"direction"`
	Description       *string    `json:"description"`
	InteractionNodeID *uuid.UUID `json:"interaction_node_id"`
	// FoldedLogs counts the later logs folded into the row, which wrote no
	// row of their own. It is left out when 0, so a row recorded before the
	// count existed compares equal to the row stored now until a log folds
	// into it.
	FoldedLogs int32 `json:"folded_logs,omitempty"`
}

// InteractionRowOf is i as a change row records it.
func InteractionRowOf(i *repository.Interaction) InteractionRow {
	return InteractionRow{
		ContactID: i.ContactID, Source: i.Source, OccurredAt: i.OccurredAt.UTC(),
		Direction: i.Direction, Description: i.Description, InteractionNodeID: i.InteractionNodeID,
		FoldedLogs: i.FoldedLogs,
	}
}

// HouseholdRow is a household as a change row records it.
type HouseholdRow struct {
	EnvelopeName string `json:"envelope_name"`
	Address1     string `json:"address_1"`
	Address2     string `json:"address_2"`
	City         string `json:"city"`
	State        string `json:"state"`
	Zip          string `json:"zip"`
	Country      string `json:"country"`
}

// HouseholdRowOf is h as a change row records it.
func HouseholdRowOf(h service.Household) HouseholdRow {
	a := h.Address
	return HouseholdRow{
		EnvelopeName: h.EnvelopeName, Address1: a.Address1, Address2: a.Address2,
		City: a.City, State: a.State, Zip: a.Zip, Country: a.Country,
	}
}

// CardRow is a household's holiday card row for a year as a change row
// records its creation: the year, whose stored values the card's field
// change rows record.
type CardRow struct {
	Year int `json:"year"`
}

// CardValue is a holiday card field change row's previous or current value:
// the year and the stored value, nil for a Sending choice never set.
type CardValue struct {
	Year  int   `json:"year"`
	Value *bool `json:"value"`
}

// AssertionRow is an assertion as a change row records it: whom it is about
// and links, its predicate, and its state. A contact merge that moves the
// assertion to another contact changes its subject or object. The
// proposition key is left out: the store's own widening rewrites it.
type AssertionRow struct {
	SubjectNodeID uuid.UUID  `json:"subject_node_id"`
	PredicateKey  string     `json:"predicate_key"`
	ObjectNodeID  *uuid.UUID `json:"object_node_id"`
	service.AssertionState
}

// AssertionRowOf is a as a change row records it.
func AssertionRowOf(a *repository.Assertion) AssertionRow {
	return AssertionRow{
		SubjectNodeID: a.SubjectNodeID, PredicateKey: a.PredicateKey, ObjectNodeID: a.ObjectNodeID,
		AssertionState: service.AssertionStateOf(a),
	}
}

// KnowledgeEntityRow is a knowledge store entity a call created, as a change
// row records it: its subtype and its label as given.
type KnowledgeEntityRow struct {
	Subtype string `json:"subtype"`
	Label   string `json:"label"`
}

// RecordAssertion records the assertion a write created, when it created
// one, and each existing assertion it changed, with its state before and
// after (MCP-027.kinds for assertions).
func RecordAssertion(env WriteEnv, out service.AssertOutcome) {
	if out.Created {
		env.Record(Change{Entity: EntityAssertion, EntityID: out.Assertion.ID, Field: FieldRow, Current: AssertionRowOf(out.Assertion)})
	}
	for _, c := range out.Changed {
		env.Record(Change{Entity: EntityAssertion, EntityID: c.AssertionID, Field: FieldAssertionState, Previous: c.Before, Current: c.After})
	}
}
