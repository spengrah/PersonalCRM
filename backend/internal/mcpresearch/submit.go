package mcpresearch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/matching"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpcontacts"
	"personal-crm/backend/internal/mcpknowledge"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// maxFacts is the most facts one submission carries (spec "Write without
// read").
const maxFacts = 20

// maxFullName is CON-002's bound on a contact's full name, in characters, so
// a name that could not name a new contact is refused whether or not the
// submission would create one.
const maxFullName = 255

// labelPredicates are the only predicates a research fact gives a label: no
// other edge is in the research fact set.
var labelPredicates = []string{"lives_in", "works_at", "interested_in"}

// submitResearchInput names no CRM object: the person is given only by what
// an agent can find outside the CRM (MCP-022.no-crm-references).
type submitResearchInput struct {
	mcp.WriteCall
	Person person `json:"person"`
	Facts  []fact `json:"facts,omitempty" jsonschema:"Up to 20 facts about the person."`
	Note   string `json:"note,omitempty" jsonschema:"Your findings in prose, with the source of each and its links."`
}

type person struct {
	Name    string   `json:"name" jsonschema:"The person's full name."`
	Emails  []string `json:"emails,omitempty" jsonschema:"Verified email addresses."`
	Phones  []string `json:"phones,omitempty" jsonschema:"Verified phone numbers, with the country code."`
	Handles []handle `json:"handles,omitempty" jsonschema:"Verified handles."`
}

type handle struct {
	Type  string `json:"type" jsonschema:"telegram, whatsapp, signal, twitter, discord or gchat."`
	Value string `json:"value"`
}

// fact is one research fact. It has no validity range and no field naming a
// contact, so it cannot state a person edge or a range of time (MCP-022).
type fact struct {
	Predicate  string  `json:"predicate" jsonschema:"A predicate key such as job_title, birthday, lives_in, works_at, interested_in or occurrence."`
	Value      any     `json:"value,omitempty" jsonschema:"The fact's value: text, a number, true or false, or a YYYY-MM-DD date, as the predicate takes. An occurrence's value says what happened."`
	Label      *string `json:"label,omitempty" jsonschema:"The place, organization or topic, for lives_in, works_at and interested_in."`
	OccurredOn *string `json:"occurred_on,omitempty" jsonschema:"The day an occurrence happened, YYYY-MM-DD."`
}

func (f fact) input() mcpknowledge.FactInput {
	return mcpknowledge.FactInput{Predicate: f.Predicate, Value: f.Value, Label: f.Label, OccurredOn: f.OccurredOn}
}

// research is submit_research's shape check and handler.
type research struct {
	deps ResearchToolDeps
}

// refuse is a refusal of the submission's shape.
func refuse(format string, args ...any) *mcp.ToolError {
	return &mcp.ToolError{Code: "invalid_research", Message: fmt.Sprintf(format, args...)}
}

// shape refuses a submission for its shape alone, before the research lock
// and any lookup, so a refusal never depends on what the CRM holds
// (MCP-022.shape-only). It reads the predicate catalog and nothing else.
func (r *research) shape(ctx context.Context, in submitResearchInput) error {
	name := strings.TrimSpace(in.Person.Name)
	if matching.NormalizePersonName(name) == "" {
		return refuse("person.name has no letters or digits. Give the person's name.")
	}
	if utf8.RuneCountInString(name) > maxFullName {
		return refuse("person.name is longer than %d characters. Shorten it.", maxFullName)
	}
	if _, err := in.Person.methods(); err != nil {
		return err
	}
	if len(in.Facts) > maxFacts {
		return refuse("facts holds %d facts; a submission takes at most %d. Split them over several submissions, each with its own request_id.", len(in.Facts), maxFacts)
	}
	for i, f := range in.Facts {
		if err := r.checkFact(ctx, f); err != nil {
			var te *mcp.ToolError
			if errors.As(err, &te) {
				return &mcp.ToolError{Code: te.Code, Message: fmt.Sprintf("facts[%d]: %s", i, te.Message)}
			}
			return err
		}
	}
	return nil
}

// checkFact refuses a fact outside the research fact set: a label for any
// predicate but lives_in, works_at and interested_in, any other edge, or a
// fact seam S3 refuses for the fact alone.
func (r *research) checkFact(ctx context.Context, f fact) error {
	if !slices.Contains(labelPredicates, f.Predicate) {
		if f.Label != nil {
			return refuse("label is for lives_in, works_at and interested_in only. Put other findings in note.")
		}
		p, err := r.deps.Predicates.GetPredicate(ctx, f.Predicate)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return fmt.Errorf("load predicate: %w", err)
		}
		if err == nil && p.Kind == repository.PredicateKindEdge {
			return refuse("%s is a relationship, and submit_research takes no relationship but lives_in, works_at and interested_in. Put it in note.", f.Predicate)
		}
	}
	return r.deps.Facts.CheckFact(ctx, f.input())
}

// methods returns the person's identifiers as the contact methods they
// become, each once, after the method rules a new contact's methods meet. It
// refuses a person with no identifier, an identifier of a type the lookup
// table does not name, and one that normalizes to empty or that a method
// rule refuses.
func (p person) methods() ([]service.ContactMethodInput, error) {
	var given []service.ContactMethodInput
	for _, v := range p.Emails {
		given = append(given, service.ContactMethodInput{Type: string(repository.ContactMethodEmail), Value: v})
	}
	for _, v := range p.Phones {
		given = append(given, service.ContactMethodInput{Type: string(repository.ContactMethodPhone), Value: v})
	}
	for _, h := range p.Handles {
		if _, ok := lookupTypes[repository.ContactMethodType(h.Type)]; !ok {
			return nil, refuse("handle type %q is not one the CRM stores. Use telegram, whatsapp, signal, twitter, discord or gchat, or put the handle in note.", h.Type)
		}
		given = append(given, service.ContactMethodInput{Type: h.Type, Value: h.Value})
	}
	if len(given) == 0 {
		return nil, refuse("Give at least one verified identifier in person.emails, person.phones or person.handles.")
	}

	seen := map[string]bool{}
	var methods []service.ContactMethodInput
	for _, m := range given {
		normalized := repository.NormalizeContactMethodValueForUniqueness(m.Type, m.Value)
		if normalized == "" {
			return nil, refuse("The %s identifier %q is empty once normalized. Give the identifier itself.", m.Type, m.Value)
		}
		if seen[m.Type+"|"+normalized] {
			continue
		}
		seen[m.Type+"|"+normalized] = true
		methods = append(methods, m)
	}
	prepared, err := service.PrepareContactMethodInputs(methods)
	if err != nil {
		return nil, mcpcontacts.InvalidMethod(err)
	}
	return prepared, nil
}

// submit resolves the person under the research lock and, for a match or a
// new contact, adds the identifiers the contact lacks, asserts each fact with
// NoDisplace and inserts the note, all in the call's transaction. An
// ambiguous person changes nothing and answers dropped.
func (r *research) submit(ctx context.Context, env mcp.WriteEnv, in submitResearchInput) (result, error) {
	methods, err := in.Person.methods()
	if err != nil {
		return result{}, err
	}
	name := strings.TrimSpace(in.Person.Name)

	if err := r.deps.Calls.LockResearchTx(ctx, env.Tx); err != nil {
		return result{}, fmt.Errorf("take research lock: %w", err)
	}
	contactID, resolved, err := r.resolve(ctx, env.Tx, name, methods)
	if err != nil {
		return result{}, err
	}
	switch resolved {
	case ambiguous:
		return dropped, nil
	case create:
		c, _, err := r.deps.Contacts.CreateContactTx(ctx, env.Tx, repository.CreateContactRequest{FullName: name}, methods)
		if err != nil {
			return result{}, fmt.Errorf("create contact: %w", err)
		}
		contactID = c.ID
	case match:
		if err := r.addMethods(ctx, env, contactID, methods); err != nil {
			return result{}, err
		}
	}

	for i, f := range in.Facts {
		if _, err := r.deps.Facts.AssertFact(ctx, env, contactID, f.input(), mcpknowledge.AssertFactOptions{NoDisplace: true}); err != nil {
			return result{}, fmt.Errorf("assert facts[%d]: %w", i, err)
		}
	}
	if note := strings.TrimSpace(in.Note); note != "" {
		if _, err := repository.NewNoteRepository(db.New(env.Tx)).CreateNoteWithSourceRef(ctx, contactID, note, repository.NoteCategoryNote, mcp.SourceRef(env.CallID)); err != nil {
			return result{}, fmt.Errorf("insert note: %w", err)
		}
	}
	return received, nil
}

// addMethods adds each method as a method of the matched contact, never as
// primary. A method the contact already holds is matched and left as it is,
// so the contact gains only the identifiers it lacked.
func (r *research) addMethods(ctx context.Context, env mcp.WriteEnv, contactID uuid.UUID, methods []service.ContactMethodInput) error {
	ops := make([]service.ContactMethodOperation, len(methods))
	for i, m := range methods {
		ops[i] = service.ContactMethodOperation{Op: service.MethodOpAdd, Type: m.Type, Value: m.Value}
	}
	_, overwrites, err := r.deps.Methods.ApplyOperationsTx(ctx, env.Tx, contactID, ops)
	if err != nil {
		return fmt.Errorf("add methods: %w", err)
	}
	for _, o := range overwrites {
		env.Record(mcp.Change{Entity: mcp.EntityContactMethod, EntityID: o.MethodID, Field: o.Field, Previous: o.Previous, Current: o.Current})
	}
	return nil
}

// resolution is how a submission's person resolves (spec "Matching").
type resolution int

const (
	ambiguous resolution = iota
	match
	create
)

// resolve applies the spec's matching rules: identifiers that point at
// exactly one live contact whose normalized name equals the submitted one
// match it; identifiers that point at one contact of another name, or at
// several, are ambiguous; identifiers that point at no contact are ambiguous
// when a live contact has the submitted name, and otherwise create a
// contact. No similarity score takes part.
func (r *research) resolve(ctx context.Context, tx pgx.Tx, name string, methods []service.ContactMethodInput) (uuid.UUID, resolution, error) {
	holders := map[uuid.UUID]string{}
	for _, m := range methods {
		found, err := Lookup(ctx, tx, r.deps.Identity, repository.ContactMethodType(m.Type), m.Value)
		if err != nil {
			return uuid.Nil, ambiguous, err
		}
		for id, fullName := range found {
			holders[id] = fullName
		}
	}
	want := matching.NormalizePersonName(name)
	switch len(holders) {
	case 0:
		names, err := r.deps.Identity.ListLiveContactFullNamesTx(ctx, tx)
		if err != nil {
			return uuid.Nil, ambiguous, fmt.Errorf("read contact names: %w", err)
		}
		for _, n := range names {
			if matching.NormalizePersonName(n) == want {
				return uuid.Nil, ambiguous, nil
			}
		}
		return uuid.Nil, create, nil
	case 1:
		for id, fullName := range holders {
			if matching.NormalizePersonName(fullName) == want {
				return id, match, nil
			}
		}
	}
	return uuid.Nil, ambiguous, nil
}
