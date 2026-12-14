//go:build integration_testdb

package mcpstorage

import (
	"crypto/sha256"
	"encoding/json"
	"testing"

	"personal-crm/backend/internal/repository"
	"personal-crm/backend/tests/testsupport"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// newAgent creates an agent with one credential under a name no other test
// uses, and returns the agent and its credential's key id.
func newAgent(t *testing.T, repo *repository.MCPRepository) (repository.MCPAgent, uuid.UUID) {
	t.Helper()
	keyID := uuid.New()
	agent, err := repo.CreateAgent(t.Context(), "mcpstorage-"+uuid.NewString(), []string{"crm:read", "crm:write"}, keyID, sha256.Sum256([]byte(keyID.String())))
	require.NoError(t, err)
	return agent, keyID
}

// call returns a top-level write call row of the agent with the request id
// and outcome.
func call(agent repository.MCPAgent, keyID uuid.UUID, requestID, outcome string) repository.MCPCall {
	intent := "test intent"
	digest := sha256.Sum256([]byte("update_contact {}"))
	return repository.MCPCall{
		ID:              uuid.New(),
		AgentID:         agent.ID,
		CredentialID:    keyID,
		Tool:            "update_contact",
		Intent:          &intent,
		Arguments:       json.RawMessage(`{}`),
		RequestID:       &requestID,
		ArgumentsSHA256: digest[:],
		Outcome:         outcome,
		Result:          json.RawMessage(`{"ok":true}`),
		DurationMS:      1,
	}
}

// TestMCPCallRequestIDIndex observes the partial unique index that backs the
// request-id lock (spec "Execution and attempts"): at most one top-level ok
// row per agent and request id, and nothing else claims the request id.
func TestMCPCallRequestIDIndex(t *testing.T) {
	t.Parallel()
	database := testsupport.OpenDatabase(t)
	repo := repository.NewMCPRepository(database)
	ctx := t.Context()

	t.Run("a second top-level ok row for one agent and request id is refused", func(t *testing.T) {
		t.Parallel()
		agent, keyID := newAgent(t, repo)
		require.NoError(t, repo.InsertCall(ctx, call(agent, keyID, "req-1", "ok")))

		err := repo.InsertCall(ctx, call(agent, keyID, "req-1", "ok"))
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "23505", pgErr.Code)
	})

	t.Run("tool_error, replayed and refused rows beside an ok row are admitted", func(t *testing.T) {
		t.Parallel()
		agent, keyID := newAgent(t, repo)
		original := call(agent, keyID, "req-1", "ok")
		require.NoError(t, repo.InsertCall(ctx, original))

		require.NoError(t, repo.InsertCall(ctx, call(agent, keyID, "req-1", "tool_error")))
		replayed := call(agent, keyID, "req-1", "replayed")
		replayed.ReplayOf = &original.ID
		require.NoError(t, repo.InsertCall(ctx, replayed))
		require.NoError(t, repo.InsertCall(ctx, call(agent, keyID, "req-1", "refused")))
	})

	t.Run("an ok child row under a batch whose request id has an ok row is admitted", func(t *testing.T) {
		t.Parallel()
		agent, keyID := newAgent(t, repo)
		batch := call(agent, keyID, "req-1", "ok")
		batch.Tool = "batch"
		require.NoError(t, repo.InsertCall(ctx, batch))

		child := call(agent, keyID, "req-1", "ok")
		child.ParentCallID = &batch.ID
		require.NoError(t, repo.InsertCall(ctx, child))
	})

	t.Run("one request id with an ok row for each of two agents is admitted", func(t *testing.T) {
		t.Parallel()
		first, firstKey := newAgent(t, repo)
		second, secondKey := newAgent(t, repo)
		require.NoError(t, repo.InsertCall(ctx, call(first, firstKey, "req-1", "ok")))
		require.NoError(t, repo.InsertCall(ctx, call(second, secondKey, "req-1", "ok")))
	})
}
