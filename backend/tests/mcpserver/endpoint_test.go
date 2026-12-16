//go:build integration_testdb

package mcpserver

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/synthetic"
	"personal-crm/backend/tests/zonetest"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// padded is callRequest followed by JSON whitespace up to size bytes.
func padded(size int) string {
	return callRequest + strings.Repeat(" ", size-len(callRequest))
}

// TestEndpointBounds observes, through POST /mcp, that the SDK's localhost
// and cross-origin protections are on, that a body over 1 MiB is refused,
// and what the server's instructions tell an agent.
func TestEndpointBounds(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	t.Run("a cross-origin request", func(t *testing.T) {
		// spec: MCP-038.protections-on
		t.Parallel()
		a := f.agent(t, "crm:read")
		for _, header := range []http.Header{
			{"Sec-Fetch-Site": {"cross-site"}},
			{"Origin": {"http://other.example"}},
		} {
			header.Set("Authorization", "Bearer "+a.token)
			assert.Equal(t, http.StatusForbidden, f.status(t, callRequest, header), header)
		}
		assert.Empty(t, f.calls(t, a), "no MCP method ran")
	})

	t.Run("a request to the loopback address naming another host", func(t *testing.T) {
		// spec: MCP-038.protections-on
		t.Parallel()
		a := f.agent(t, "crm:read")
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.url, strings.NewReader(callRequest))
		require.NoError(t, err)
		req.Host = "other.example"
		req.Header = withBearer(a.token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		assert.Empty(t, f.calls(t, a), "no MCP method ran")
	})

	t.Run("a body of 1 MiB and a body over it", func(t *testing.T) {
		// spec: MCP-038.body-and-deadline
		t.Parallel()
		a := f.agent(t, "crm:read")
		assert.Equal(t, http.StatusOK, f.status(t, padded(1<<20), withBearer(a.token)))
		require.Len(t, f.calls(t, a), 1)

		assert.Equal(t, http.StatusRequestEntityTooLarge, f.status(t, padded(1<<20+1), withBearer(a.token)))
		assert.Len(t, f.calls(t, a), 1, "the refused body ran no MCP method")
	})

	t.Run("the server's instructions", func(t *testing.T) {
		// spec: MCP-038.instructions
		t.Parallel()
		instructions := f.session(t, f.agent(t).token).InitializeResult().Instructions
		assert.Less(t, utf8.RuneCountInString(instructions), 1000)
		// Each subject the instructions explain is a sentence that names it
		// with what it says of it: what the CRM holds, the job intent names,
		// and when send_feedback is the tool.
		sentences := strings.Split(strings.ToLower(instructions), ". ")
		explains := func(name string, about ...string) bool {
			return slices.ContainsFunc(sentences, func(s string) bool {
				return strings.Contains(s, name) && slices.ContainsFunc(about, func(a string) bool { return strings.Contains(s, a) })
			})
		}
		assert.True(t, explains("crm", "people", "contacts"), "what the CRM holds: %s", instructions)
		assert.True(t, explains("intent", "job", "task"), "the job intent names: %s", instructions)
		assert.True(t, explains("send_feedback", "fit", "no tool", "unexpected", "expected"), "when to call send_feedback: %s", instructions)
		assert.True(t, explains("timezone", "today"), "the CRM's timezone and today in it: %s", instructions)
	})
}

// TestInstructionsDay observes the server's instructions naming the time
// zone the server reads days in and the day it is there, behind UTC and
// ahead of it, so that in every hour at least one zone's day differs from
// UTC's. Each zone's session runs in a child process whose time zone
// zonetest.InZone sets.
func TestInstructionsDay(t *testing.T) {
	t.Parallel()
	for _, zone := range []string{"Pacific/Pago_Pago", "Pacific/Kiritimati"} {
		t.Run("in "+zone, func(t *testing.T) {
			// spec: MCP-038.instructions
			t.Parallel()
			zonetest.InZone(t, "TestInstructionsDayInZone", zone)
		})
	}
}

// TestInstructionsDayInZone is TestInstructionsDay's session in the time
// zone TZ gave the process. It runs only as that test's child process.
func TestInstructionsDayInZone(t *testing.T) {
	zone := zonetest.Zone(t)
	t.Parallel()
	f := newFixture(t)
	before := accelerated.GetCurrentTime().In(zone)
	instructions := f.session(t, f.agent(t).token).InitializeResult().Instructions
	after := accelerated.GetCurrentTime().In(zone)

	assert.Contains(t, instructions, zone.String()+" (UTC"+before.Format("-07:00")+")")
	// The day may turn between the two readings of the clock.
	assert.True(t, strings.Contains(instructions, before.Format(time.DateOnly)) || strings.Contains(instructions, after.Format(time.DateOnly)),
		"today in %s, %s: %s", zone, before.Format(time.DateOnly), instructions)
}

// tracedQuery is one sqlc query a traced pool ran: its name, when it began,
// before any wait, and the deadline its context carried. A request's first
// query is its credential lookup, since a request is authenticated first.
type tracedQuery struct {
	name        string
	start       time.Time
	deadline    time.Time
	hasDeadline bool
}

// queryRecorder records the sqlc queries of a pool while recording is on,
// and holds the first one for authWait before it runs, as a full pool would.
type queryRecorder struct {
	authWait  time.Duration
	recording atomic.Bool
	mu        sync.Mutex
	queries   []tracedQuery
}

func (r *queryRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	name, ok := strings.CutPrefix(data.SQL, "-- name: ")
	if !ok || !r.recording.Load() {
		return ctx
	}
	name, _, _ = strings.Cut(name, " ")
	start := time.Now() //nolint:forbidigo // the request deadline is wall-clock time
	r.mu.Lock()
	first := len(r.queries) == 0
	r.mu.Unlock()
	if first {
		time.Sleep(r.authWait)
	}
	deadline, has := ctx.Deadline()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queries = append(r.queries, tracedQuery{name: name, start: start, deadline: deadline, hasDeadline: has})
	return ctx
}

func (r *queryRecorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (r *queryRecorder) recorded() []tracedQuery {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.queries)
}

// tracedDatabase is a pool on h's database clone whose queries rec traces.
func tracedDatabase(t *testing.T, h *synthetic.Harness, rec *queryRecorder) *db.Database {
	t.Helper()
	cfg := h.Database().Pool.Config()
	cfg.ConnConfig.Tracer = rec
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return &db.Database{Pool: pool, Queries: db.New(pool)}
}

// TestRequestDeadline observes, through POST /mcp, that a request's
// 30-second deadline starts before its credential is looked up, so a wait
// for the lookup counts against it: the lookup and every query the call
// makes after it run within one deadline, at most 30 seconds after the
// lookup began. The call's work runs under the deadline less
// mcp.RecordReserve, so its call row is written in the time that remains.
func TestRequestDeadline(t *testing.T) {
	// spec: MCP-038.body-and-deadline
	t.Parallel()
	h := newHarness(t)
	rec := &queryRecorder{authWait: time.Second}
	f := mountOn(t, h, tracedDatabase(t, h, rec))
	a := f.agent(t)

	rec.recording.Store(true)
	sent := time.Now() //nolint:forbidigo // the request deadline is wall-clock time
	require.Equal(t, http.StatusOK, f.status(t, callRequest, withBearer(a.token)))
	rec.recording.Store(false)

	queries := rec.recorded()
	require.Greater(t, len(queries), 1, "the credential lookup and the call's queries")
	lookup := queries[0]
	require.True(t, lookup.hasDeadline, "the credential lookup runs under the request's deadline")
	const deadline = 30 * time.Second // MCP-038.body-and-deadline
	assert.False(t, lookup.deadline.Before(sent.Add(deadline)), "the deadline is at least 30 seconds")
	assert.False(t, lookup.deadline.After(lookup.start.Add(deadline)), "the deadline is at most 30 seconds and started before the lookup's wait")
	work := lookup.deadline.Add(-mcp.RecordReserve)
	for _, q := range queries[1:] {
		require.True(t, q.hasDeadline, q.name)
		assert.True(t, q.deadline.Equal(lookup.deadline) || q.deadline.Equal(work),
			"%s runs under the deadline the lookup ran under, or under the call's work deadline RecordReserve before it", q.name)
	}
}
