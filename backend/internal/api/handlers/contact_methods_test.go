package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// spec: CON-015.blank-valued-entries-dropped
func TestNormalizeContactMethodRequests(t *testing.T) {
	methods, err := service.PrepareContactMethodInputs([]service.ContactMethodInput{
		{Type: " twitter ", Value: " @handle "},
		{Type: "telegram", Value: "   "},
		{Type: "email", Value: "person@example.com"},
	})
	require.NoError(t, err)
	require.Len(t, methods, 2)
	assert.Equal(t, "twitter", methods[0].Type)
	assert.Equal(t, "handle", methods[0].Value)
	assert.Equal(t, "email", methods[1].Type)
	assert.Equal(t, "person@example.com", methods[1].Value)
}

func TestValidateContactMethods_DuplicateTypesAllowed(t *testing.T) {
	_, err := service.PrepareContactMethodInputs([]service.ContactMethodInput{
		{Type: "email", Value: "one@example.com"},
		{Type: "email", Value: "two@example.com"},
	})
	assert.NoError(t, err)
}

// spec: CON-015.two-entries-same-type
func TestValidateContactMethods_DuplicateNormalizedValuePerType(t *testing.T) {
	_, err := service.PrepareContactMethodInputs([]service.ContactMethodInput{
		{Type: "email", Value: "Person@Example.com"},
		{Type: "email", Value: " person@example.com "},
	})
	assert.Error(t, err)
}

// spec: CON-015.more-than-one-entry
func TestValidateContactMethods_MultiplePrimary(t *testing.T) {
	_, err := service.PrepareContactMethodInputs([]service.ContactMethodInput{
		{Type: "email", Value: "one@example.com", IsPrimary: true},
		{Type: "phone", Value: "+1-555-0100", IsPrimary: true},
	})
	assert.Error(t, err)
}

func TestValidateContactMethods_EmailValidation(t *testing.T) {
	_, err := service.PrepareContactMethodInputs([]service.ContactMethodInput{
		{Type: "email", Value: "not-an-email"},
	})
	assert.Error(t, err)
}

func TestValidateContactMethods_PhoneLength(t *testing.T) {
	_, err := service.PrepareContactMethodInputs([]service.ContactMethodInput{
		{Type: "phone", Value: strings.Repeat("1", 51)},
	})
	assert.Error(t, err)
}

func TestValidateContactMethods_WhatsAppValid(t *testing.T) {
	_, err := service.PrepareContactMethodInputs([]service.ContactMethodInput{
		{Type: "whatsapp", Value: "+1-555-123-4567"},
	})
	assert.NoError(t, err)
}

func TestValidateContactMethods_WhatsAppLength(t *testing.T) {
	_, err := service.PrepareContactMethodInputs([]service.ContactMethodInput{
		{Type: "whatsapp", Value: strings.Repeat("1", 51)},
	})
	assert.Error(t, err)
}

// spec: CON-015.email-family-values-valid
func TestValidateContactMethods_GChatValidation(t *testing.T) {
	_, err := service.PrepareContactMethodInputs([]service.ContactMethodInput{
		{Type: "gchat", Value: "not-an-email"},
	})
	assert.Error(t, err)
}

// spec: CON-015.phone-family-values-limited
func TestValidateContactMethods_SignalLength(t *testing.T) {
	_, err := service.PrepareContactMethodInputs([]service.ContactMethodInput{
		{Type: "signal", Value: strings.Repeat("1", 50)},
	})
	assert.NoError(t, err)

	_, err = service.PrepareContactMethodInputs([]service.ContactMethodInput{
		{Type: "signal", Value: strings.Repeat("1", 51)},
	})
	assert.Error(t, err)
}

// The validate tags of ContactMethodRequest and ContactMethodOperation publish
// the method type set and value limit in the generated API docs, and a struct
// tag cannot name a Go constant, so this test holds them to the definitions
// package service enforces.
func TestContactMethodRequestTagsMatchServiceRules(t *testing.T) {
	t.Parallel()
	knownTypes := make([]string, len(repository.ContactMethodTypes))
	for i, methodType := range repository.ContactMethodTypes {
		knownTypes[i] = string(methodType)
	}

	for _, wire := range []reflect.Type{reflect.TypeOf(ContactMethodRequest{}), reflect.TypeOf(ContactMethodOperation{})} {
		t.Run(wire.Name(), func(t *testing.T) {
			typeField, ok := wire.FieldByName("Type")
			require.True(t, ok)
			assert.ElementsMatch(t, knownTypes, strings.Fields(validateTagRule(t, typeField, "oneof")))

			valueField, ok := wire.FieldByName("Value")
			require.True(t, ok)
			assert.Equal(t, strconv.Itoa(service.MaxContactMethodValueLength), validateTagRule(t, valueField, "max"))
		})
	}
}

// validateTagRule returns the parameter of the named rule in the field's
// validate tag.
func validateTagRule(t *testing.T, field reflect.StructField, rule string) string {
	t.Helper()
	for _, part := range strings.Split(field.Tag.Get("validate"), ",") {
		if param, found := strings.CutPrefix(part, rule+"="); found {
			return param
		}
	}
	t.Fatalf("%s has no %s rule in its validate tag", field.Name, rule)
	return ""
}

// unreachableApplier fails the test when the handler calls the service.
type unreachableApplier struct{ t *testing.T }

func (a unreachableApplier) ApplyOperations(context.Context, uuid.UUID, []service.ContactMethodOperation) (*service.ApplyContactMethodsResult, error) {
	a.t.Fatal("the handler called the service for an operation its validation refuses")
	return nil, nil
}

// The service refuses a value over the limit too, for callers that bypass the
// handler; REST answers it from the request's validation, before the service.
func TestApplyOperationsHandler_ValueOverLimitRefusedByRequestValidation(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/contacts/:id/methods", NewContactMethodHandler(unreachableApplier{t: t}).ApplyOperations)

	body, err := json.Marshal(map[string]any{"operations": []map[string]any{
		{"op": "add", "type": "telegram", "value": strings.Repeat("h", service.MaxContactMethodValueLength+1)},
	}})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/contacts/"+uuid.NewString()+"/methods", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "Invalid operations")
	assert.Contains(t, w.Body.String(), "Error:Field validation for 'Value' failed on the 'max' tag")
}
