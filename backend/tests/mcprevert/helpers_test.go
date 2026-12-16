//go:build integration_testdb

package mcprevert

import (
	"context"
	"testing"

	"personal-crm/backend/internal/mcpserver"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// fixture serves the registry mcpserver.Tools assembles on a synthetic
// harness opened on the test's own database clone, with an agent that may
// read, write and read the call log. deps are the services the GUI's routes
// call, which a test changes rows through as Spencer would.
type fixture struct {
	ctx  context.Context
	h    *synthetic.Harness
	srv  *mcptest.Server
	deps mcpserver.ToolDeps
	*mcptest.Client
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	h := synthetic.NewHarnessForNamespace(t, ctx, "r"+uuid.NewString()[:8], factory.DefaultSeed)
	// A logged or removed interaction enqueues cadence and follow-up jobs.
	// Teardown stops the harness's River client before it waits for them, so
	// they finalize first.
	t.Cleanup(func() { require.NoError(t, h.DrainGateB(ctx)) })
	deps := mcptest.ToolDeps(t, h, repository.NewMCPRepository(h.Database()))
	srv := mcptest.New(t, h, mcpserver.Tools(deps))
	return &fixture{ctx: ctx, h: h, srv: srv, deps: deps, Client: srv.Agent(t, "crm:read", "crm:write", "calls:read").Client(t)}
}

// seed stores a contact built by the harness's generator.
func (f *fixture) seed(t *testing.T, opts ...factory.ContactOption) *repository.Contact {
	t.Helper()
	c, err := f.h.SeedContact(f.ctx, f.h.Generator().Contact(opts...))
	require.NoError(t, err)
	return c
}

// contact reads a live contact as the GUI reads it.
func (f *fixture) contact(t *testing.T, id uuid.UUID) *repository.Contact {
	t.Helper()
	c, err := f.h.ContactService().GetContact(f.ctx, id)
	require.NoError(t, err)
	return c
}

// household reads a household as the GUI's editor reads it.
func (f *fixture) household(t *testing.T, id uuid.UUID) *service.HouseholdDetail {
	t.Helper()
	d, err := f.deps.Contacts.Households.GetHousehold(f.ctx, id)
	require.NoError(t, err)
	return d
}

// write calls a write tool as c with the request id and the given fields,
// a JSON object's members, requires success and decodes the result into
// out.
func write(t *testing.T, c *mcptest.Client, tool, requestID, fields string, out any) {
	t.Helper()
	c.OK(t, tool, `{"intent":"keep the CRM current","request_id":"`+requestID+`",`+fields+`}`, out)
}

// write is write as the fixture's agent, with a new request id, which it
// returns.
func (f *fixture) write(t *testing.T, tool, fields string, out any) string {
	t.Helper()
	requestID := uuid.NewString()
	write(t, f.Client, tool, requestID, fields, out)
	return requestID
}

// reverted is revert_call's result as the agent receives it.
type reverted struct {
	Tool    string `json:"tool"`
	Changes []struct {
		Entity  string    `json:"entity"`
		ID      uuid.UUID `json:"id"`
		Field   string    `json:"field"`
		Year    int       `json:"year"`
		Removed bool      `json:"removed"`
	} `json:"changes"`
}

func revertArgs(target string) string {
	return `{"intent":"undo my mistake","request_id":"` + uuid.NewString() + `","target_request_id":"` + target + `"}`
}

// revert reverts the write with request id target as c and requires
// success.
func revert(t *testing.T, c *mcptest.Client, target string) reverted {
	t.Helper()
	var out reverted
	c.OK(t, "revert_call", revertArgs(target), &out)
	return out
}

// revert is revert as the fixture's agent.
func (f *fixture) revert(t *testing.T, target string) reverted {
	t.Helper()
	return revert(t, f.Client, target)
}

// refused reverts the write with request id target as the fixture's agent
// and requires a tool error, whose text it returns.
func (f *fixture) refused(t *testing.T, target string) string {
	t.Helper()
	return f.Refused(t, "revert_call", revertArgs(target))
}

func ptr[T any](v T) *T { return &v }
