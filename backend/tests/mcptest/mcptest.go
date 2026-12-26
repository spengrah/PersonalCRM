// Package mcptest drives mcp.NewHandler in a test: it serves the given tools
// against a synthetic harness's database and stores agents whose requests
// carry the mcp.Caller their stored grants give, loaded on every request as
// the bearer-token middleware loads them, under the request deadline the
// middleware starts before it loads them.
package mcptest

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/events"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpcontacts"
	"personal-crm/backend/internal/mcpinteractions"
	"personal-crm/backend/internal/mcpknowledge"
	"personal-crm/backend/internal/mcpresearch"
	"personal-crm/backend/internal/mcpserver"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/internal/synthetic/replay"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// Server is mcp.NewHandler over a test's tools and database.
type Server struct {
	handler http.Handler
	calls   *repository.MCPRepository
	timeout time.Duration
}

// Option changes how New serves requests.
type Option func(*Server)

// RequestTimeout gives each request a deadline of d from when it arrives, in
// place of mcp.RequestTimeout.
func RequestTimeout(d time.Duration) Option {
	return func(s *Server) { s.timeout = d }
}

// New builds mcp.NewHandler for tools against the harness's database. Each
// request has a deadline of mcp.RequestTimeout from when it arrives, unless
// an option gives another.
func New(t *testing.T, h *synthetic.Harness, tools []mcp.Tool, opts ...Option) *Server {
	t.Helper()
	calls := repository.NewMCPRepository(h.Database())
	s := &Server{
		handler: mcp.NewHandler(mcp.HandlerDeps{Database: h.Database(), Calls: calls}, tools),
		calls:   calls,
		timeout: mcp.RequestTimeout,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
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
		ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
		defer cancel()
		auth, err := s.calls.GetCredentialForAuth(ctx, keyID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		check := mcp.ValidateGrants(auth.Agent.Grants)
		permissions := check.Permissions
		if len(check.Problems) > 0 {
			permissions = nil
		}
		s.handler.ServeHTTP(w, r.WithContext(mcp.WithCaller(ctx, mcp.Caller{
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
	return a.PostWithHeader(t, body, nil)
}

// PostWithHeader sends body as Post does, with header's fields added to the
// request's.
func (a *Agent) PostWithHeader(t *testing.T, body []byte, header http.Header) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for name, values := range header {
		for _, v := range values {
			req.Header.Add(name, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

// ContactMethodService is the production contact method service on the
// harness's database, with an event bus and a rematch registry as crm-api
// passes it, so a method write publishes its rematch event and job in its
// transaction. The registry holds a stand-in handler for which a new email
// method is eligible.
func ContactMethodService(t *testing.T, h *synthetic.Harness) *service.ContactMethodService {
	t.Helper()
	rematch := service.NewRematchService()
	rematch.Register(emailRematchHandler{})
	return service.NewContactMethodService(h.Database(), bus(t, h), rematch)
}

// KnowledgeToolDeps are the knowledge tools' dependencies as crm-api builds
// them, over the production AssertService on the harness's database with an
// event bus, so an assertion publishes its events and jobs in its
// transaction.
func KnowledgeToolDeps(t *testing.T, h *synthetic.Harness) mcpknowledge.KnowledgeToolDeps {
	t.Helper()
	database := h.Database()
	assert := AssertService(t, h)
	contacts := repository.NewIdentityRepository(database.Queries)
	predicates := repository.NewPredicateRepository(database.Queries)
	return mcpknowledge.KnowledgeToolDeps{
		Facts:     mcpknowledge.NewFacts(assert, predicates, contacts),
		Knowledge: mcpknowledge.NewKnowledge(database, assert, repository.NewKnowledgeToolRepository(database.Queries), predicates, contacts),
	}
}

// ResearchToolDeps are submit_research's dependencies as crm-api builds
// them, on the harness's database, over the production contact, contact
// method and assert services with an event bus.
func ResearchToolDeps(t *testing.T, h *synthetic.Harness) mcpresearch.ResearchToolDeps {
	t.Helper()
	database := h.Database()
	contacts := repository.NewIdentityRepository(database.Queries)
	predicates := repository.NewPredicateRepository(database.Queries)
	return mcpresearch.ResearchToolDeps{
		Calls:      repository.NewMCPRepository(database),
		Identity:   contacts,
		Predicates: predicates,
		Facts:      mcpknowledge.NewFacts(AssertService(t, h), predicates, contacts),
		Contacts:   h.ContactService(),
		Methods:    ContactMethodService(t, h),
		Notes:      NoteService(h),
	}
}

// NoteService is the production note service on the harness's database.
func NoteService(h *synthetic.Harness) *service.NoteService {
	return service.NewNoteService(repository.NewNoteRepository(h.Database().Queries), h.ContactRepo())
}

// AssertService is the production assert service on the harness's database,
// with an event bus.
func AssertService(t *testing.T, h *synthetic.Harness) *service.AssertService {
	t.Helper()
	database := h.Database()
	return service.NewAssertService(database.Pool,
		repository.NewNodeRepository(database.Queries), repository.NewEntityRepository(database.Queries),
		repository.NewPredicateRepository(database.Queries), repository.NewAssertionRepository(database.Queries),
		bus(t, h))
}

// bus is an event bus on the harness's database whose River client only
// inserts, onto the harness's private queue, whose client works each job; the
// test's cleanup waits for those jobs to finalize before the harness's
// teardown stops that client.
func bus(t *testing.T, h *synthetic.Harness) *events.Bus {
	t.Helper()
	drainCtx := context.WithoutCancel(t.Context())
	t.Cleanup(func() { require.NoError(t, h.DrainGateB(drainCtx)) })
	database := h.Database()
	client, err := river.NewClient(riverpgxv5.New(database.Pool), &river.Config{
		Hooks: []rivertype.Hook{&queueRouter{queue: replay.SyntheticQueueName(h.Namespace())}},
	})
	require.NoError(t, err)
	return events.NewBus(database.Pool, client, repository.NewEventRepository(database.Queries))
}

// queueRouter puts every job its client inserts on one queue.
type queueRouter struct {
	river.HookDefaults
	queue string
}

func (r *queueRouter) InsertBegin(_ context.Context, params *rivertype.JobInsertParams) error {
	params.Queue = r.queue
	return nil
}

// emailRematchHandler stands in for a provider's rematch handler, so a new
// email method is eligible for a rematch.
type emailRematchHandler struct{}

func (emailRematchHandler) IdentifierType() string { return "email" }
func (emailRematchHandler) Rematch(context.Context, uuid.UUID, string) (int, error) {
	return 0, nil
}

// InteractionContentService is the contact page's interaction history read,
// on the harness's database.
func InteractionContentService(h *synthetic.Harness) *service.InteractionContentService {
	q := h.Database().Queries
	return service.NewInteractionContentService(
		h.InteractionRepo(), h.CommsRepo(), h.TelegramRepo(), h.MessagesRepo(),
		repository.NewMeetingNoteRepository(q), h.CalendarEventRepo(), repository.NewPhoneCallRepository(q), h.ContactRepo(),
	)
}

// SuggestionService is the production import-candidate suggestion service on
// the harness's database.
func SuggestionService(h *synthetic.Harness) *service.SuggestionService {
	database := h.Database()
	q := database.Queries
	contactMethodRepo := repository.NewContactMethodRepository(q)
	enrichmentRepo := repository.NewEnrichmentRepository(q)
	enrichmentService := service.NewEnrichmentService(
		database, h.ContactRepo(), contactMethodRepo, enrichmentRepo, nil, nil, nil, nil, nil,
	)
	return service.NewSuggestionService(
		repository.NewExternalContactRepository(q),
		h.ContactRepo(),
		contactMethodRepo,
		enrichmentService,
		service.NewImportMatchService(h.ContactRepo()),
		database,
	)
}

// ToolDeps is every registration group's dependencies on the harness's
// database, as crm-api builds them in cutover mode, with calls holding the
// agents and the call log.
func ToolDeps(t *testing.T, h *synthetic.Harness, calls *repository.MCPRepository) mcpserver.ToolDeps {
	t.Helper()
	return mcpserver.ToolDeps{
		Calls: calls,
		Contacts: mcpcontacts.ContactToolDeps{
			Contacts:   h.ContactService(),
			Methods:    ContactMethodService(t, h),
			Households: service.NewHouseholdService(h.Database(), h.ContactService(), accelerated.GetCurrentTime),
		},
		Notes: NoteService(h),
		Interactions: mcpinteractions.InteractionToolDeps{
			Contacts: h.ContactService(),
			Content:  InteractionContentService(h),
			Log:      h.ManualInteractionHandler(),
		},
		Suggestions: SuggestionService(h),
		Knowledge:   KnowledgeToolDeps(t, h),
		Research:    ResearchToolDeps(t, h),
		Corrections: h.InteractionCorrectionService(),
		Assert:      AssertService(t, h),
	}
}
