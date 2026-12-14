//go:build integration_testdb

package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpadmin"
	"personal-crm/backend/internal/mcpserver"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// fixture is POST /mcp on a gin engine on which mcpserver.Mount registered
// the route, as crm-api's route registration does, served over HTTP against
// a synthetic harness opened on the test's own database clone.
type fixture struct {
	h    *synthetic.Harness
	deps mcpserver.ToolDeps
	repo *repository.MCPRepository
	url  string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	h := newHarness(t)
	return mountOn(t, h, h.Database())
}

// newHarness opens a synthetic harness on the test's own database clone.
func newHarness(t *testing.T) *synthetic.Harness {
	t.Helper()
	return synthetic.NewHarnessForNamespace(t, context.WithoutCancel(t.Context()), "s"+uuid.NewString()[:8], factory.DefaultSeed)
}

// mountOn is the fixture whose credential lookups and call pipeline use
// database, a pool on h's database clone; the tools use h's own.
func mountOn(t *testing.T, h *synthetic.Harness, database *db.Database) *fixture {
	t.Helper()
	calls := repository.NewMCPRepository(database)
	deps := mcptest.ToolDeps(t, h, calls)
	router := gin.New()
	mcpserver.Mount(router, mcpserver.Deps{Database: database, ToolDeps: deps})
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)
	return &fixture{h: h, deps: deps, repo: calls, url: srv.URL + "/mcp"}
}

// agent is a stored agent and the token its one credential was issued.
type agent struct {
	id           uuid.UUID
	credentialID uuid.UUID
	name         string
	token        string
}

// agent stores an agent whose stored grants are exactly grants, valid or
// not, as a set edited outside crm-admin would be, with one credential.
func (f *fixture) agent(t *testing.T, grants ...string) *agent {
	t.Helper()
	token, keyID, digest, err := mcp.NewToken()
	require.NoError(t, err)
	name := "mcpserver-" + uuid.NewString()
	a, err := f.repo.CreateAgent(t.Context(), name, append([]string{}, grants...), keyID, digest)
	require.NoError(t, err)
	return &agent{id: a.ID, credentialID: keyID, name: name, token: token}
}

var tokenPattern = regexp.MustCompile(`crm_[0-9a-f-]{36}_[0-9a-f]{64}`)

// admin runs a crm-admin MCP command through mcpadmin.Run and returns what
// it printed.
func (f *fixture) admin(t *testing.T, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	require.NoError(t, mcpadmin.Run(t.Context(), args, f.repo, &out), out.String())
	return out.String()
}

// bearer sets an Authorization header naming token on every request.
type bearer struct {
	token string
	base  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(r)
}

// session connects a go-sdk client presenting token.
func (f *fixture) session(t *testing.T, token string) *sdkmcp.ClientSession {
	t.Helper()
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "mcpserver-test", Version: "1"}, nil)
	session, err := client.Connect(context.WithoutCancel(t.Context()), &sdkmcp.StreamableClientTransport{
		Endpoint:             f.url,
		HTTPClient:           &http.Client{Transport: bearer{token: token, base: http.DefaultTransport}},
		DisableStandaloneSSE: true,
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// post sends body to POST /mcp with header beside the content headers. The
// caller closes the response's body.
func (f *fixture) post(t *testing.T, body string, header http.Header) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.url, strings.NewReader(body))
	require.NoError(t, err)
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

// withBearer is a header holding an Authorization Bearer token.
func withBearer(token string) http.Header {
	return http.Header{"Authorization": {"Bearer " + token}}
}

const listRequest = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`

// status posts body with header and returns the answer's HTTP status.
func (f *fixture) status(t *testing.T, body string, header http.Header) int {
	t.Helper()
	resp := f.post(t, body, header)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// callTool calls a tool through the session with raw JSON arguments.
func callTool(t *testing.T, s *sdkmcp.ClientSession, name, args string) (*sdkmcp.CallToolResult, error) {
	t.Helper()
	return s.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: json.RawMessage(args)})
}

// rpcError returns the JSON-RPC error err carries.
func rpcError(t *testing.T, err error) *jsonrpc.Error {
	t.Helper()
	var rpcErr *jsonrpc.Error
	require.ErrorAs(t, err, &rpcErr)
	return rpcErr
}

// requireRPCError requires err to be a JSON-RPC error: a call answered
// without a tool result.
func requireRPCError(t *testing.T, err error) {
	t.Helper()
	require.ErrorAs(t, err, new(*jsonrpc.Error))
}

// resultText returns a tool result's one text content.
func resultText(t *testing.T, res *sdkmcp.CallToolResult) string {
	t.Helper()
	require.Len(t, res.Content, 1)
	text, ok := res.Content[0].(*sdkmcp.TextContent)
	require.True(t, ok)
	return text.Text
}

// toolNames lists the tools the session lists.
func toolNames(t *testing.T, s *sdkmcp.ClientSession) []string {
	t.Helper()
	res, err := s.ListTools(t.Context(), nil)
	require.NoError(t, err)
	names := make([]string, 0, len(res.Tools))
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return names
}

// calls returns the agent's top-level call rows, newest first.
func (f *fixture) calls(t *testing.T, a *agent) []repository.MCPCall {
	t.Helper()
	rows, err := f.repo.ListCalls(t.Context(), repository.MCPCallFilter{AgentID: &a.id, Limit: 200})
	require.NoError(t, err)
	return rows
}

// listedTool is a tool of the assembled registry as tools/list gives it to an
// agent, and that agent's session.
type listedTool struct {
	*sdkmcp.Tool
	session *sdkmcp.ClientSession
}

// everyTool lists the registry mcpserver.Tools assembles through two agents
// that list the whole registry between them: one holding crm:read,
// crm:write, messages:read and calls:read, and one holding research:submit,
// which a valid set holds alone. It returns each tool each agent lists, so
// a tool both list comes twice, and requires that every declared tool is
// listed. A grant change that alters which tools an agent lists is made here
// alone.
func everyTool(t *testing.T, f *fixture) []listedTool {
	t.Helper()
	writer := f.agent(t, string(mcp.PermissionCRMRead), string(mcp.PermissionCRMWrite), string(mcp.PermissionMessagesRead), string(mcp.PermissionCallsRead))
	researcher := f.agent(t, string(mcp.PermissionResearchSubmit))
	var out []listedTool
	listed := map[string]bool{}
	for _, a := range []*agent{writer, researcher} {
		session := f.session(t, a.token)
		tools, err := session.ListTools(t.Context(), nil)
		require.NoError(t, err)
		for _, tool := range tools.Tools {
			listed[tool.Name] = true
			out = append(out, listedTool{Tool: tool, session: session})
		}
	}
	for _, d := range mcp.Declarations(mcpserver.Tools(f.deps)) {
		require.True(t, listed[d.Name], "%s was listed", d.Name)
	}
	return out
}
