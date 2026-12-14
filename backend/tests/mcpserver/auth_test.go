//go:build integration_testdb

package mcpserver

import (
	"encoding/hex"
	"net/http"
	"strings"
	"testing"

	"personal-crm/backend/internal/mcp"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// callRequest is a tools/call of a tool every agent may call, so a request
// that passed authentication would write a call row.
const callRequest = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_feedback","arguments":{"intent":"probe","request_id":"r","text":"probe"}}}`

// withSecret is token with its secret replaced by another well-formed one.
func withSecret(token string) string {
	return token[:strings.LastIndex(token, "_")+1] + hex.EncodeToString(make([]byte, 32))
}

// TestBearerAuthentication observes that POST /mcp admits a request only
// with one agent's valid bearer token, refusing every other with 401 (or
// 429 once a key id has failed repeatedly) before any MCP method runs, and
// that the credential, the agent and its grants load on every request.
//
// spec: MCP-002
func TestBearerAuthentication(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// refused asserts that a tools/call with header is answered with want
	// and writes no call row for a.
	refused := func(t *testing.T, a *agent, header http.Header, want int) {
		t.Helper()
		assert.Equal(t, want, f.status(t, callRequest, header))
		assert.Empty(t, f.calls(t, a), "no MCP method ran")
	}

	t.Run("a valid token", func(t *testing.T) {
		t.Parallel()
		a := f.agent(t, "crm:read")
		require.Equal(t, http.StatusOK, f.status(t, callRequest, withBearer(a.token)))
		rows := f.calls(t, a)
		require.Len(t, rows, 1)
		assert.Equal(t, a.id, rows[0].AgentID)
		assert.Equal(t, a.credentialID, rows[0].CredentialID)
		assert.Equal(t, "ok", rows[0].Outcome)
	})

	t.Run("no Authorization header", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, http.StatusUnauthorized, f.status(t, listRequest, nil))
		assert.Equal(t, http.StatusUnauthorized, f.status(t, callRequest, nil))
	})

	t.Run("a malformed token", func(t *testing.T) {
		t.Parallel()
		a := f.agent(t, "crm:read")
		for _, token := range []string{
			"",
			"not-a-token",
			a.token[:len(a.token)-2],
			strings.Replace(a.token, "crm_", "crx_", 1),
		} {
			refused(t, a, withBearer(token), http.StatusUnauthorized)
		}
		refused(t, a, http.Header{"Authorization": {"ApiKey " + a.token}}, http.StatusUnauthorized)
	})

	t.Run("an unknown key id", func(t *testing.T) {
		t.Parallel()
		a := f.agent(t, "crm:read")
		unknown := "crm_" + uuid.NewString() + a.token[strings.LastIndex(a.token, "_"):]
		refused(t, a, withBearer(unknown), http.StatusUnauthorized)
	})

	t.Run("a wrong secret", func(t *testing.T) {
		t.Parallel()
		a := f.agent(t, "crm:read")
		refused(t, a, withBearer(withSecret(a.token)), http.StatusUnauthorized)
	})

	t.Run("a revoked credential", func(t *testing.T) {
		t.Parallel()
		a := f.agent(t, "crm:read")
		require.Equal(t, http.StatusOK, f.status(t, listRequest, withBearer(a.token)))
		_, keyID, digest, err := mcp.NewToken()
		require.NoError(t, err)
		require.NoError(t, f.repo.RotateCredential(t.Context(), a.id, keyID, digest))
		assert.Equal(t, http.StatusUnauthorized, f.status(t, listRequest, withBearer(a.token)))
		refused(t, a, withBearer(a.token), http.StatusUnauthorized)
	})

	t.Run("a revoked agent", func(t *testing.T) {
		t.Parallel()
		a := f.agent(t, "crm:read")
		require.Equal(t, http.StatusOK, f.status(t, listRequest, withBearer(a.token)))
		f.admin(t, "mcp-agent", "revoke", "--name", a.name)
		refused(t, a, withBearer(a.token), http.StatusUnauthorized)
	})

	t.Run("after mcp-agent rotate, the old token refused and the new token accepted", func(t *testing.T) {
		t.Parallel()
		a := f.agent(t, "crm:read")
		require.Equal(t, http.StatusOK, f.status(t, listRequest, withBearer(a.token)))
		out := f.admin(t, "mcp-agent", "rotate", "--name", a.name)
		tokens := tokenPattern.FindAllString(out, -1)
		require.Len(t, tokens, 1, out)
		refused(t, a, withBearer(a.token), http.StatusUnauthorized)

		require.Equal(t, http.StatusOK, f.status(t, callRequest, withBearer(tokens[0])))
		rows := f.calls(t, a)
		require.Len(t, rows, 1)
		newKeyID, _, ok := mcp.ParseToken(tokens[0])
		require.True(t, ok)
		assert.Equal(t, a.id, rows[0].AgentID, "rotation keeps the agent")
		assert.Equal(t, newKeyID, rows[0].CredentialID)
	})

	// besideBearer asserts that a request carrying name beside a's valid
	// bearer is refused whatever name's values are: a nonempty value, an
	// empty one, and an empty first value before a nonempty one.
	besideBearer := func(t *testing.T, name, value string) {
		t.Helper()
		a := f.agent(t, "crm:read")
		for _, values := range [][]string{{value}, {""}, {"", value}} {
			header := withBearer(a.token)
			header[http.CanonicalHeaderKey(name)] = values
			refused(t, a, header, http.StatusUnauthorized)
		}
	}

	t.Run("X-API-Key beside the bearer", func(t *testing.T) {
		t.Parallel()
		besideBearer(t, "X-API-Key", "any-key")
	})

	t.Run("X-Mac-Host-ID beside the bearer", func(t *testing.T) {
		t.Parallel()
		besideBearer(t, "X-Mac-Host-ID", uuid.NewString())
	})

	t.Run("repeated failures for one key id", func(t *testing.T) {
		t.Parallel()
		a := f.agent(t, "crm:read")
		wrong := withBearer(withSecret(a.token))
		var statuses []int
		for range 6 {
			statuses = append(statuses, f.status(t, listRequest, wrong))
		}
		assert.Equal(t, []int{401, 401, 401, 401, 401, 429}, statuses)
		// Throttled before any comparison: the right secret is refused too.
		refused(t, a, withBearer(a.token), http.StatusTooManyRequests)

		other := f.agent(t, "crm:read")
		assert.Equal(t, http.StatusOK, f.status(t, listRequest, withBearer(other.token)), "another key id is not throttled")
	})

	t.Run("a grant removed between two requests", func(t *testing.T) {
		// spec: MCP-002.grants-read-per-request, MCP-038.stateless-per-request
		t.Parallel()
		a := f.agent(t, "crm:read", "crm:write")
		session := f.session(t, a.token)
		assert.Empty(t, session.ID(), "the endpoint keeps no MCP session")
		assert.Contains(t, toolNames(t, session), "update_contact")

		f.admin(t, "mcp-agent", "ungrant", "--name", a.name, "--grant", "crm:write")
		assert.NotContains(t, toolNames(t, session), "update_contact", "the same client's next request is served for the grants it now holds")
		_, err := callTool(t, session, "create_contact", `{"intent":"add","request_id":"r","full_name":"Someone New"}`)
		requireRPCError(t, err)
		rows := f.calls(t, a)
		require.Len(t, rows, 1)
		assert.Equal(t, "denied", rows[0].Outcome)
	})
}
