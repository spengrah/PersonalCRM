// Package mcptest drives mcp.NewHandler in a test: it serves the given tools
// against a synthetic harness's database and stores agents whose requests
// carry the mcp.Caller their stored grants give, loaded on every request as
// the bearer-token middleware loads them.
package mcptest

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/synthetic"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// Server is mcp.NewHandler over a test's tools and database.
type Server struct {
	handler http.Handler
	calls   *repository.MCPRepository
}

// New builds mcp.NewHandler for tools against the harness's database.
func New(t *testing.T, h *synthetic.Harness, tools []mcp.Tool) *Server {
	t.Helper()
	calls := repository.NewMCPRepository(h.Database())
	return &Server{
		handler: mcp.NewHandler(mcp.HandlerDeps{Database: h.Database(), Calls: calls}, tools),
		calls:   calls,
	}
}

// Calls is the repository holding the server's agents and call log.
func (s *Server) Calls() *repository.MCPRepository { return s.calls }

// Agent is a stored agent and its one credential.
type Agent struct {
	ID           uuid.UUID
	CredentialID uuid.UUID
	url          string
}

// Agent stores an agent whose stored grants are exactly grants, valid or
// not, with one credential. Each of its requests carries the Caller its
// grants give at the time of the request: the valid set, or no permission
// when the set is invalid.
func (s *Server) Agent(t *testing.T, grants ...string) *Agent {
	t.Helper()
	_, keyID, digest, err := mcp.NewToken()
	require.NoError(t, err)
	agent, err := s.calls.CreateAgent(t.Context(), "mcptest-"+uuid.NewString(), append([]string{}, grants...), keyID, digest)
	require.NoError(t, err)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, err := s.calls.GetCredentialForAuth(r.Context(), keyID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		check := mcp.ValidateGrants(auth.Agent.Grants)
		permissions := check.Permissions
		if len(check.Problems) > 0 {
			permissions = nil
		}
		s.handler.ServeHTTP(w, r.WithContext(mcp.WithCaller(r.Context(), mcp.Caller{
			AgentID: agent.ID, CredentialID: keyID, Permissions: permissions,
		})))
	}))
	t.Cleanup(srv.Close)
	return &Agent{ID: agent.ID, CredentialID: keyID, url: srv.URL}
}

// Session returns a go-sdk client session acting as the agent.
func (a *Agent) Session(t *testing.T) *sdkmcp.ClientSession {
	t.Helper()
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "mcptest", Version: "1"}, nil)
	session, err := client.Connect(context.WithoutCancel(t.Context()), &sdkmcp.StreamableClientTransport{
		Endpoint:             a.url,
		DisableStandaloneSSE: true,
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// Post sends body as the agent, as a JSON-RPC request over streamable HTTP.
// The caller closes the response's body.
func (a *Agent) Post(t *testing.T, body []byte) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}
