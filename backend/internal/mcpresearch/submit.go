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

// labelPredicates are the only predicates a research fact gives a label: no
// other edge is in the research fact set.
var labelPredicates = []string{"lives_in", "works_at", "interested_in"}

// submitResearchInput names no CRM object: the person is given only by what
// an agent can find outside the CRM (MCP-022.no-crm-references).
type submitResearchInput struct {
	mcp.WriteCall
	Person person `json:"person"`
	Facts  []fact `json:"facts,omitempty" jsonschema:"Facts about the person."`
	Note   string `json:"note,omitempty" jsonschema:"Your findings in prose, with the source of each and its links."`
}

type person struct {
	Name    string   `json:"name" jsonschema:"The person's full name."`
	Emails  []string `json:"emails,omitempty" jsonschema:"Verified email addresses."`
	Phones  []string `json:"phones,omitempty" jsonschema:"Verified phone numbers, with the country code."`
	Handles []handle `json:"handles,omitempty" jsonschema:"Verified handles."`
}

type handle struct {
	Type  string `json:"type" jsonschema:"A handle type the tool description lists."`
	Value string `json:"value"`
}

// fact is one research fact. It has no validity range and no field naming a
// contact, so it cannot state a person edge or a range of time (MCP-022).
type fact struct {
	Predicate  string  `json:"predicate" jsonschema:"A predicate key such as job_title, birthday, lives_in, works_at, interested_in or occurrence."`
	Value      any     `json:"value,omitempty" jsonschema:"The fact's value: text, a number, true or false, or a YYYY-MM-DD date, as the predicate takes. Leave it out for a predicate that takes label. An occurrence's value says briefly what happened; put the detail in note."`
	Label      *string `json:"label,omitempty" jsonschema:"The place, organization or topic, for a predicate the tool description gives a label."`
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
	if utf8.RuneCountInString(name) > mcpcontacts.MaxFullName {
		return refuse("person.name is longer than %d characters. Shorten it.", mcpcontacts.MaxFullName)
	}
	if _, err := in.Person.methods(); err != nil {
		return err
	}
	if len(in.Facts) > maxFacts {
		return refuse("facts holds %d facts; a submission takes at most %d. Split them over several submissions, each with its own request_id.", len(in.Facts), maxFacts)
	}
	if len(in.Facts) == 0 {
		return nil
	}
	taken, err := r.predicates(ctx)
	if err != nil {
		return err
	}
	for i, f := range in.Facts {
		if err := r.checkFact(ctx, taken, f); err != nil {
			var te *mcp.ToolError
			if errors.As(err, &te) {
				return &mcp.ToolError{Code: te.Code, Message: fmt.Sprintf("facts[%d]: %s", i, te.Message)}
			}
			return err
		}
	}
	return nil
}

// predicates are the keys of the predicates a research fact takes, in
// catalog order: of those an agent may assert (seam S3's Offered), each fact
// predicate and each edge in labelPredicates.
func (r *research) predicates(ctx context.Context) ([]string, error) {
	curated, err := r.deps.Predicates.ListCurated(ctx)
	if err != nil {
		return nil, fmt.Errorf("list predicates: %w", err)
	}
	var keys []string
	for i := range curated {
		p := &curated[i]
		if mcpknowledge.Offered(p) && (p.Kind == repository.PredicateKindFact || slices.Contains(labelPredicates, p.Key)) {
			keys = append(keys, p.Key)
		}
	}
	return keys, nil
}

// checkFact refuses a fact outside the research fact set, naming only what
// the research fact set holds: a label for a predicate outside
// labelPredicates, a predicate outside taken, or occurred_on for a predicate
// but occurrence. A fact inside it goes to seam S3, which refuses a value or
// day of the wrong form.
func (r *research) checkFact(ctx context.Context, taken []string, f fact) error {
	if f.Label != nil && !slices.Contains(labelPredicates, f.Predicate) {
		return refuse("label is for %s only. Put other findings in note.", orList(labelPredicates))
	}
	if !slices.Contains(taken, f.Predicate) {
		return refuse("predicate %q is not one submit_research takes. Use one of %s, or put the finding in note.", f.Predicate, strings.Join(taken, ", "))
	}
	if f.OccurredOn != nil && f.Predicate != mcpknowledge.PredicateOccurrence {
		return refuse("occurred_on is for occurrence only. Put when a fact began or ended in note.")
	}
	return r.deps.Facts.CheckFact(ctx, f.input())
}

// methods returns the person's identifiers as the contact methods they
// become, each once, after the method rules a new contact's methods meet. It
// refuses a person with no identifier and a handle of a type lookupTypes does
// not take. It refuses an identifier that is blank, or that the create path
// would store under another normalized value than the identifier's own (a
// value padded with a tab, or a space after a handle's @), so the contact
// methods looked up and stored are the identifiers given.
func (p person) methods() ([]service.ContactMethodInput, error) {
	var given []service.ContactMethodInput
	for _, v := range p.Emails {
		given = append(given, service.ContactMethodInput{Type: string(repository.ContactMethodEmail), Value: v})
	}
	for _, v := range p.Phones {
		given = append(given, service.ContactMethodInput{Type: string(repository.ContactMethodPhone), Value: v})
	}
	for _, h := range p.Handles {
		if !isHandleType(h.Type) {
			return nil, refuse("handle type %q is not one the CRM stores. Use %s, or put the handle in note.", h.Type, orList(handleTypes))
		}
		given = append(given, service.ContactMethodInput{Type: h.Type, Value: h.Value})
	}
	if len(given) == 0 {
		return nil, refuse("Give at least one verified identifier in person.emails, person.phones or person.handles.")
	}

	seen := map[string]bool{}
	var methods []service.ContactMethodInput
	for _, m := range given {
		key := repository.NormalizeContactMethodValueForUniqueness(m.Type, m.Value)
		stored := service.PrepareContactMethodValue(m.Type, m.Value)
		if key == "" || stored == "" {
			return nil, refuse("The %s identifier %q is blank. Give the identifier itself.", m.Type, m.Value)
		}
		if repository.NormalizeContactMethodValueForUniqueness(m.Type, stored) != key {
			return nil, refuse("The %s identifier %q would be stored as %q. Give the identifier with no tab or other blank around it and no space after its @.", m.Type, m.Value, stored)
		}
		if seen[m.Type+"|"+key] {
			continue
		}
		seen[m.Type+"|"+key] = true
		methods = append(methods, m)
	}
	prepared, err := service.PrepareContactMethodInputs(methods)
	var entryErrs service.ContactMethodEntryErrors
	if errors.As(err, &entryErrs) {
		m := methods[entryErrs[0].Index]
		return nil, refuse("The %s identifier %q is longer than %d characters. Give the identifier itself.", m.Type, m.Value, service.MaxContactMethodValueLength)
	}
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
		mcpcontacts.RecordCreatedContact(env, c)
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
		n, err := repository.NewNoteRepository(db.New(env.Tx)).CreateNoteWithSourceRef(ctx, contactID, note, repository.NoteCategoryNote, mcp.SourceRef(env.CallID))
		if err != nil {
			return result{}, fmt.Errorf("insert note: %w", err)
		}
		env.Record(mcp.Change{Entity: mcp.EntityNote, EntityID: n.ID, Field: mcp.FieldRow, Current: mcp.NoteRowOf(n)})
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
	added, overwrites, err := r.deps.Methods.ApplyOperationsTx(ctx, env.Tx, contactID, ops)
	if err != nil {
		return fmt.Errorf("add methods: %w", err)
	}
	// Seam S2: an add that does not ask for primary overwrites nothing.
	// Research overwrites nothing, so an overwrite fails the call and rolls
	// its transaction back.
	if len(overwrites) > 0 {
		return fmt.Errorf("add methods: adding non-primary methods overwrote %d method fields", len(overwrites))
	}
	mcpcontacts.RecordCreatedMethods(env, added)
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
