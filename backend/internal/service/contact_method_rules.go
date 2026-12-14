package service

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"personal-crm/backend/internal/repository"

	"github.com/go-playground/validator/v10"
)

// MaxContactMethodValueLength is the longest method value the create path and
// the operations path store, counted in characters. The REST request structs'
// max tags publish it, and a handlers test holds them to it.
const MaxContactMethodValueLength = 255

// maxPhoneFamilyValueBytes is the longest phone, signal or whatsapp value,
// counted in bytes. A value of exactly this length is accepted.
const maxPhoneFamilyValueBytes = 50

var methodValueValidator = validator.New()

// ContactMethodEntryError is one method entry that breaks a per-entry rule.
// Index counts the entries PrepareContactMethodInputs keeps, a blank entry
// dropped. Field names the ContactMethodInput field, "Type" or "Value". Rule is
// "required" for a missing type, "oneof" for an unknown type and "max" for a
// value over 255 characters, the names the REST create request's validation
// tags give these rules.
type ContactMethodEntryError struct {
	Index int
	Field string
	Rule  string
}

func (e ContactMethodEntryError) Error() string {
	switch e.Rule {
	case "required":
		return fmt.Sprintf("methods[%d]: type is required", e.Index)
	case "oneof":
		return fmt.Sprintf("methods[%d]: type is not a known contact method type", e.Index)
	default:
		return fmt.Sprintf("methods[%d]: value must be at most %d characters", e.Index, MaxContactMethodValueLength)
	}
}

// ContactMethodEntryErrors is every per-entry failure of one method list, in
// entry order, a type failure before a value failure of the same entry.
type ContactMethodEntryErrors []ContactMethodEntryError

func (e ContactMethodEntryErrors) Error() string {
	messages := make([]string, len(e))
	for i, entryErr := range e {
		messages[i] = entryErr.Error()
	}
	return strings.Join(messages, "; ")
}

// PrepareContactMethodInputs applies the create path's method-list rules
// (CON-002, CON-012, CON-013, CON-015) and returns the methods to store. It
// trims each entry, strips a telegram, twitter or discord handle's leading
// "@", and drops an entry that is then blank. It refuses a missing or unknown
// type and a value over 255 characters with ContactMethodEntryErrors, which
// names every such entry. Past those it refuses, with the first failure found,
// a value ValidateContactMethodValueFormat refuses, a value that normalizes to
// empty, two entries of one type with one normalized value, and more than one
// primary.
//
// The operations path (ContactMethodService.ApplyOperations) refuses a blank
// value instead of dropping it, so it shares only the format rules and
// MaxContactMethodValueLength.
func PrepareContactMethodInputs(methods []ContactMethodInput) ([]ContactMethodInput, error) {
	if methods == nil {
		return nil, nil
	}

	prepared := make([]ContactMethodInput, 0, len(methods))
	for _, method := range methods {
		method.Type = strings.TrimSpace(method.Type)
		value := PrepareContactMethodValue(method.Type, method.Value)
		if value == "" {
			continue
		}
		method.Value = value
		prepared = append(prepared, method)
	}

	var entryErrs ContactMethodEntryErrors
	for i, method := range prepared {
		switch {
		case method.Type == "":
			entryErrs = append(entryErrs, ContactMethodEntryError{Index: i, Field: "Type", Rule: "required"})
		case !isKnownContactMethodType(method.Type):
			entryErrs = append(entryErrs, ContactMethodEntryError{Index: i, Field: "Type", Rule: "oneof"})
		}
		if utf8.RuneCountInString(method.Value) > MaxContactMethodValueLength {
			entryErrs = append(entryErrs, ContactMethodEntryError{Index: i, Field: "Value", Rule: "max"})
		}
	}
	if entryErrs != nil {
		return nil, entryErrs
	}

	normalizedByType := make(map[string]struct{}, len(prepared))
	primaryCount := 0
	for _, method := range prepared {
		normalizedValue := repository.NormalizeContactMethodValue(method.Type, method.Value)
		if normalizedValue == "" {
			return nil, fmt.Errorf("contact method %s has empty normalized value", method.Type)
		}
		key := method.Type + ":" + normalizedValue
		if _, exists := normalizedByType[key]; exists {
			return nil, fmt.Errorf("duplicate contact method value for type: %s", method.Type)
		}
		normalizedByType[key] = struct{}{}

		if method.IsPrimary {
			primaryCount++
			if primaryCount > 1 {
				return nil, errors.New("only one contact method can be primary")
			}
		}

		if err := ValidateContactMethodValueFormat(method.Type, method.Value); err != nil {
			return nil, err
		}
	}

	return prepared, nil
}

// PrepareContactMethodValue is the value the create path stores for one
// method entry of the trimmed type: the value trimmed of Unicode whitespace,
// and a telegram, twitter or discord handle's leading "@" and the whitespace
// after it removed. An empty result is a blank entry, which
// PrepareContactMethodInputs drops.
func PrepareContactMethodValue(methodType, value string) string {
	value = strings.TrimSpace(value)
	if methodType == string(repository.ContactMethodTelegram) ||
		methodType == string(repository.ContactMethodTwitter) ||
		methodType == string(repository.ContactMethodDiscord) {
		value = strings.TrimSpace(strings.TrimLeft(value, "@"))
	}
	return value
}

// ContactMethodValueFormatError is a value ValidateContactMethodValueFormat
// refuses. Its Error text is the REST API's message, which calls the inclusive
// byte limit "less than 50 characters"; a caller that states the rule to an
// agent reads Type and MaxBytes.
type ContactMethodValueFormatError struct {
	// Type is the method's type.
	Type string
	// MaxBytes is the longest value of Type, in bytes, a value of exactly
	// MaxBytes accepted, when the value broke that limit; zero when the value
	// is not an email address.
	MaxBytes int
}

func (e *ContactMethodValueFormatError) Error() string {
	if e.MaxBytes > 0 {
		return fmt.Sprintf("contact method %s must be less than %d characters", e.Type, e.MaxBytes)
	}
	return fmt.Sprintf("invalid email for contact method %s", e.Type)
}

// ValidateContactMethodValueFormat applies the per-type value format rules: a
// gchat or email value must be an email address, and a phone, signal or
// whatsapp value must be at most 50 bytes. Other types have no format rule. A
// refusal is a *ContactMethodValueFormatError.
func ValidateContactMethodValueFormat(methodType, value string) error {
	switch methodType {
	case string(repository.ContactMethodEmail),
		string(repository.ContactMethodGChat):
		// best-effort: the validator's error says only that the value is not an email address, which the returned error states.
		if err := methodValueValidator.Var(value, "email"); err != nil {
			return &ContactMethodValueFormatError{Type: methodType}
		}
	case string(repository.ContactMethodPhone),
		string(repository.ContactMethodSignal),
		string(repository.ContactMethodWhatsApp):
		if len(value) > maxPhoneFamilyValueBytes {
			return &ContactMethodValueFormatError{Type: methodType, MaxBytes: maxPhoneFamilyValueBytes}
		}
	}
	return nil
}
