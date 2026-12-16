package mcpknowledge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpcontacts"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
)

// agentConfidence is the confidence of every assertion an MCP call writes
// (spec "Knowledge", Provenance).
const agentConfidence = 80

// MaxFactText is the most characters a text value or a label holds. The
// store keys an assertion by its normalized value (proposition_key) and an
// entity by its normalized name, each in a btree index whose entry holds at
// most 2,704 bytes. 500 characters of at most 4 bytes each, with the rest of
// the key, always fit, so the check refuses what the store cannot hold
// before any write or research lookup. Tool text that states the limit
// derives it from here.
const MaxFactText = 500

// PredicateOccurrence is the one predicate whose day an agent gives as
// occurred_on, stored as the assertion's valid_from (MCP-040.occurrence-day).
const PredicateOccurrence = "occurrence"

// FactInput is one fact or edge about a contact, as an agent states it.
// Exactly the fields the predicate takes are set: value for a fact,
// object_contact_id for an edge to a person, label for an edge to another
// kind of entity, and occurred_on for an occurrence.
type FactInput struct {
	Predicate       string     `json:"predicate" jsonschema:"The predicate key, from the tool description."`
	Value           any        `json:"value,omitempty" jsonschema:"A fact's value: text, a number, true or false, or a YYYY-MM-DD date, as the predicate takes. Leave it out for a relationship, which takes object_contact_id or label. An occurrence's value says briefly what happened; put the detail in a note."`
	ObjectContactID *uuid.UUID `json:"object_contact_id,omitempty" jsonschema:"The other contact's id, for a relationship to a contact."`
	Label           *string    `json:"label,omitempty" jsonschema:"The place, organization, topic or tag, for lives_in, works_at, interested_in and tagged_as."`
	OccurredOn      *string    `json:"occurred_on,omitempty" jsonschema:"The day an occurrence happened, YYYY-MM-DD."`
	ValidFrom       *string    `json:"valid_from,omitempty" jsonschema:"The first day the fact holds, YYYY-MM-DD. Omit when it holds now."`
	ValidTo         *string    `json:"valid_to,omitempty" jsonschema:"The day the fact stopped or stops holding, YYYY-MM-DD. Omit when it holds with no end."`
}

// AssertFactOptions are a caller's options for AssertFact. NoDisplace lands
// a fact that would change an accepted assertion as a proposal instead
// (KNW-093); only research sets it.
type AssertFactOptions struct {
	NoDisplace bool

	// reviewer marks a writer that may review proposals, so its fact lands
	// accepted whatever the predicate's review policy
	// (service.AssertRequest.WriterReviews). Only assert_fact, whose callers
	// hold crm:write and so may call review_proposal, sets it; the field is
	// unexported so that no caller outside this package, research included,
	// can.
	reviewer bool
}

// Facts is the one fact-resolution entry point (arc seam S3): every fact an
// MCP call asserts goes through AssertFact.
type Facts struct {
	assert     *service.AssertService
	predicates *repository.PredicateRepository
	contacts   *repository.IdentityRepository
}

// NewFacts returns the entry point over the assertion store. It panics when
// a dependency is nil.
func NewFacts(assert *service.AssertService, predicates *repository.PredicateRepository, contacts *repository.IdentityRepository) *Facts {
	if assert == nil || predicates == nil || contacts == nil {
		panic("mcpknowledge: NewFacts needs the assert service and the predicate and identity repositories")
	}
	return &Facts{assert: assert, predicates: predicates, contacts: contacts}
}

// Offered reports whether an agent may assert the predicate: a curated
// predicate about a person that is neither a judgment nor a correction
// predicate (MCP-040.predicates-offered). home_address, which the spec also
// names, left the catalog with migration 109. A tool that takes a narrower
// fact set than assert_fact narrows this one.
func Offered(p *repository.Predicate) bool {
	return p.Status == repository.PredicateStatusCurated && p.SubjectType == repository.NodeTypePerson &&
		!p.Judgment && !p.Correction
}

// AssertFact resolves f into an assert request about the subject contact and
// asserts it in env's transaction: it checks the fact as CheckFact does,
// resolves an edge's object (a live contact, or a label through
// EnsureEntityTx), attaches the one agent locator naming env's call, and
// records each existing assertion the write changed as an assertion change
// row. A refusal is an *mcp.ToolError.
func (f *Facts) AssertFact(ctx context.Context, env mcp.WriteEnv, subjectContactID uuid.UUID, in FactInput, opts AssertFactOptions) (service.AssertOutcome, error) {
	live, err := f.contacts.ContactIsLiveTx(ctx, env.Tx, subjectContactID)
	if err != nil {
		return service.AssertOutcome{}, fmt.Errorf("check subject contact: %w", err)
	}
	if !live {
		return service.AssertOutcome{}, mcpcontacts.ErrContactNotFound
	}

	req := service.AssertRequest{
		SubjectNodeID: subjectContactID,
		Confidence:    agentConfidence,
		Locators: []service.ProvenanceLocator{{
			SourceKind:   repository.SourceKindAgentSession,
			SourceID:     mcp.SourceRef(env.CallID),
			ProducerKind: repository.ProducerKindAgent,
		}},
		NoDisplace:    opts.NoDisplace,
		WriterReviews: opts.reviewer,
	}
	predicate, err := check(ctx, repository.NewPredicateRepository(db.New(env.Tx)), in, &req)
	if err != nil {
		return service.AssertOutcome{}, err
	}
	if err := f.object(ctx, env, predicate, in, &req); err != nil {
		return service.AssertOutcome{}, err
	}

	out, err := f.assert.AssertTx(ctx, env.Tx, req)
	if errors.Is(err, service.ErrAssertValidation) {
		reason := strings.TrimPrefix(err.Error(), service.ErrAssertValidation.Error()+": ")
		return service.AssertOutcome{}, refuse("The fact was refused: %s. Correct it and retry.", reason)
	}
	if err != nil {
		return service.AssertOutcome{}, err
	}
	recordAssertionChanges(env, out)
	return out, nil
}

// CheckFact refuses, with an *mcp.ToolError, a fact AssertFact would refuse
// for the fact alone, whatever the CRM holds about its subject or its object:
// a predicate an agent may not assert, a value or day of the wrong form, or a
// field the predicate does not take. It reads only the predicate catalog.
// AssertFact runs the same check before it resolves or writes anything.
func (f *Facts) CheckFact(ctx context.Context, in FactInput) error {
	_, err := check(ctx, f.predicates, in, &service.AssertRequest{})
	return err
}

// check loads the predicate from predicates, refuses a fact the predicate
// does not take, and sets req's predicate, value and validity. It reads
// nothing but the catalog.
func check(ctx context.Context, predicates *repository.PredicateRepository, in FactInput, req *service.AssertRequest) (*repository.Predicate, error) {
	predicate, err := predicates.GetPredicate(ctx, in.Predicate)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return nil, fmt.Errorf("load predicate: %w", err)
	}
	if err != nil || !Offered(predicate) {
		return nil, notOffered(ctx, predicates, in.Predicate)
	}
	req.PredicateKey = predicate.Key
	if err := validity(predicate, in, req); err != nil {
		return nil, err
	}
	if err := payload(predicate, in, req); err != nil {
		return nil, err
	}
	return predicate, nil
}

// notOffered refuses a predicate an agent may not assert, naming those it
// may, as the catalog holds them.
func notOffered(ctx context.Context, predicates *repository.PredicateRepository, key string) error {
	curated, err := predicates.ListCurated(ctx)
	if err != nil {
		return fmt.Errorf("list predicates: %w", err)
	}
	var keys []string
	for i := range curated {
		if Offered(&curated[i]) {
			keys = append(keys, curated[i].Key)
		}
	}
	return &mcp.ToolError{
		Code:    "predicate_not_offered",
		Message: fmt.Sprintf("predicate %q is not one an agent may assert. Use one of: %s.", key, strings.Join(keys, ", ")),
	}
}

// payload refuses a fact whose fields are not those the predicate takes, and
// sets req's value for a fact predicate.
func payload(predicate *repository.Predicate, in FactInput, req *service.AssertRequest) error {
	if predicate.Kind == repository.PredicateKindFact {
		if in.ObjectContactID != nil || in.Label != nil {
			return refuse("%s is a fact: give value, not object_contact_id or label.", predicate.Key)
		}
		return typedValue(predicate, in.Value, req)
	}

	if in.Value != nil {
		return refuse("%s is a relationship: give %s, not value.", predicate.Key, objectField(predicate))
	}
	if *predicate.ObjectType == repository.NodeTypePerson {
		if in.ObjectContactID == nil || in.Label != nil {
			return refuse("%s takes object_contact_id, the other contact's id from search_contacts, and no label.", predicate.Key)
		}
		return nil
	}
	if in.ObjectContactID != nil {
		return refuse("%s takes label, the %s's name, not object_contact_id.", predicate.Key, *predicate.ObjectType)
	}
	if in.Label == nil || strings.TrimSpace(*in.Label) == "" {
		return refuse("%s takes label, the %s's name.", predicate.Key, *predicate.ObjectType)
	}
	if utf8.RuneCountInString(*in.Label) > MaxFactText {
		return refuse("%s's label is longer than %d characters. Give the %s's name alone, and put any detail in a note.", predicate.Key, MaxFactText, *predicate.ObjectType)
	}
	return nil
}

// object sets req's object for an edge predicate: the live contact
// object_contact_id names, or the entity the label finds or creates.
func (f *Facts) object(ctx context.Context, env mcp.WriteEnv, predicate *repository.Predicate, in FactInput, req *service.AssertRequest) error {
	if predicate.Kind == repository.PredicateKindFact {
		return nil
	}
	if *predicate.ObjectType == repository.NodeTypePerson {
		live, err := f.contacts.ContactIsLiveTx(ctx, env.Tx, *in.ObjectContactID)
		if err != nil {
			return fmt.Errorf("check object contact: %w", err)
		}
		if !live {
			return refuse("object_contact_id names no contact: it may have been deleted or merged into another. Find the contact with search_contacts and use the id it returns.")
		}
		req.ObjectNodeID = in.ObjectContactID
		return nil
	}
	object, err := f.assert.EnsureEntityTx(ctx, env.Tx, *predicate.ObjectType, *in.Label)
	if err != nil {
		return fmt.Errorf("resolve %s label: %w", predicate.Key, err)
	}
	req.ObjectNodeID = &object
	return nil
}

// objectField names the field that gives an edge predicate's object.
func objectField(predicate *repository.Predicate) string {
	if *predicate.ObjectType == repository.NodeTypePerson {
		return "object_contact_id"
	}
	return "label"
}

// typedValue sets the value column the fact predicate's value type takes
// from an agent's JSON value.
func typedValue(predicate *repository.Predicate, value any, req *service.AssertRequest) error {
	switch *predicate.ValueType {
	case repository.PredicateValueTypeText:
		s, ok := value.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return refuse("%s takes text as value.", predicate.Key)
		}
		if utf8.RuneCountInString(s) > MaxFactText {
			return refuse("%s's value is longer than %d characters. State it in a short value, and put the detail in a note.", predicate.Key, MaxFactText)
		}
		req.ValueText = &s
	case repository.PredicateValueTypeNum:
		n, ok := value.(float64)
		if !ok {
			return refuse("%s takes a number as value.", predicate.Key)
		}
		req.ValueNum = &n
	case repository.PredicateValueTypeBool:
		b, ok := value.(bool)
		if !ok {
			return refuse("%s takes true or false as value.", predicate.Key)
		}
		req.ValueBool = &b
	case repository.PredicateValueTypeDate:
		s, ok := value.(string)
		d, err := parseDay(s)
		if !ok || err != nil {
			return refuse("%s takes a YYYY-MM-DD date as value.", predicate.Key)
		}
		req.ValueDate = &d
	default:
		return fmt.Errorf("predicate %s has unknown value type %q", predicate.Key, *predicate.ValueType)
	}
	return nil
}

// validity sets req's valid_from and valid_to: an occurrence's day from
// occurred_on, at UTC midnight, and any other fact's bounds from valid_from
// and valid_to.
func validity(predicate *repository.Predicate, in FactInput, req *service.AssertRequest) error {
	if predicate.Key == PredicateOccurrence {
		if in.ValidFrom != nil {
			return refuse("occurrence takes occurred_on, the YYYY-MM-DD day it happened, in place of valid_from.")
		}
		if in.OccurredOn == nil {
			return refuse("occurrence takes occurred_on, the YYYY-MM-DD day it happened.")
		}
		day, err := parseDay(*in.OccurredOn)
		if err != nil {
			return refuse("occurred_on %q is not a YYYY-MM-DD date.", *in.OccurredOn)
		}
		req.ValidFrom = &day
	} else if in.OccurredOn != nil {
		return refuse("occurred_on is for occurrence only; give %s's dates as valid_from and valid_to.", predicate.Key)
	}
	for _, bound := range []struct {
		name  string
		value *string
		set   **time.Time
	}{{"valid_from", in.ValidFrom, &req.ValidFrom}, {"valid_to", in.ValidTo, &req.ValidTo}} {
		if bound.value == nil {
			continue
		}
		day, err := parseDay(*bound.value)
		if err != nil {
			return refuse("%s %q is not a YYYY-MM-DD date.", bound.name, *bound.value)
		}
		*bound.set = &day
	}
	return nil
}

// parseDay reads a YYYY-MM-DD day as its UTC midnight, so it reads back as
// the same day in every time zone.
func parseDay(s string) (time.Time, error) {
	return time.Parse(time.DateOnly, s)
}

// refuse is an invalid_fact refusal.
func refuse(format string, args ...any) *mcp.ToolError {
	return &mcp.ToolError{Code: "invalid_fact", Message: fmt.Sprintf(format, args...)}
}

// recordAssertionChanges records the assertion a call created, when it
// created one, and each existing assertion it changed, with its state before
// and after (MCP-027.kinds for assertions).
func recordAssertionChanges(env mcp.WriteEnv, out service.AssertOutcome) {
	if out.Created {
		env.Record(mcp.Change{Entity: mcp.EntityAssertion, EntityID: out.Assertion.ID, Field: mcp.FieldRow, Current: mcp.AssertionRowOf(out.Assertion)})
	}
	for _, c := range out.Changed {
		env.Record(mcp.Change{Entity: mcp.EntityAssertion, EntityID: c.AssertionID, Field: mcp.FieldAssertionState, Previous: c.Before, Current: c.After})
	}
}
