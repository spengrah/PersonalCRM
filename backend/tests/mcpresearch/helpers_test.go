//go:build integration_testdb

package mcpresearch

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/matching"
	"personal-crm/backend/internal/mcpcontacts"
	"personal-crm/backend/internal/mcpserver"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/tests/mcptest"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// fixture serves the registry mcpserver.Tools assembles on a synthetic
// harness opened on the test's own database clone, with an agent holding only
// research:submit and an operator holding calls:read. Each test reads what a
// submission changed through the repositories, since the research agent can
// read nothing.
type fixture struct {
	ctx        context.Context
	h          *synthetic.Harness
	srv        *mcptest.Server
	researcher *sdkmcp.ClientSession
	research   *mcptest.Agent
	operator   *sdkmcp.ClientSession
	assert     *service.AssertService
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	h := synthetic.NewHarnessForNamespace(t, ctx, "r"+uuid.NewString()[:8], factory.DefaultSeed)
	deps := mcpserver.ToolDeps{
		Calls: repository.NewMCPRepository(h.Database()),
		Contacts: mcpcontacts.ContactToolDeps{
			Contacts:   h.ContactService(),
			Methods:    mcptest.ContactMethodService(t, h),
			Households: service.NewHouseholdService(h.Database(), h.ContactService(), accelerated.GetCurrentTime),
		},
		Knowledge: mcptest.KnowledgeToolDeps(t, h),
		Research:  mcptest.ResearchToolDeps(t, h),
	}
	f := &fixture{ctx: ctx, h: h, srv: mcptest.New(t, h, mcpserver.Tools(deps)), assert: mcptest.AssertService(t, h)}
	f.research = f.srv.Agent(t, "research:submit")
	f.researcher = f.research.Session(t)
	f.operator = f.srv.Agent(t, "calls:read").Session(t)
	return f
}

// own is the fixture with a research agent of its own, so a parallel
// subtest's calls and request ids are its own.
func (f *fixture) own(t *testing.T) *fixture {
	t.Helper()
	g := *f
	g.research = f.srv.Agent(t, "research:submit")
	g.researcher = g.research.Session(t)
	return &g
}

// newName is a person's name no other test's contact has.
func newName() string {
	return "Rowan Ellery " + strings.ToUpper(uuid.NewString()[:8])
}

// newEmail is an email address no other test's contact has.
func newEmail() string {
	return uuid.NewString() + "@research.example"
}

// seed stores a contact with the name and methods, as the GUI creates one.
func (f *fixture) seed(t *testing.T, name string, methods ...factory.MethodSpec) uuid.UUID {
	t.Helper()
	c, err := f.h.SeedContact(f.ctx, factory.ContactSpec{FullName: name, Methods: methods})
	require.NoError(t, err)
	return c.ID
}

func method(kind repository.ContactMethodType, value string) factory.MethodSpec {
	return factory.MethodSpec{Type: string(kind), Value: value}
}

// primary is a method the contact is reached by first.
func primary(kind repository.ContactMethodType, value string) factory.MethodSpec {
	return factory.MethodSpec{Type: string(kind), Value: value, IsPrimary: true}
}

// args is submit_research's arguments: request id and the members of the
// submission, a JSON object's members.
func args(requestID, members string) string {
	return `{"intent":"research a person for Spencer","request_id":"` + requestID + `",` + members + `}`
}

// personWithEmail is a person member naming name and one email.
func personWithEmail(name, email string) string {
	return `"person":{"name":` + jsonString(name) + `,"emails":[` + jsonString(email) + `]}`
}

// identifier is one identifier a submission gives.
type identifier struct {
	kind  repository.ContactMethodType
	value string
}

// personOf is a person member naming name and the identifiers: each email
// and phone in its own list, and each other kind as a handle.
func personOf(name string, ids ...identifier) string {
	emails, phones, handles := []string{}, []string{}, []string{}
	for _, id := range ids {
		switch id.kind {
		case repository.ContactMethodEmail:
			emails = append(emails, jsonString(id.value))
		case repository.ContactMethodPhone:
			phones = append(phones, jsonString(id.value))
		default:
			handles = append(handles, `{"type":"`+string(id.kind)+`","value":`+jsonString(id.value)+`}`)
		}
	}
	return `"person":{"name":` + jsonString(name) + `,"emails":[` + strings.Join(emails, ",") + `],"phones":[` + strings.Join(phones, ",") +
		`],"handles":[` + strings.Join(handles, ",") + `]}`
}

// call calls a tool and returns the answer's text and whether it is a tool
// error. It fails the test on a JSON-RPC error.
func call(t *testing.T, session *sdkmcp.ClientSession, name, arguments string) (string, bool) {
	t.Helper()
	res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: json.RawMessage(arguments)})
	require.NoError(t, err)
	require.Len(t, res.Content, 1)
	text, ok := res.Content[0].(*sdkmcp.TextContent)
	require.True(t, ok)
	return text.Text, res.IsError
}

// submit calls submit_research as the fixture's research agent and requires
// a result that is not an error, whose text it returns.
func (f *fixture) submit(t *testing.T, arguments string) string {
	t.Helper()
	text, isError := call(t, f.researcher, "submit_research", arguments)
	require.False(t, isError, text)
	return text
}

// rejected calls a tool as the fixture's research agent and requires that
// it was refused before it ran, with a JSON-RPC invalid-params error, whose
// message it returns. The call's row says whether it was malformed or
// denied.
func (f *fixture) rejected(t *testing.T, name, arguments string) string {
	t.Helper()
	_, err := f.researcher.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: json.RawMessage(arguments)})
	var rpcErr *jsonrpc.Error
	require.ErrorAs(t, err, &rpcErr)
	require.EqualValues(t, jsonrpc.CodeInvalidParams, rpcErr.Code)
	return rpcErr.Message
}

const (
	receivedResult = `{"status":"received"}`
	droppedResult  = `{"message":"Not applied: these details fit more than one person, someone with a different name, or someone with the same name and none of these identifiers. If you have another verified identifier, resubmit with only verified identifiers and a new request_id. Otherwise tell the user this research was dropped.","status":"dropped"}`
)

// holders are the live contacts holding value as a method of the type.
func (f *fixture) holders(t *testing.T, kind repository.ContactMethodType, value string) []uuid.UUID {
	t.Helper()
	matches, err := repository.NewIdentityRepository(f.h.Database().Queries).FindContactMethodsByValue(f.ctx,
		[]string{string(kind)}, repository.NormalizeContactMethodValueForUniqueness(string(kind), value))
	require.NoError(t, err)
	var ids []uuid.UUID
	for _, m := range matches {
		ids = append(ids, m.ContactID)
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	return ids
}

// namesakes are how many live contacts have a full name that normalizes
// equal to name.
func (f *fixture) namesakes(t *testing.T, name string) int {
	t.Helper()
	names, err := f.h.Database().Queries.ListLiveContactFullNames(f.ctx)
	require.NoError(t, err)
	n := 0
	for _, stored := range names {
		if matching.NormalizePersonName(stored) == matching.NormalizePersonName(name) {
			n++
		}
	}
	return n
}

// personState is what a submission about a person could change: the
// contacts holding each of its identifiers, the live contacts of its name,
// and each seeded contact's methods, notes and assertions.
type personState struct {
	Holders    map[identifier][]uuid.UUID
	Namesakes  int
	Methods    map[uuid.UUID][]repository.ContactMethod
	Notes      map[uuid.UUID][]note
	Assertions map[uuid.UUID][]repository.Assertion
}

// state reads personState for a submission naming name and ids, about the
// seeded contacts.
func (f *fixture) state(t *testing.T, name string, ids []identifier, seeded []uuid.UUID) personState {
	t.Helper()
	s := personState{
		Holders:    map[identifier][]uuid.UUID{},
		Namesakes:  f.namesakes(t, name),
		Methods:    map[uuid.UUID][]repository.ContactMethod{},
		Notes:      map[uuid.UUID][]note{},
		Assertions: map[uuid.UUID][]repository.Assertion{},
	}
	for _, id := range ids {
		s.Holders[id] = f.holders(t, id.kind, id.value)
	}
	for _, c := range seeded {
		s.Methods[c] = f.methods(t, c)
		s.Notes[c] = f.notes(t, c)
		s.Assertions[c] = f.assertions(t, c)
	}
	return s
}

// methods are the contact's stored methods.
func (f *fixture) methods(t *testing.T, contact uuid.UUID) []repository.ContactMethod {
	t.Helper()
	ms, err := repository.NewContactMethodRepository(f.h.Database().Queries).ListContactMethodsByContact(f.ctx, contact)
	require.NoError(t, err)
	return ms
}

// assertions are the contact's stored assertions, as subject.
func (f *fixture) assertions(t *testing.T, contact uuid.UUID) []repository.Assertion {
	t.Helper()
	as, err := repository.NewAssertionRepository(f.h.Database().Queries).ListAssertionsBySubject(f.ctx, contact)
	require.NoError(t, err)
	return as
}

// note is one of a contact's stored notes.
type note struct {
	Body      string
	Category  string
	SourceRef string
}

// notes are the contact's stored notes.
func (f *fixture) notes(t *testing.T, contact uuid.UUID) []note {
	t.Helper()
	rows, err := f.h.Database().Queries.ListContactNotes(f.ctx, db.ListContactNotesParams{ContactID: contact, Limit: 100})
	require.NoError(t, err)
	out := make([]note, 0, len(rows))
	for _, r := range rows {
		out = append(out, note{Body: r.Body, Category: deref(r.Category), SourceRef: deref(r.SourceRef)})
	}
	return out
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// gotCall is get_call's result as the operator reads it.
type gotCall struct {
	ID         uuid.UUID       `json:"id"`
	Tool       string          `json:"tool"`
	Outcome    string          `json:"outcome"`
	ReplayOf   *uuid.UUID      `json:"replay_of"`
	Arguments  json.RawMessage `json:"arguments"`
	Result     json.RawMessage `json:"result"`
	Operations []gotCall       `json:"operations"`
}

// lastCall reads the research agent's newest call whole, as the operator.
func (f *fixture) lastCall(t *testing.T) gotCall {
	t.Helper()
	var page struct {
		Items []struct {
			ID uuid.UUID `json:"id"`
		} `json:"items"`
	}
	text, isError := call(t, f.operator, "list_calls", `{"intent":"audit","limit":1,"agent_id":"`+f.research.ID.String()+`"}`)
	require.False(t, isError, text)
	require.NoError(t, json.Unmarshal([]byte(text), &page))
	require.Len(t, page.Items, 1)
	text, isError = call(t, f.operator, "get_call", `{"intent":"audit","call_id":"`+page.Items[0].ID.String()+`"}`)
	require.False(t, isError, text)
	var got gotCall
	require.NoError(t, json.Unmarshal([]byte(text), &got))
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
