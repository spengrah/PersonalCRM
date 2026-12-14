package mcpcontacts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"personal-crm/backend/internal/cadence"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
)

// maxFullName is CON-002's bound on full_name, in characters. Its other copy
// is the validate tags of handlers.CreateContactRequest and
// UpdateContactRequest: package service holds no definition of it for both
// to call.
const maxFullName = 255

// validateFullName applies CON-002's full_name rule: required, 1 to 255
// characters.
func validateFullName(name string) error {
	if name == "" {
		return &mcp.ToolError{Code: "invalid_full_name", Message: "full_name is empty. Give the contact's name."}
	}
	if utf8.RuneCountInString(name) > maxFullName {
		return &mcp.ToolError{Code: "invalid_full_name", Message: fmt.Sprintf("full_name is longer than %d characters. Shorten it.", maxFullName)}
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

// recordContact records each contact field the patch overwrote.
func recordContact(env mcp.WriteEnv, contactID uuid.UUID, overwrites []service.ContactOverwrite) {
	for _, o := range overwrites {
		env.Record(mcp.Change{Entity: mcp.EntityContact, EntityID: contactID, Field: o.Field, Previous: o.Previous, Current: o.Current})
	}
}

// recordMethods records each method field the operations overwrote, the
// method a new primary demotes included.
func recordMethods(env mcp.WriteEnv, overwrites []service.MethodOverwrite) {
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

// methodError turns a refusal of ContactMethodService.ApplyOperationsTx into
// a tool error, and passes any other error through.
func methodError(err error) error {
	switch {
	case errors.Is(err, service.ErrContactNotFound):
		return errContactNotFound
	case errors.Is(err, service.ErrMethodNotOwned):
		return errMethodNotFound
	case errors.Is(err, service.ErrInvalidOperations):
		return &mcp.ToolError{Code: "invalid_method", Message: err.Error()}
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
	FullName string        `json:"full_name" jsonschema:"The contact's full name, at most 255 characters."`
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
			return contactResult{}, &mcp.ToolError{Code: "invalid_method", Message: err.Error() + ". Correct the method and retry."}
		}
		c, _, err := contacts.CreateContactTx(ctx, env.Tx, repository.CreateContactRequest{FullName: in.FullName}, methods)
		if err != nil {
			return contactResult{}, err
		}
		return toContactResult(c), nil
	}
}

// updateContactInput is update_contact's input. A field left out keeps its
// stored value; the schema refuses null, and the handler refuses an empty
// value, so no call clears a field. fullNameSet and cadenceSet record which
// fields the call gave, which an empty string cannot.
type updateContactInput struct {
	mcp.WriteCall
	ContactID uuid.UUID `json:"contact_id" jsonschema:"The contact's id, from search_contacts."`
	FullName  string    `json:"full_name,omitempty" jsonschema:"The new full name, at most 255 characters. Omit to keep the stored name."`
	Cadence   string    `json:"cadence,omitempty" jsonschema:"How often Spencer wants to be in touch: weekly, biweekly, monthly, quarterly, biannual or annual. Omit to keep the stored cadence."`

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
				return contactResult{}, &mcp.ToolError{Code: "invalid_cadence", Message: fmt.Sprintf("cadence %q is not a cadence. Use weekly, biweekly, monthly, quarterly, biannual or annual.", in.Cadence)}
			}
			patch.Cadence = &in.Cadence
		}
		c, overwrites, err := contacts.PatchContactTx(ctx, env.Tx, in.ContactID, patch)
		if errors.Is(err, db.ErrNotFound) {
			return contactResult{}, errContactNotFound
		}
		if err != nil {
			return contactResult{}, err
		}
		recordContact(env, c.ID, overwrites)
		return toContactResult(c), nil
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
				return methodResult{}, &mcp.ToolError{Code: "invalid_method", Message: err.Error() + "."}
			}
		}
		result, overwrites, err := methods.ApplyOperationsTx(ctx, env.Tx, in.ContactID, []service.ContactMethodOperation{
			{Op: service.MethodOpAdd, Type: in.Type, Value: in.Value},
		})
		if err != nil {
			return methodResult{}, methodError(err)
		}
		recordMethods(env, overwrites)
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
		// The lock holds the method until the call's transaction ends, so no
		// other transaction changes its type or removes it before the
		// service applies the operations. An update names the type it
		// writes, and the tool writes the type it read here.
		target, err := repository.NewContactMethodRepository(db.New(env.Tx)).GetContactMethodByContactForUpdate(ctx, in.ContactID, in.MethodID)
		if errors.Is(err, db.ErrNotFound) {
			return methodResult{}, errMethodNotFound
		}
		if err != nil {
			return methodResult{}, err
		}
		var ops []service.ContactMethodOperation
		if in.Value != "" {
			if err := service.ValidateContactMethodValueFormat(target.Type, in.Value); err != nil {
				return methodResult{}, &mcp.ToolError{Code: "invalid_method", Message: err.Error() + "."}
			}
			ops = append(ops, service.ContactMethodOperation{Op: service.MethodOpUpdate, MethodID: &in.MethodID, Type: target.Type, Value: in.Value})
		}
		if in.MakePrimary {
			ops = append(ops, service.ContactMethodOperation{Op: service.MethodOpSetPrimary, MethodID: &in.MethodID})
		}
		result, overwrites, err := methods.ApplyOperationsTx(ctx, env.Tx, in.ContactID, ops)
		if err != nil {
			return methodResult{}, methodError(err)
		}
		recordMethods(env, overwrites)
		return toMethodResult(result)
	}
}
