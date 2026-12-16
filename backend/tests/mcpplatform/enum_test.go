//go:build integration_testdb

package mcpplatform

import (
	"crypto/sha256"
	"encoding/json"
	"go/constant"
	"go/types"
	"testing"

	"personal-crm/backend/internal/repository"
	"personal-crm/backend/tests/testsupport"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

// enumValues returns the value of every constant of the named type that
// package mcp declares, read from the type checker, so a value added to the
// Go enumeration in any form is checked without editing this test.
func enumValues(t *testing.T, typeName string) []string {
	t.Helper()
	pkgs, err := packages.Load(&packages.Config{Mode: packages.NeedName | packages.NeedTypes}, "personal-crm/backend/internal/mcp")
	require.NoError(t, err)
	require.Len(t, pkgs, 1)
	require.Empty(t, pkgs[0].Errors)
	scope := pkgs[0].Types.Scope()
	named := scope.Lookup(typeName)
	require.NotNil(t, named, "package mcp declares %s", typeName)
	var values []string
	for _, name := range scope.Names() {
		c, ok := scope.Lookup(name).(*types.Const)
		if !ok || !types.Identical(c.Type(), named.Type()) {
			continue
		}
		values = append(values, constant.StringVal(c.Val()))
	}
	return values
}

// TestEnumerationsAdmitted observes that the database admits every call
// outcome and change entity package mcp defines, and refuses a value
// outside each set, so the two copies of each enumeration agree.
func TestEnumerationsAdmitted(t *testing.T) {
	t.Parallel()
	database := testsupport.OpenDatabase(t)
	repo := repository.NewMCPRepository(database)
	ctx := t.Context()

	keyID := uuid.New()
	agent, err := repo.CreateAgent(ctx, "mcpplatform-"+uuid.NewString(), []string{}, keyID, sha256.Sum256(keyID[:]))
	require.NoError(t, err)
	callRow := func(outcome string) repository.MCPCall {
		return repository.MCPCall{ID: uuid.New(), AgentID: agent.ID, CredentialID: keyID, Tool: "probe", Outcome: outcome}
	}
	insertChange := func(callID uuid.UUID, entity string) error {
		return pgx.BeginFunc(ctx, database.Pool, func(tx pgx.Tx) error {
			return repo.InsertChangesTx(ctx, tx, []repository.MCPChange{{
				CallID: callID, Entity: entity, EntityID: uuid.New(), Field: "field",
				Previous: json.RawMessage(`null`), Current: json.RawMessage(`1`),
			}})
		})
	}
	assertCheckViolation := func(t *testing.T, err error) {
		t.Helper()
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		assert.Equal(t, "23514", pgErr.Code)
	}

	outcomes := enumValues(t, "Outcome")
	require.Contains(t, outcomes, "ok")
	for _, outcome := range outcomes {
		t.Run("outcome "+outcome, func(t *testing.T) {
			assert.NoError(t, repo.InsertCall(ctx, callRow(outcome)))
		})
	}

	entities := enumValues(t, "Entity")
	require.Contains(t, entities, "contact")
	parent := callRow("ok")
	require.NoError(t, repo.InsertCall(ctx, parent))
	for _, entity := range entities {
		t.Run("entity "+entity, func(t *testing.T) {
			assert.NoError(t, insertChange(parent.ID, entity))
		})
	}

	t.Run("an outcome outside the Go set", func(t *testing.T) {
		assertCheckViolation(t, repo.InsertCall(ctx, callRow("succeeded")))
	})

	t.Run("an entity outside the Go set", func(t *testing.T) {
		assertCheckViolation(t, insertChange(parent.ID, "task"))
	})
}
