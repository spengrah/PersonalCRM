package mcpcontacts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"personal-crm/backend/internal/cadence"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
)

// MaxFullName is CON-002's bound on a contact's full name, in characters,
// for every tool that names a contact. Its other copy is the validate tags of
// handlers.CreateContactRequest and UpdateContactRequest, which
// TestFullNameBoundMatchesREST holds equal to it: package service holds no
// definition of it for both to call.
const MaxFullName = 255

// validateFullName applies CON-002's full_name rule: required, 1 to 255
// characters. A name of only whitespace is refused as an empty one is: it
// would leave the contact with no visible name (MCP-014.no-clearing).
func validateFullName(name string) error {
	if strings.TrimSpace(name) == "" {
		return &mcp.ToolError{Code: "invalid_full_name", Message: "full_name is empty or only whitespace. Give the contact's name."}
	}
	if utf8.RuneCountInString(name) > MaxFullName {
		return &mcp.ToolError{Code: "invalid_full_name", Message: fmt.Sprintf("full_name is longer than %d characters. Shorten it.", MaxFullName)}
	}
	return nil
}

// methodTypes lists the contact method types (CON-011) for tool text.
var methodTypes = func() string {
	names := make([]string, len(repository.ContactMethodTypes))
	for i, t := range repository.ContactMethodTypes {
		names[i] = string(t)
	}
	return strings.Join(names, ", ")
}()

// RecordContact records each contact field the patch overwrote.
func RecordContact(env mcp.WriteEnv, contactID uuid.UUID, overwrites []service.ContactOverwrite) {
	for _, o := range overwrites {
		env.Record(mcp.Change{Entity: mcp.EntityContact, EntityID: contactID, Field: o.Field, Previous: o.Previous, Current: o.Current})
	}
}

// RecordMethods records each method field the operations overwrote, the
// method a new primary demotes included.
func RecordMethods(env mcp.WriteEnv, overwrites []service.MethodOverwrite) {
	for _, o := range overwrites {
		env.Record(mcp.Change{Entity: mcp.EntityContactMethod, EntityID: o.MethodID, Field: o.Field, Previous: o.Previous, Current: o.Current})
	}
}

// errMethodNotFound answers a call whose method is not one of the contact's:
// a wrong method_id, or a method another change removed or replaced while
// the call ran.
var errMethodNotFound = &mcp.ToolError{
	Code:    "method_not_found",
	Message: "The method is not one of the contact's methods, or another change removed or replaced it while this call ran. Call get_contact for the same contact_id and retry with a method id it returns.",
}

// toMethodResult converts the result of a method tool's one requested
// change, the first operation. The service leaves the result's Method nil
// when another transaction removed the method after the service read it and
// before it read the methods back.
func toMethodResult(result *service.ApplyContactMethodsResult) (methodResult, error) {
	r := result.Results[0]
	if r.Method == nil {
		return methodResult{}, errMethodNotFound
	}
	return methodResult{Outcome: r.Outcome, Method: toMethod(*r.Method)}, nil
}

// InvalidMethod is the tool error for a method a method rule refuses. A
// format refusal is stated as its rule is defined, from the
// *service.ContactMethodValueFormatError's fields: its Error text is the REST
// API's, which states the inclusive byte limit loosely.
func InvalidMethod(err error) *mcp.ToolError {
	message := err.Error()
	var format *service.ContactMethodValueFormatError
	if errors.As(err, &format) {
		message = fmt.Sprintf("a %s value must be an email address", format.Type)
		if format.MaxBytes > 0 {
			message = fmt.Sprintf("a %s value must be at most %d bytes", format.Type, format.MaxBytes)
		}
	}
	return &mcp.ToolError{Code: "invalid_method", Message: message + ". Correct the method and retry."}
}

// errDuplicateMethodValue answers a create_contact call whose methods hold
// one value twice as the database compares values.
var errDuplicateMethodValue = &mcp.ToolError{
	Code:    "invalid_method",
	Message: "Two of the methods have the same value once normalized, such as one phone number written with and without a leading +. Give each method once.",
}

// methodError turns a refusal of a ContactMethodService write into a tool
// error, and passes any other error through.
func methodError(err error) error {
	var format *service.ContactMethodValueFormatError
	switch {
	case errors.Is(err, service.ErrContactNotFound):
		return ErrContactNotFound
	case errors.Is(err, service.ErrMethodNotOwned), errors.Is(err, service.ErrContactMethodNotFound):
		return errMethodNotFound
	case errors.As(err, &format), errors.Is(err, service.ErrInvalidOperations):
		return InvalidMethod(err)
	}
	return err
}

type methodInput struct {
	Type      string `json:"type" jsonschema:"The method type, from the tool description."`
	Value     string `json:"value" jsonschema:"An email address, a phone number, or a handle."`
	IsPrimary bool   `json:"is_primary,omitempty" jsonschema:"true for the method to reach the contact by first. At most one."`
}

type createContactInput struct {
	mcp.WriteCall
	FullName string        `json:"full_name" jsonschema:"The contact's full name."`
	Methods  []methodInput `json:"methods,omitempty"`
}

// contactResult is a contact as create_contact and update_contact return it.
type contactResult struct {
	ID        uuid.UUID `json:"id"`
	FullName  string    `json:"full_name"`
	Cadence   *string   `json:"cadence,omitempty"`
	ContactBy *string   `json:"contact_by,omitempty"`
	Methods   []method  `json:"methods"`
}

func toContactResult(c *repository.Contact) contactResult {
	out := contactResult{ID: c.ID, FullName: c.FullName, Cadence: c.Cadence, ContactBy: date(c.ContactBy), Methods: make([]method, len(c.Methods))}
	for i, m := range c.Methods {
		out.Methods[i] = toMethod(m)
	}
	return out
}

func createContact(contacts *service.ContactService) func(context.Context, mcp.WriteEnv, createContactInput) (contactResult, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in createContactInput) (contactResult, error) {
		if err := validateFullName(in.FullName); err != nil {
			return contactResult{}, err
		}
		inputs := make([]service.ContactMethodInput, len(in.Methods))
		for i, m := range in.Methods {
			inputs[i] = service.ContactMethodInput{Type: m.Type, Value: m.Value, IsPrimary: m.IsPrimary}
		}
		methods, err := service.PrepareContactMethodInputs(inputs)
		if err != nil {
			return contactResult{}, InvalidMethod(err)
		}
		c, _, err := contacts.CreateContactTx(ctx, env.Tx, repository.CreateContactRequest{FullName: in.FullName}, methods)
		if errors.Is(err, service.ErrDuplicateMethodValue) {
			return contactResult{}, errDuplicateMethodValue
		}
		if err != nil {
			return contactResult{}, err
		}
		RecordCreatedContact(env, c)
		return toContactResult(c), nil
	}
}

// RecordCreatedContact records a contact a call created and each method it
// created with it, the contact first, so revert_call removes the methods
// before the contact.
func RecordCreatedContact(env mcp.WriteEnv, c *repository.Contact) {
	env.Record(mcp.Change{Entity: mcp.EntityContact, EntityID: c.ID, Field: mcp.FieldRow, Current: mcp.ContactRowOf(c)})
	for _, m := range c.Methods {
		recordCreatedMethod(env, m)
	}
}

// RecordCreatedMethods records each method the operations created.
func RecordCreatedMethods(env mcp.WriteEnv, result *service.ApplyContactMethodsResult) {
	for _, r := range result.Results {
		if r.Outcome == service.MethodOutcomeCreated && r.Method != nil {
			recordCreatedMethod(env, *r.Method)
		}
	}
}

// recordCreatedMethod records a method a call created.
func recordCreatedMethod(env mcp.WriteEnv, m repository.ContactMethod) {
	env.Record(mcp.Change{Entity: mcp.EntityContactMethod, EntityID: m.ID, Field: mcp.FieldRow, Current: mcp.MethodRowOf(m)})
}

// updateContactInput is update_contact's input. A field left out keeps its
// stored value; the schema refuses null, and the handler refuses an empty
// value, so no call clears a field. fullNameSet and cadenceSet record which
// fields the call gave, which an empty string cannot.
type updateContactInput struct {
	mcp.WriteCall
	ContactID uuid.UUID `json:"contact_id" jsonschema:"The contact's id, from search_contacts."`
	FullName  string    `json:"full_name,omitempty" jsonschema:"The new full name. Omit to keep the stored name."`
	Cadence   string    `json:"cadence,omitempty" jsonschema:"How often Spencer wants to be in touch, such as weekly, monthly or annual. Omit to keep the stored cadence."`

	fullNameSet, cadenceSet bool
}

func (in *updateContactInput) UnmarshalJSON(b []byte) error {
	type fields updateContactInput
	if err := json.Unmarshal(b, (*fields)(in)); err != nil {
		return err
	}
	var given map[string]json.RawMessage
	if err := json.Unmarshal(b, &given); err != nil {
		return err
	}
	_, in.fullNameSet = given["full_name"]
	_, in.cadenceSet = given["cadence"]
	return nil
}

func updateContact(contacts *service.ContactService) func(context.Context, mcp.WriteEnv, updateContactInput) (contactResult, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in updateContactInput) (contactResult, error) {
		var patch service.ContactPatch
		if in.fullNameSet {
			if err := validateFullName(in.FullName); err != nil {
				return contactResult{}, err
			}
			patch.FullName = &in.FullName
		}
		if in.cadenceSet {
			if _, err := cadence.ParseCadence(in.Cadence); err != nil {
				return contactResult{}, &mcp.ToolError{Code: "invalid_cadence", Message: fmt.Sprintf("cadence %q is not a cadence. Use one such as %s, %s or %s, or omit cadence to keep the stored one.", in.Cadence, cadence.CadenceWeekly, cadence.CadenceMonthly, cadence.CadenceAnnual)}
			}
			patch.Cadence = &in.Cadence
		}
		c, overwrites, err := contacts.PatchContactTx(ctx, env.Tx, in.ContactID, patch)
		if errors.Is(err, db.ErrNotFound) {
			return contactResult{}, ErrContactNotFound
		}
		if err != nil {
			return contactResult{}, err
		}
		RecordContact(env, c.ID, overwrites)
		return toContactResult(c), nil
	}
}

type contactClockInput struct {
	mcp.WriteCall
	ContactID uuid.UUID `json:"contact_id" jsonschema:"The contact's id, from search_contacts or list_contacts."`
}

// clockResult is the contact cadence clock skip_cycle and undo_skip return.
type clockResult struct {
	ContactID     uuid.UUID  `json:"contact_id"`
	Cadence       *string    `json:"cadence"`
	ContactBy     *string    `json:"contact_by"`
	LastSkippedAt *time.Time `json:"last_skipped_at"`
}

func toClockResult(c *repository.Contact) clockResult {
	return clockResult{
		ContactID:     c.ID,
		Cadence:       c.Cadence,
		ContactBy:     date(c.ContactBy),
		LastSkippedAt: c.LastSkippedAt,
	}
}

func skipCycle(contacts *service.ContactService) func(context.Context, mcp.WriteEnv, contactClockInput) (clockResult, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in contactClockInput) (clockResult, error) {
		c, overwrites, err := contacts.SkipCycleTx(ctx, env.Tx, in.ContactID)
		switch {
		case errors.Is(err, db.ErrNotFound):
			return clockResult{}, ErrContactNotFound
		case errors.Is(err, service.ErrSkipRequiresCadence):
			return clockResult{}, &mcp.ToolError{
				Code:    "no_cadence",
				Message: "This contact has no cadence set, so there is no cycle to skip. Set a cadence with update_contact first.",
			}
		case err != nil:
			return clockResult{}, err
		}
		RecordContact(env, c.ID, overwrites)
		return toClockResult(c), nil
	}
}

func undoSkip(contacts *service.ContactService) func(context.Context, mcp.WriteEnv, contactClockInput) (clockResult, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in contactClockInput) (clockResult, error) {
		c, overwrites, err := contacts.UndoSkipTx(ctx, env.Tx, in.ContactID)
		switch {
		case errors.Is(err, db.ErrNotFound):
			return clockResult{}, ErrContactNotFound
		case errors.Is(err, service.ErrUndoSkipUnavailable):
			return clockResult{}, &mcp.ToolError{
				Code:    "undo_skip_unavailable",
				Message: "No undoable skip is active for this contact: either it was not skipped or today is already on or after the skipped-to date.",
			}
		case err != nil:
			return clockResult{}, err
		}
		RecordContact(env, c.ID, overwrites)
		return toClockResult(c), nil
	}
}

type addMethodInput struct {
	mcp.WriteCall
	ContactID uuid.UUID `json:"contact_id" jsonschema:"The contact's id, from search_contacts."`
	Type      string    `json:"type" jsonschema:"The method type, from the tool description."`
	Value     string    `json:"value" jsonschema:"An email address, a phone number, or a handle."`
}

// methodResult is the method a method tool added, found or changed.
type methodResult struct {
	// Outcome is created, matched_existing (the contact already held the
	// value), updated or no_op.
	Outcome string `json:"outcome"`
	Method  method `json:"method"`
}

func addContactMethod(methods *service.ContactMethodService) func(context.Context, mcp.WriteEnv, addMethodInput) (methodResult, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in addMethodInput) (methodResult, error) {
		// As the REST operations path: the format rules apply to a value
		// given, and the service refuses a blank one.
		if in.Value != "" {
			if err := service.ValidateContactMethodValueFormat(in.Type, in.Value); err != nil {
				return methodResult{}, InvalidMethod(err)
			}
		}
		result, overwrites, err := methods.ApplyOperationsTx(ctx, env.Tx, in.ContactID, []service.ContactMethodOperation{
			{Op: service.MethodOpAdd, Type: in.Type, Value: in.Value},
		})
		if err != nil {
			return methodResult{}, methodError(err)
		}
		RecordMethods(env, overwrites)
		RecordCreatedMethods(env, result)
		return toMethodResult(result)
	}
}

type updateMethodInput struct {
	mcp.WriteCall
	ContactID   uuid.UUID `json:"contact_id" jsonschema:"The contact's id, from search_contacts."`
	MethodID    uuid.UUID `json:"method_id" jsonschema:"The method's id, from get_contact."`
	Value       string    `json:"value,omitempty" jsonschema:"The method's new value, of the same type. Omit to keep the value."`
	MakePrimary bool      `json:"make_primary,omitempty" jsonschema:"true to make this the contact's primary method; the current primary stops being primary."`
}

func updateContactMethod(methods *service.ContactMethodService) func(context.Context, mcp.WriteEnv, updateMethodInput) (methodResult, error) {
	return func(ctx context.Context, env mcp.WriteEnv, in updateMethodInput) (methodResult, error) {
		if in.Value == "" && !in.MakePrimary {
			return methodResult{}, &mcp.ToolError{Code: "nothing_to_change", Message: "Give a new value, make_primary: true, or both."}
		}
		result, overwrites, err := methods.UpdateMethodTx(ctx, env.Tx, in.ContactID, in.MethodID, in.Value, in.MakePrimary)
		if err != nil {
			return methodResult{}, methodError(err)
		}
		RecordMethods(env, overwrites)
		return toMethodResult(result)
	}
}
