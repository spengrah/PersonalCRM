package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/cadence"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/logger"
	"personal-crm/backend/internal/repository"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxRequestBody = 1 << 20
	RequestTimeout = 30 * time.Second
	// RecordReserve is the end of a request's deadline that a call's work
	// cannot use: reading the body and running a tool end this long before
	// the deadline, so a call whose work ran out of time still has time to
	// write its call row (MCP-028.one-row-per-attempt).
	RecordReserve = 5 * time.Second
)

// instructions is what the server tells every client about itself at now
// (spec "Placement and transport", Instructions). A client receives them when
// it connects, so the day they give is the day it connected on.
func instructions(now time.Time) string {
	return "This is Spencer's personal CRM: the people he knows, how to reach them, and what he knows and has done with them. " +
		calendar(now) + " " +
		"Every tool takes intent: name the job you are doing for Spencer, in a few words, since he reads it in the call log. " +
		"Every write also takes request_id: use a new one for each write, and resend the same one only to retry that write. " +
		"The tools listed are the ones you may call. " +
		"When no tool fits what you need, or a tool's result is not what you expected, call send_feedback and say what you were trying to do."
}

// calendar is the sentence of the instructions that names the timezone the
// CRM reads calendar days in, time.Local, and the day cadence.Today gives at
// now. A process whose time.Local came from the system has no zone name, so
// the zone's abbreviation names it.
func calendar(now time.Time) string {
	local := now.In(time.Local)
	zone := time.Local.String()
	if zone == "Local" {
		zone, _ = local.Zone()
	}
	return fmt.Sprintf("The CRM's days are those of its timezone, %s (UTC%s), where today is %s as you connect: resolve today, yesterday and every date you give in it.",
		zone, local.Format("-07:00"), cadence.Today(now).Format("Monday 2006-01-02"))
}

// HandlerDeps is what the MCP handler needs.
type HandlerDeps struct {
	Database *db.Database
	Calls    *repository.MCPRepository
}

// NewHandler serves MCP requests over the given tools and batch. A request
// must carry a Caller (WithCaller): one without is refused with 401. Each
// request gets a server built from the registry filtered by its Caller's
// permissions, so tools/list and tools/call both offer exactly the tools the
// caller's grants admit. Nothing caches a built server or a grant set.
func NewHandler(deps HandlerDeps, tools []Tool) http.Handler {
	if deps.Database == nil || deps.Calls == nil {
		panic("mcp: NewHandler needs a database and the call repository")
	}
	registry := served(tools)
	seen := map[string]bool{}
	for _, t := range registry {
		if seen[t.name] {
			panic(fmt.Sprintf("mcp: tool %q registered twice", t.name))
		}
		seen[t.name] = true
	}
	p := &pipeline{deps: deps}

	sdk := sdkmcp.NewStreamableHTTPHandler(func(r *http.Request) *sdkmcp.Server {
		caller, _ := CallerFrom(r.Context())
		state, _ := r.Context().Value(requestStateKey{}).(*requestState)
		return p.server(caller, registry, state)
	}, &sdkmcp.StreamableHTTPOptions{
		Stateless:           true,
		JSONResponse:        true,
		MaxRequestBodyBytes: maxRequestBody,
		Logger:              logger.NewSlogLogger(logger.Get()),
	})
	protected := http.NewCrossOriginProtection().Handler(sdk)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, ok := CallerFrom(r.Context())
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), RequestTimeout)
		defer cancel()
		deadline, _ := ctx.Deadline()
		state := &requestState{deadline: deadline, calls: map[jsonrpc.ID]bool{}}
		// The SDK reads the whole body before any method runs, and a read
		// ignores the context: the connection's read deadline bounds it.
		// Reading the body is the call's work, so it ends at the work
		// deadline.
		if err := http.NewResponseController(w).SetReadDeadline(state.workDeadline()); err != nil {
			logger.Warn().Err(err).Str("agent_id", caller.AgentID.String()).
				Msg("mcp: the request body's read has no deadline")
		}
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		body := &receivedBody{ReadCloser: r.Body}
		sdkReq := r.WithContext(context.WithValue(ctx, requestStateKey{}, state))
		sdkReq.Body = body
		protected.ServeHTTP(sw, sdkReq)
		p.settleUndispatched(ctx, caller, registry, state, sw.status, body.whole())
	})
}

// receivedBody keeps what the SDK reads of a request body, to find the
// calls it answered without dispatching.
type receivedBody struct {
	io.ReadCloser
	read  bytes.Buffer
	ended bool
}

func (b *receivedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.read.Write(p[:n])
	if errors.Is(err, io.EOF) {
		b.ended = true
	}
	return n, err
}

// whole is the body when the SDK read all of it and it is within the cap,
// and nil otherwise: when the SDK refused the request before reading its
// body, or the body could not be read, or exceeds the cap. The SDK reads at
// most the cap and one byte.
func (b *receivedBody) whole() []byte {
	if !b.ended || b.read.Len() > maxRequestBody {
		return nil
	}
	return b.read.Bytes()
}

// requestState is what an HTTP request shares with the server built for it:
// the request's deadline, which the SDK does not pass to the methods it
// dispatches, whether any message was dispatched, and the JSON-RPC ids of
// the tools/call requests dispatched. A call row is written under deadline;
// the call's work runs under workDeadline.
type requestState struct {
	deadline   time.Time
	dispatched atomic.Bool
	mu         sync.Mutex
	calls      map[jsonrpc.ID]bool
}

// workDeadline is when a call's work, reading the request body among it,
// must end: RecordReserve before the request's deadline.
func (s *requestState) workDeadline() time.Time {
	return s.deadline.Add(-RecordReserve)
}

func (s *requestState) dispatchedCall(id jsonrpc.ID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[id]
}

func (s *requestState) markCall(id jsonrpc.ID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[id] = true
}

type requestStateKey struct{}

// settleUndispatched records each tools/call of the body that names a tool
// but that the SDK answered without dispatching, whatever the answer's HTTP
// status: the SDK answers so a call whose params it cannot decode, such as a
// _meta that is not an object, or whose _meta lacks what the protocol
// version it names requires. Its row is denied when the caller may not call
// the tool, as any forbidden call is, and otherwise malformed, holding the
// fields that parsed. A request whose whole body the SDK did not read names
// no tool: one it refused before reading the body, such as for its method,
// media type or origin, and one whose body could not be read or exceeds the
// cap. It has no call row and is logged, as is a body naming no tool.
func (p *pipeline) settleUndispatched(ctx context.Context, caller Caller, registry []Tool, state *requestState, status int, body []byte) {
	recorded := false
	for _, req := range toolCalls(body) {
		if state.dispatchedCall(req.ID) {
			continue
		}
		name, args, ok := namedTool(req.Params)
		if !ok {
			logger.Warn().Str("agent_id", caller.AgentID.String()).Msg("mcp: tools/call names no tool")
			continue
		}
		c := newCall(caller, name, args)
		outcome, code := OutcomeDenied, errorCodeUnknownTool
		if slices.ContainsFunc(registry, func(t Tool) bool { return t.name == name && t.policy.admits(caller.Permissions) }) {
			outcome, code = OutcomeMalformed, errorCodeInvalidArguments
		}
		// The SDK already answered the call with an error and no result.
		if err := p.deps.Calls.InsertCall(ctx, c.row(outcome, code)); err != nil {
			_ = unrecorded(c, err)
		}
		recorded = true
	}
	if !state.dispatched.Load() && !recorded {
		logger.Warn().Int("status", status).Str("agent_id", caller.AgentID.String()).
			Msg("mcp: request refused before it named a tool")
	}
}

// toolCalls returns the tools/call requests a JSON-RPC body holds, alone or
// in a JSON-RPC batch, decoded as the SDK decodes them.
func toolCalls(body []byte) []*jsonrpc.Request {
	var raws []json.RawMessage
	if json.Unmarshal(body, &raws) != nil {
		raws = []json.RawMessage{body}
	}
	var out []*jsonrpc.Request
	for _, raw := range raws {
		msg, err := jsonrpc.DecodeMessage(raw)
		// best-effort: a message the SDK cannot decode was refused at the transport and names no tool.
		if err != nil {
			continue
		}
		if req, ok := msg.(*jsonrpc.Request); ok && req.IsCall() && req.Method == "tools/call" {
			out = append(out, req)
		}
	}
	return out
}

// namedTool reads the tool name and the arguments of tools/call params. ok
// is false when the params name no tool.
func namedTool(params json.RawMessage) (name string, args json.RawMessage, ok bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(params, &fields) != nil {
		return "", nil, false
	}
	n := stringField(fields, "name")
	if n == nil || *n == "" {
		return "", nil, false
	}
	return *n, fields["arguments"], true
}

// server builds the caller's server: the registry filtered by the caller's
// permissions, and the middleware that runs every method under the
// request's deadline and records a call of any other tool denied.
func (p *pipeline) server(caller Caller, registry []Tool, state *requestState) *sdkmcp.Server {
	s := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "personal-crm", Version: "1"}, &sdkmcp.ServerOptions{
		Instructions: instructions(accelerated.GetCurrentTime()),
		Logger:       logger.NewSlogLogger(logger.Get()),
		// The tool list depends on the caller's grants.
		SetCacheable: func(_ context.Context, _ sdkmcp.Request, c *sdkmcp.Cacheable) {
			c.CacheScope = "private"
		},
	})
	admitted := map[string]bool{}
	for _, t := range registry {
		if !t.policy.admits(caller.Permissions) {
			continue
		}
		admitted[t.name] = true
		s.AddTool(t.sdkTool(), func(ctx context.Context, req *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
			return p.run(ctx, state.workDeadline(), newCall(caller, t.name, req.Params.Arguments), t)
		})
	}
	s.AddReceivingMiddleware(func(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
		return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
			state.dispatched.Store(true)
			ctx, cancel := context.WithDeadline(ctx, state.deadline)
			defer cancel()
			call, ok := req.(*sdkmcp.CallToolRequest)
			if method != "tools/call" || !ok {
				return next(ctx, method, req)
			}
			state.markCall(call.ID)
			params := call.Params
			if admitted[params.Name] {
				return next(ctx, method, req)
			}
			if params.Name == "" {
				logger.Warn().Str("agent_id", caller.AgentID.String()).Msg("mcp: tools/call names no tool")
				return next(ctx, method, req)
			}
			// The SDK answers a tool missing from the caller's server as it
			// answers a tool that does not exist.
			c := newCall(caller, params.Name, params.Arguments)
			res, err := next(ctx, method, req)
			if insertErr := p.deps.Calls.InsertCall(ctx, c.row(OutcomeDenied, errorCodeUnknownTool)); insertErr != nil {
				return nil, unrecorded(c, insertErr)
			}
			return res, err
		}
	})
	return s
}

// Declaration is what one served tool declares about who may call it.
// Permissions are those any one of which admits the tool: the one permission
// of RequiresPermission, batch's derived set, none for AnyAgent.
type Declaration struct {
	Name        string
	AnyAgent    bool
	Permissions []Permission
}

// Declarations returns one Declaration for each tool NewHandler serves over
// tools, batch included when it is served. It applies no caller's grants.
func Declarations(tools []Tool) []Declaration {
	registry := served(tools)
	out := make([]Declaration, 0, len(registry))
	for _, t := range registry {
		out = append(out, Declaration{
			Name:        t.name,
			AnyAgent:    t.policy.kind == anyAgent,
			Permissions: slices.Clone(t.policy.permissions),
		})
	}
	return out
}

// statusWriter remembers the status the wrapped handler wrote.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
