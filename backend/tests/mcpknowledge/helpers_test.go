//go:build integration_testdb

package mcpknowledge

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpagent"
	"personal-crm/backend/internal/mcpknowledge"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fixture serves KnowledgeTools and AgentTools on a synthetic harness opened
// on the test's own database clone, with an agent that may read, write and
// read the call log. assert is an assert service on the same database, for
// facts another producer states.
type fixture struct {
	ctx context.Context
	h   *synthetic.Harness
	// generating serializes the harness's generator, which is not safe for
	// concurrent use, across the parallel subtests sharing the fixture and its
	// copies.
	generating *sync.Mutex
	srv        *mcptest.Server
	assert     *service.AssertService
	reads      *repository.KnowledgeToolRepository
	agent      *mcptest.Agent
	session    *sdkmcp.ClientSession
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	h := synthetic.NewHarnessForNamespace(t, ctx, "k"+uuid.NewString()[:8], factory.DefaultSeed)
	tools := mcpknowledge.KnowledgeTools(mcptest.KnowledgeToolDeps(t, h))
	tools = append(tools, mcpagent.AgentTools(repository.NewMCPRepository(h.Database()))...)
	f := &fixture{
		ctx: ctx, h: h, generating: &sync.Mutex{}, srv: mcptest.New(t, h, tools),
		assert: mcptest.AssertService(t, h), reads: repository.NewKnowledgeToolRepository(h.Database().Queries),
	}
	f.agent = f.srv.Agent(t, "crm:read", "crm:write", "calls:read")
	f.session = f.agent.Session(t)
	return f
}

// own is the fixture with an agent of its own, so a parallel subtest reads
// back its own calls through lastCall.
func (f *fixture) own(t *testing.T) *fixture {
	t.Helper()
	g := *f
	g.agent = f.srv.Agent(t, "crm:read", "crm:write", "calls:read")
	g.session = g.agent.Session(t)
	return &g
}

// seed stores a contact built by the harness's generator; its person node
// is the subject of its facts.
func (f *fixture) seed(t *testing.T) uuid.UUID {
	t.Helper()
	f.generating.Lock()
	spec := f.h.Generator().Contact()
	f.generating.Unlock()
	c, err := f.h.SeedContact(f.ctx, spec)
	require.NoError(t, err)
	return c.ID
}

// deleted seeds a contact and soft-deletes it as the GUI does.
func (f *fixture) deleted(t *testing.T) uuid.UUID {
	t.Helper()
	id := f.seed(t)
	require.NoError(t, f.h.ContactService().DeleteContact(f.ctx, id))
	return id
}

// text is a text fact about subject, written through the assert service with
// one locator of the given producer.
func text(subject uuid.UUID, predicate, value string, locator service.ProvenanceLocator) service.AssertRequest {
	return service.AssertRequest{
		SubjectNodeID: subject, PredicateKey: predicate, ValueText: &value,
		Confidence: 90, Locators: []service.ProvenanceLocator{locator},
	}
}

// agentLocator is the locator an MCP call's fact carries (MCP-040.agent-provenance).
func agentLocator(callID uuid.UUID) service.ProvenanceLocator {
	return service.ProvenanceLocator{SourceKind: repository.SourceKindAgentSession, SourceID: mcp.SourceRef(callID), ProducerKind: repository.ProducerKindAgent}
}

// userLocator is a locator of the user's own edit.
func userLocator() service.ProvenanceLocator {
	return service.ProvenanceLocator{SourceKind: repository.SourceKindUser, SourceID: "user:" + uuid.NewString(), ProducerKind: repository.ProducerKindUser}
}

// extractorLocator is a locator of the extractor reading a transcript, with
// the quote it read.
func extractorLocator(quote string) service.ProvenanceLocator {
	return service.ProvenanceLocator{
		SourceKind: repository.SourceKindAnarlogTranscript, SourceID: "transcript:" + uuid.NewString(),
		ProducerKind: repository.ProducerKindExtractor, Quote: &quote,
	}
}

// direct asserts req through the assert service in its own transaction.
func (f *fixture) direct(t *testing.T, req service.AssertRequest) *repository.Assertion {
	t.Helper()
	a, err := f.assert.Assert(f.ctx, req)
	require.NoError(t, err)
	return a
}

// call calls a tool with raw JSON arguments. It fails the test on a JSON-RPC
// error and returns the result's text and whether it is a tool error.
func (f *fixture) call(t *testing.T, name, args string) (string, bool) {
	t.Helper()
	res, err := f.session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: json.RawMessage(args)})
	require.NoError(t, err)
	require.Len(t, res.Content, 1)
	content, ok := res.Content[0].(*sdkmcp.TextContent)
	require.True(t, ok)
	return content.Text, res.IsError
}

// ok calls a tool, requires a result that is not an error and decodes it into
// out.
func (f *fixture) ok(t *testing.T, name, args string, out any) {
	t.Helper()
	result, isError := f.call(t, name, args)
	require.False(t, isError, result)
	require.NoError(t, json.Unmarshal([]byte(result), out))
}

// refused calls a tool and requires a tool error, whose text it returns.
func (f *fixture) refused(t *testing.T, name, args string) string {
	t.Helper()
	result, isError := f.call(t, name, args)
	require.True(t, isError, result)
	return result
}

// malformed calls a tool and requires that the input failed its schema.
func (f *fixture) malformed(t *testing.T, name, args string) {
	t.Helper()
	_, err := f.session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: json.RawMessage(args)})
	var rpcErr *jsonrpc.Error
	require.ErrorAs(t, err, &rpcErr)
	require.EqualValues(t, jsonrpc.CodeInvalidParams, rpcErr.Code)
}

// asserted is assert_fact's and review_proposal's result.
type asserted struct {
	ID                     uuid.UUID `json:"id"`
	Status                 string    `json:"status"`
	ObjectContactPredicate *string   `json:"object_contact_predicate"`
}

// assertFact calls assert_fact about contact with the fact's fields, a JSON
// object's members, and requires success.
func (f *fixture) assertFact(t *testing.T, contact uuid.UUID, fields string) asserted {
	t.Helper()
	var out asserted
	f.ok(t, "assert_fact", factArgs(contact, fields), &out)
	return out
}

// factArgs is assert_fact's arguments about contact with the fact's fields.
func factArgs(contact uuid.UUID, fields string) string {
	return `{"intent":"record what Spencer learned","request_id":"` + uuid.NewString() + `","contact_id":"` + contact.String() + `",` + fields + `}`
}

// listedFact is one fact as list_facts and list_proposals return it.
type listedFact struct {
	ID        uuid.UUID       `json:"id"`
	Predicate string          `json:"predicate"`
	Value     json.RawMessage `json:"value"`
	Subject   *listedNode     `json:"subject"`
	Object    *listedNode     `json:"object"`
	ValidFrom *string         `json:"valid_from"`
	ValidTo   *string         `json:"valid_to"`
	Status    string          `json:"status"`
}

// listedNode is an edge's end as the tools list it.
type listedNode struct {
	Label struct {
		Text string `json:"text"`
	} `json:"label"`
	ContactID *uuid.UUID `json:"contact_id"`
}

// textValue is a listed text value.
func (l listedFact) textValue(t *testing.T) string {
	t.Helper()
	var v struct {
		Text string `json:"text"`
	}
	require.NoError(t, json.Unmarshal(l.Value, &v))
	return v.Text
}

type factPage struct {
	Items      []listedFact `json:"items"`
	NextCursor string       `json:"next_cursor"`
}

// facts calls list_facts for contact with extra arguments, members of the
// arguments object or empty.
func (f *fixture) facts(t *testing.T, contact uuid.UUID, extra string) factPage {
	t.Helper()
	args := `{"intent":"prepare for a call","contact_id":"` + contact.String() + `"`
	if extra != "" {
		args += "," + extra
	}
	var page factPage
	f.ok(t, "list_facts", args+"}", &page)
	return page
}

// count is how many facts list_facts holds for contact, history included.
func (f *fixture) count(t *testing.T, contact uuid.UUID) int {
	t.Helper()
	return len(f.facts(t, contact, `"limit":25,"include_history":true`).Items)
}

// byID finds the listed fact with the id.
func byID(t *testing.T, items []listedFact, id uuid.UUID) listedFact {
	t.Helper()
	for _, item := range items {
		if item.ID == id {
			return item
		}
	}
	t.Fatalf("no listed fact %s", id)
	return listedFact{}
}

// ids returns the ids of the listed facts.
func ids(items []listedFact) []uuid.UUID {
	out := make([]uuid.UUID, len(items))
	for i, item := range items {
		out[i] = item.ID
	}
	return out
}

// gotCall is get_call's result as the agent receives it.
type gotCall struct {
	ID         uuid.UUID   `json:"id"`
	Tool       string      `json:"tool"`
	Outcome    string      `json:"outcome"`
	Changes    []gotChange `json:"changes"`
	Operations []gotCall   `json:"operations"`
}

// gotChange is one change row of get_call's result.
type gotChange struct {
	Entity   string                 `json:"entity"`
	EntityID uuid.UUID              `json:"entity_id"`
	Field    string                 `json:"field"`
	Previous service.AssertionState `json:"previous"`
	Current  service.AssertionState `json:"current"`
}

// lastCall reads the agent's newest call whole, through list_calls and
// get_call.
func (f *fixture) lastCall(t *testing.T) gotCall {
	t.Helper()
	var page struct {
		Items []struct {
			ID uuid.UUID `json:"id"`
		} `json:"items"`
	}
	f.ok(t, "list_calls", `{"intent":"audit","limit":1,"agent_id":"`+f.agent.ID.String()+`"}`, &page)
	require.Len(t, page.Items, 1)
	var got gotCall
	f.ok(t, "get_call", `{"intent":"audit","call_id":"`+page.Items[0].ID.String()+`"}`, &got)
	return got
}

// jsonString quotes s as a JSON string.
func jsonString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// assertNotNamed requires that result, a tool's JSON result, names the
// contact by neither its id nor its full name. The name is matched as a whole
// JSON string, quoted as the tool quotes it: the generator gives a repeated
// name a sequence-number suffix, so another contact's correct label can start
// with this contact's name.
func assertNotNamed(t *testing.T, result string, contact uuid.UUID, fullName string) {
	t.Helper()
	assert.NotContains(t, result, contact.String(), "the contact is named by its id")
	assert.NotContains(t, result, jsonString(fullName), "the contact is named by its full name")
}

// propose writes req through the assert service as a proposal awaiting
// review, as a producer asking for confirmation does.
func (f *fixture) propose(t *testing.T, req service.AssertRequest) *repository.Assertion {
	t.Helper()
	req.ForceConfirm = true
	a := f.direct(t, req)
	require.Equal(t, repository.AssertionStatusProposed, a.Status)
	return a
}

// proposeEdge stores the user's always-confirm edge of predicate from
// subject to object through the harness, and requires it to land proposed.
func (f *fixture) proposeEdge(t *testing.T, subject uuid.UUID, predicate string, object uuid.UUID) uuid.UUID {
	t.Helper()
	f.generating.Lock()
	spec := f.h.Generator().EdgeAssertion(predicate, object)
	f.generating.Unlock()
	res, err := f.h.ReplayAssertion(f.ctx, subject, spec)
	require.NoError(t, err)
	require.Equal(t, repository.AssertionStatusProposed, f.status(t, res.AssertionID))
	return res.AssertionID
}

// status reads an assertion's stored status.
func (f *fixture) status(t *testing.T, id uuid.UUID) string {
	t.Helper()
	a, err := repository.NewAssertionRepository(f.h.Database().Queries).GetAssertion(f.ctx, id)
	require.NoError(t, err)
	return a.Status
}

// listedProposal is one proposal as list_proposals returns it.
type listedProposal struct {
	listedFact
	ContactID uuid.UUID    `json:"contact_id"`
	Replaces  []listedFact `json:"replaces"`
	Producers []string     `json:"producers"`
	Notes     []struct {
		ID   uuid.UUID `json:"id"`
		Body struct {
			Text string `json:"text"`
		} `json:"body"`
	} `json:"notes"`
}

type proposalPage struct {
	Items      []listedProposal `json:"items"`
	NextCursor string           `json:"next_cursor"`
}

// proposals calls list_proposals with extra arguments, members of the
// arguments object or empty.
func (f *fixture) proposals(t *testing.T, extra string) proposalPage {
	t.Helper()
	args := `{"intent":"review what is pending"`
	if extra != "" {
		args += "," + extra
	}
	var page proposalPage
	f.ok(t, "list_proposals", args+"}", &page)
	return page
}

// proposalAbout lists the proposals about contact and returns the one with
// the id.
func (f *fixture) proposalAbout(t *testing.T, contact, id uuid.UUID) listedProposal {
	t.Helper()
	for _, p := range f.proposals(t, `"limit":25,"contact_id":"`+contact.String()+`"`).Items {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("no listed proposal %s", id)
	return listedProposal{}
}

// reviewArgs is review_proposal's arguments for the proposal with the
// review's fields.
func reviewArgs(proposal uuid.UUID, fields string) string {
	return `{"intent":"settle a pending fact","request_id":"` + uuid.NewString() + `","proposal_id":"` + proposal.String() + `",` + fields + `}`
}

// replaces is the replaces member naming ids.
func replaces(ids ...uuid.UUID) string {
	b, err := json.Marshal(append([]uuid.UUID{}, ids...))
	if err != nil {
		panic(err)
	}
	return `"replaces":` + string(b)
}
