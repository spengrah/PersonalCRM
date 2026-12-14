//go:build integration_testdb

package mcpadmin

import (
	"bytes"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpadmin"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/tests/testsupport"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// run runs mcpadmin.Run with args and returns what it printed.
func run(t *testing.T, repo *repository.MCPRepository, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := mcpadmin.Run(t.Context(), args, repo, &out)
	return out.String(), err
}

// createArgs returns the arguments of create for the name and grants.
func createArgs(name string, grants ...string) []string {
	args := []string{"mcp-agent", "create", "--name", name}
	for _, g := range grants {
		args = append(args, "--grant", g)
	}
	return args
}

// agentName returns a name no other test uses.
func agentName() string {
	return "mcpadmin-" + uuid.NewString()
}

// warnsCallsRead reports whether out states, across line breaks, that
// calls:read reads every call, and each thing it reads of a call: its
// arguments, results and previous values (MCP-003.calls-read-warned).
func warnsCallsRead(out string) bool {
	text := strings.ToLower(strings.Join(strings.Fields(out), " "))
	for _, subject := range []string{"calls:read", "every call", "arguments", "results", "previous values"} {
		if !strings.Contains(text, subject) {
			return false
		}
	}
	return true
}

var tokenPattern = regexp.MustCompile(`crm_[0-9a-f-]{36}_[0-9a-f]{64}`)

// printedToken returns the one token out holds.
func printedToken(t *testing.T, out string) string {
	t.Helper()
	tokens := tokenPattern.FindAllString(out, -1)
	require.Len(t, tokens, 1, "output: %s", out)
	return tokens[0]
}

// spec: MCP-003.closed-permission-set, MCP-003.token-shown-once, MCP-004.invalid-refused-at-issuance
func TestCreate(t *testing.T) {
	t.Parallel()
	repo := repository.NewMCPRepository(testsupport.OpenDatabase(t))

	for _, tc := range []struct {
		name   string
		grants []string
	}{
		{"read only", []string{"crm:read"}},
		{"read and write", []string{"crm:read", "crm:write"}},
		{"write without read", []string{"research:submit"}},
	} {
		t.Run("create "+tc.name+" stores the grants and the token's digest", func(t *testing.T) {
			t.Parallel()
			name := agentName()
			out, err := run(t, repo, createArgs(name, tc.grants...)...)
			require.NoError(t, err)

			keyID, digest, ok := mcp.ParseToken(printedToken(t, out))
			require.True(t, ok)
			auth, err := repo.GetCredentialForAuth(t.Context(), keyID)
			require.NoError(t, err)
			require.Equal(t, digest, auth.SecretSHA256)
			require.Equal(t, name, auth.Agent.Name)
			require.Equal(t, tc.grants, auth.Agent.Grants)
			require.Nil(t, auth.Credential.RevokedAt)
		})
	}

	t.Run("create with no --grant stores an agent with no permission", func(t *testing.T) {
		t.Parallel()
		name := agentName()
		out, err := run(t, repo, "mcp-agent", "create", "--name", name)
		require.NoError(t, err)
		printedToken(t, out)

		agent, err := repo.GetAgentByName(t.Context(), name)
		require.NoError(t, err)
		require.Empty(t, agent.Grants)
	})

	for _, tc := range []struct {
		name   string
		grants []string
	}{
		{"an unknown permission", []string{"crm:read", "crm:admin"}},
		{"crm:write alone", []string{"crm:write"}},
		{"messages:read alone", []string{"messages:read"}},
		{"research:submit with another permission", []string{"research:submit", "crm:read"}},
	} {
		t.Run("create with "+tc.name+" is refused and stores nothing", func(t *testing.T) {
			t.Parallel()
			name := agentName()
			out, err := run(t, repo, createArgs(name, tc.grants...)...)
			require.Error(t, err)
			require.NotRegexp(t, tokenPattern, out)

			_, err = repo.GetAgentByName(t.Context(), name)
			require.ErrorIs(t, err, db.ErrNotFound)
		})
	}

	// spec: MCP-003.calls-read-warned
	t.Run("create with calls:read states what it reads", func(t *testing.T) {
		t.Parallel()
		out, err := run(t, repo, "mcp-agent", "create", "--name", agentName(), "--grant", "calls:read")
		require.NoError(t, err)
		require.True(t, warnsCallsRead(out), out)
	})
}

// createAgent creates an agent with the grants through Run and returns its
// name and the token create printed.
func createAgent(t *testing.T, repo *repository.MCPRepository, grants ...string) (string, string) {
	t.Helper()
	name := agentName()
	out, err := run(t, repo, createArgs(name, grants...)...)
	require.NoError(t, err)
	return name, printedToken(t, out)
}

// storedGrants returns the agent's stored grants.
func storedGrants(t *testing.T, repo *repository.MCPRepository, name string) []string {
	t.Helper()
	agent, err := repo.GetAgentByName(t.Context(), name)
	require.NoError(t, err)
	return agent.Grants
}

// spec: MCP-003.verbs, MCP-004.invalid-refused-at-issuance
func TestGrantChanges(t *testing.T) {
	t.Parallel()
	repo := repository.NewMCPRepository(testsupport.OpenDatabase(t))

	t.Run("grant of crm:write to a read-only agent is stored", func(t *testing.T) {
		t.Parallel()
		name, _ := createAgent(t, repo, "crm:read")
		_, err := run(t, repo, "mcp-agent", "grant", "--name", name, "--grant", "crm:write")
		require.NoError(t, err)
		require.Equal(t, []string{"crm:read", "crm:write"}, storedGrants(t, repo, name))
	})

	// spec: MCP-003.calls-read-warned
	t.Run("grant of calls:read to a read-only agent is stored and states what it reads", func(t *testing.T) {
		t.Parallel()
		name, _ := createAgent(t, repo, "crm:read")
		out, err := run(t, repo, "mcp-agent", "grant", "--name", name, "--grant", "calls:read")
		require.NoError(t, err)
		require.True(t, warnsCallsRead(out), out)
		require.Equal(t, []string{"crm:read", "calls:read"}, storedGrants(t, repo, name))
	})

	// spec: MCP-003.calls-read-warned
	t.Run("grant of calls:read to an agent that holds it states what it reads", func(t *testing.T) {
		t.Parallel()
		name, _ := createAgent(t, repo, "crm:read", "calls:read")
		out, err := run(t, repo, "mcp-agent", "grant", "--name", name, "--grant", "calls:read")
		require.NoError(t, err)
		require.True(t, warnsCallsRead(out), out)
		require.Equal(t, []string{"crm:read", "calls:read"}, storedGrants(t, repo, name))
	})

	t.Run("grant of research:submit to a read-only agent is refused", func(t *testing.T) {
		t.Parallel()
		name, _ := createAgent(t, repo, "crm:read")
		_, err := run(t, repo, "mcp-agent", "grant", "--name", name, "--grant", "research:submit")
		require.Error(t, err)
		require.Equal(t, []string{"crm:read"}, storedGrants(t, repo, name))
	})

	t.Run("grant of an unknown permission is refused", func(t *testing.T) {
		t.Parallel()
		name, _ := createAgent(t, repo, "crm:read")
		_, err := run(t, repo, "mcp-agent", "grant", "--name", name, "--grant", "crm:admin")
		require.Error(t, err)
		require.Equal(t, []string{"crm:read"}, storedGrants(t, repo, name))
	})

	t.Run("ungrant of crm:write from a read-and-write agent is stored", func(t *testing.T) {
		t.Parallel()
		name, _ := createAgent(t, repo, "crm:read", "crm:write")
		_, err := run(t, repo, "mcp-agent", "ungrant", "--name", name, "--grant", "crm:write")
		require.NoError(t, err)
		require.Equal(t, []string{"crm:read"}, storedGrants(t, repo, name))
	})

	t.Run("ungrant of crm:read from a read-and-write agent is refused", func(t *testing.T) {
		t.Parallel()
		name, _ := createAgent(t, repo, "crm:read", "crm:write")
		_, err := run(t, repo, "mcp-agent", "ungrant", "--name", name, "--grant", "crm:read")
		require.Error(t, err)
		require.Equal(t, []string{"crm:read", "crm:write"}, storedGrants(t, repo, name))
	})

	t.Run("ungrant of a known permission with an unknown one is refused", func(t *testing.T) {
		t.Parallel()
		name, _ := createAgent(t, repo, "crm:read", "crm:write", "calls:read")
		_, err := run(t, repo, "mcp-agent", "ungrant", "--name", name, "--grant", "crm:write", "--grant", "calls:reed")
		require.Error(t, err)
		require.Equal(t, []string{"crm:read", "crm:write", "calls:read"}, storedGrants(t, repo, name))
	})
}

// agentLines returns the lines list prints for the agent: its own line and
// the indented lines under it.
func agentLines(t *testing.T, out, name string) []string {
	t.Helper()
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "agent "+strconv.Quote(name)+" "):
			lines = append(lines, line)
		case len(lines) > 0 && strings.HasPrefix(line, " "):
			lines = append(lines, line)
		case len(lines) > 0:
			return lines
		}
	}
	require.NotEmpty(t, lines, "no agent %s in output: %s", name, out)
	return lines
}

// lineWith returns the one line of lines that holds s.
func lineWith(t *testing.T, lines []string, s string) string {
	t.Helper()
	var found []string
	for _, l := range lines {
		if strings.Contains(l, s) {
			found = append(found, l)
		}
	}
	require.Len(t, found, 1, "lines holding %q in %v", s, lines)
	return found[0]
}

// spec: MCP-003.token-shown-once, MCP-003.rotation-keeps-identity, MCP-003.verbs
func TestCredentials(t *testing.T) {
	t.Parallel()
	repo := repository.NewMCPRepository(testsupport.OpenDatabase(t))

	t.Run("rotate prints a new token once and revokes the old credential of the same agent", func(t *testing.T) {
		t.Parallel()
		name, oldToken := createAgent(t, repo, "crm:read")
		oldKey, _, ok := mcp.ParseToken(oldToken)
		require.True(t, ok)

		out, err := run(t, repo, "mcp-agent", "rotate", "--name", name)
		require.NoError(t, err)
		newKey, newDigest, ok := mcp.ParseToken(printedToken(t, out))
		require.True(t, ok)
		require.NotEqual(t, oldKey, newKey)

		agent, err := repo.GetAgentByName(t.Context(), name)
		require.NoError(t, err)
		fresh, err := repo.GetCredentialForAuth(t.Context(), newKey)
		require.NoError(t, err)
		require.Equal(t, newDigest, fresh.SecretSHA256)
		require.Equal(t, agent.ID, fresh.Agent.ID)
		require.Nil(t, fresh.Credential.RevokedAt)
		old, err := repo.GetCredentialForAuth(t.Context(), oldKey)
		require.NoError(t, err)
		require.Equal(t, agent.ID, old.Agent.ID)
		require.NotNil(t, old.Credential.RevokedAt)
	})

	t.Run("list after a rotation shows the grants and both credentials, no secret", func(t *testing.T) {
		t.Parallel()
		name, oldToken := createAgent(t, repo, "crm:read", "crm:write")
		out, err := run(t, repo, "mcp-agent", "rotate", "--name", name)
		require.NoError(t, err)
		newToken := printedToken(t, out)

		out, err = run(t, repo, "mcp-agent", "list")
		require.NoError(t, err)
		require.NotRegexp(t, tokenPattern, out)
		lines := agentLines(t, out, name)
		require.Contains(t, lineWith(t, lines, "grants"), `"crm:read" "crm:write"`)
		for _, token := range []string{oldToken, newToken} {
			keyID, digest, ok := mcp.ParseToken(token)
			require.True(t, ok)
			require.NotContains(t, out, token[strings.LastIndex(token, "_")+1:])
			require.NotContains(t, out, hex.EncodeToString(digest[:]))
			auth, err := repo.GetCredentialForAuth(t.Context(), keyID)
			require.NoError(t, err)
			line := lineWith(t, lines, keyID.String())
			require.Contains(t, line, "created "+auth.Credential.CreatedAt.UTC().Format(time.RFC3339))
			if token == oldToken {
				require.Contains(t, line, "revoked "+auth.Credential.RevokedAt.UTC().Format(time.RFC3339))
			} else {
				require.NotContains(t, line, "revoked")
			}
		}
	})

	t.Run("revoke revokes the agent", func(t *testing.T) {
		t.Parallel()
		name, _ := createAgent(t, repo, "crm:read")
		out, err := run(t, repo, "mcp-agent", "revoke", "--name", name)
		require.NoError(t, err)
		require.NotRegexp(t, tokenPattern, out)

		agent, err := repo.GetAgentByName(t.Context(), name)
		require.NoError(t, err)
		require.NotNil(t, agent.RevokedAt)
	})
}

// listing returns the agent's entry in the repository's agent list.
func listing(t *testing.T, repo *repository.MCPRepository, name string) repository.MCPAgentListing {
	t.Helper()
	agents, err := repo.ListAgents(t.Context())
	require.NoError(t, err)
	for _, a := range agents {
		if a.Agent.Name == name {
			return a
		}
	}
	require.FailNow(t, "no agent "+name)
	return repository.MCPAgentListing{}
}

// spec: MCP-003.verbs
func TestNameGivenTwice(t *testing.T) {
	t.Parallel()
	repo := repository.NewMCPRepository(testsupport.OpenDatabase(t))

	for _, verb := range [][]string{
		{"grant", "--grant", "crm:write"},
		{"ungrant", "--grant", "crm:write"},
		{"rotate"},
		{"revoke"},
	} {
		t.Run(verb[0]+" with two --name is refused and changes neither agent", func(t *testing.T) {
			t.Parallel()
			first, _ := createAgent(t, repo, "crm:read", "crm:write")
			second, _ := createAgent(t, repo, "crm:read", "crm:write")
			before := []repository.MCPAgentListing{listing(t, repo, first), listing(t, repo, second)}

			args := append([]string{"mcp-agent", verb[0], "--name", first, "--name", second}, verb[1:]...)
			out, err := run(t, repo, args...)
			require.Error(t, err)
			require.NotRegexp(t, tokenPattern, out)
			require.Equal(t, before, []repository.MCPAgentListing{listing(t, repo, first), listing(t, repo, second)})
		})
	}
}
