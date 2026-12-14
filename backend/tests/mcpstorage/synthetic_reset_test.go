//go:build integration_testdb

package mcpstorage

import (
	"encoding/json"
	"testing"

	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/testdb"
	"personal-crm/backend/tests/testsupport"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// TestSyntheticResetKeepsMCPRows runs the nonproduction reset on a per-test
// clone, since the reset truncates every data table of its database. An agent
// issued before a staging reset keeps its token, and the call log and change
// log stay as written.
//
// spec: MCP-028.kept-without-expiry
func TestSyntheticResetKeepsMCPRows(t *testing.T) {
	t.Parallel()
	testsupport.RequireDatabase(t)
	cloneURL, drop := testdb.NewEphemeralClone(t)
	t.Cleanup(drop)
	database := testsupport.OpenDatabaseAt(t, cloneURL)
	repo := repository.NewMCPRepository(database)
	ctx := t.Context()

	agent, keyID := newAgent(t, repo)
	written := call(agent, keyID, "req-1", "ok")
	require.NoError(t, repo.InsertCall(ctx, written))
	require.NoError(t, pgx.BeginFunc(ctx, database.Pool, func(tx pgx.Tx) error {
		return repo.InsertChangesTx(ctx, tx, []repository.MCPChange{{
			CallID:   written.ID,
			Entity:   "contact",
			EntityID: uuid.New(),
			Field:    "cadence",
			Previous: json.RawMessage(`"monthly"`),
			Current:  json.RawMessage(`"weekly"`),
		}})
	}))

	agentsBefore, err := repo.ListAgents(ctx)
	require.NoError(t, err)
	require.Len(t, agentsBefore, 1)
	require.Len(t, agentsBefore[0].Credentials, 1)
	authBefore, err := repo.GetCredentialForAuth(ctx, keyID)
	require.NoError(t, err)
	callBefore, err := repo.GetCall(ctx, written.ID)
	require.NoError(t, err)
	require.Len(t, callBefore.Changes, 1)

	require.NoError(t, repository.NewSyntheticSupportRepository(database.Queries).ResetSyntheticData(ctx))

	agentsAfter, err := repo.ListAgents(ctx)
	require.NoError(t, err)
	require.Equal(t, agentsBefore, agentsAfter)
	authAfter, err := repo.GetCredentialForAuth(ctx, keyID)
	require.NoError(t, err)
	require.Equal(t, authBefore, authAfter)
	callAfter, err := repo.GetCall(ctx, written.ID)
	require.NoError(t, err)
	require.Equal(t, callBefore, callAfter)
}
