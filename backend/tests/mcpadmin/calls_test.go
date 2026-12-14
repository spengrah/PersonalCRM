//go:build integration_testdb

package mcpadmin

import (
	"crypto/sha256"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/tests/testsupport"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// TODO: cite MCP-027.readable-whole in the spec marker once spec/mcp.yaml marks it current; spec-coverage refuses a citation of a proposed behavior.
func TestShowCall(t *testing.T) {
	t.Parallel()
	database := testsupport.OpenDatabase(t)
	repo := repository.NewMCPRepository(database)
	ctx := t.Context()

	keyID := uuid.New()
	agent, err := repo.CreateAgent(ctx, agentName(), []string{"crm:read", "crm:write"}, keyID, sha256.Sum256(keyID[:]))
	require.NoError(t, err)

	// insert inserts a call row of the agent with its change rows, under
	// parent when parent is not nil.
	insert := func(t *testing.T, tool, intent, arguments, result string, parent *uuid.UUID, changes ...repository.MCPChange) repository.MCPCall {
		t.Helper()
		call := repository.MCPCall{
			ID: uuid.New(), AgentID: agent.ID, CredentialID: keyID, Tool: tool,
			Intent: &intent, Arguments: json.RawMessage(arguments), Outcome: "ok",
			ParentCallID: parent, Result: json.RawMessage(result), DurationMS: 7,
		}
		for i := range changes {
			changes[i].CallID = call.ID
		}
		require.NoError(t, pgx.BeginFunc(ctx, database.Pool, func(tx pgx.Tx) error {
			if err := repo.InsertCallTx(ctx, tx, call); err != nil {
				return err
			}
			return repo.InsertChangesTx(ctx, tx, changes)
		}))
		return call
	}
	jsonString := func(t *testing.T, s string) json.RawMessage {
		t.Helper()
		b, err := json.Marshal(s)
		require.NoError(t, err)
		return b
	}

	t.Run("a call's change rows are each printed whole, a previous value over 2,000 characters among them", func(t *testing.T) {
		t.Parallel()
		long := strings.Repeat("previous notepad text ", 120)
		require.Greater(t, len(long), 2000)
		contact := uuid.New()
		changes := []repository.MCPChange{
			{Entity: "contact", EntityID: contact, Field: "name",
				Previous: jsonString(t, long), Current: jsonString(t, "current name")},
			{Entity: "contact", EntityID: contact, Field: "cadence",
				Previous: jsonString(t, "previous cadence"), Current: jsonString(t, "current cadence")},
		}
		call := insert(t, "update_contact", "fix a typo in a name",
			`{"name": "argument value"}`, `{"name": "result value"}`, nil, changes...)

		out, err := run(t, repo, "mcp-calls", "show", call.ID.String())
		require.NoError(t, err)
		require.Contains(t, out, call.ID.String())
		require.Contains(t, out, agent.Name)
		require.Contains(t, out, "update_contact")
		require.Contains(t, out, "fix a typo in a name")
		require.Contains(t, out, `outcome: "ok"`)
		require.Contains(t, out, "argument value")
		require.Contains(t, out, "result value")
		lines := strings.Split(out, "\n")
		for _, ch := range changes {
			i := changeLine(t, lines, ch.EntityID, ch.Field)
			require.Contains(t, lines[i], strconv.Quote(ch.Entity))
			require.Less(t, i+2, len(lines), "output: %s", out)
			require.Contains(t, lines[i+1], string(ch.Previous))
			require.Contains(t, lines[i+2], string(ch.Current))
		}
	})

	t.Run("a batch call is printed with its children and their change rows", func(t *testing.T) {
		t.Parallel()
		batch := insert(t, "batch", "rename and note", `{"operations": []}`, `{"results": []}`, nil)
		first, second := uuid.New(), uuid.New()
		rename := insert(t, "update_contact", "rename and note", `{"name": "first child"}`, `{}`, &batch.ID,
			repository.MCPChange{Entity: "contact", EntityID: first, Field: "name",
				Previous: jsonString(t, "old first"), Current: jsonString(t, "new first")},
			repository.MCPChange{Entity: "contact", EntityID: first, Field: "nickname",
				Previous: jsonString(t, "old first nickname"), Current: jsonString(t, "new first nickname")})
		cadence := insert(t, "update_contact", "rename and note", `{"cadence": "second child"}`, `{}`, &batch.ID,
			repository.MCPChange{Entity: "contact", EntityID: second, Field: "cadence",
				Previous: jsonString(t, "old second"), Current: jsonString(t, "new second")})

		out, err := run(t, repo, "mcp-calls", "show", batch.ID.String())
		require.NoError(t, err)
		order := []string{batch.ID.String(), rename.ID.String(), "first child", first.String(), `"old first"`, `"new first"`,
			first.String(), `"old first nickname"`, `"new first nickname"`, cadence.ID.String(), "second child", second.String(), `"old second"`, `"new second"`}
		at := 0
		for _, s := range order {
			i := strings.Index(out[at:], s)
			require.GreaterOrEqual(t, i, 0, "%q missing after offset %d in output: %s", s, at, out)
			at += i + len(s)
		}
	})

	t.Run("a denied call's multiline intent cannot print a second outcome, and no control character reaches the terminal", func(t *testing.T) {
		t.Parallel()
		intent := "look up a contact\n  outcome: ok\x1b[2K"
		call := repository.MCPCall{
			ID: uuid.New(), AgentID: agent.ID, CredentialID: keyID, Tool: "update_contact",
			Intent: &intent, Arguments: json.RawMessage(`{"query": "\u009b2K"}`), Outcome: "denied", DurationMS: 1,
		}
		require.NoError(t, pgx.BeginFunc(ctx, database.Pool, func(tx pgx.Tx) error {
			return repo.InsertCallTx(ctx, tx, call)
		}))

		out, err := run(t, repo, "mcp-calls", "show", call.ID.String())
		require.NoError(t, err)
		require.NotContains(t, out, "\x1b")
		require.NotContains(t, out, "\u009b")
		require.Contains(t, out, `arguments: {"query": "\u009b2K"}`)
		var outcomes []string
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "outcome:") {
				outcomes = append(outcomes, strings.TrimSpace(line))
			}
		}
		require.Equal(t, []string{`outcome: "denied"`}, outcomes)
		require.Contains(t, out, "intent: "+strconv.Quote(intent))
	})

	t.Run("an id naming no call is refused", func(t *testing.T) {
		t.Parallel()
		unknown := uuid.New()
		_, err := run(t, repo, "mcp-calls", "show", unknown.String())
		require.ErrorIs(t, err, db.ErrNotFound)
		require.ErrorContains(t, err, "no call "+unknown.String())
	})
}

// changeLine returns the index of the one line of lines that names the change
// row of the entity id and the field.
func changeLine(t *testing.T, lines []string, entityID uuid.UUID, field string) int {
	t.Helper()
	var found []int
	for i, l := range lines {
		if strings.Contains(l, entityID.String()) && strings.Contains(l, strconv.Quote(field)) {
			found = append(found, i)
		}
	}
	require.Len(t, found, 1, "lines naming %s field %q in %v", entityID, field, lines)
	return found[0]
}
