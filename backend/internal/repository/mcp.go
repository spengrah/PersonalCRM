package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"personal-crm/backend/internal/accelerated"
	"personal-crm/backend/internal/db"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// MCPRepository is the one path to the MCP server's tables: mcp_agent,
// mcp_credential, mcp_call and mcp_change. Call and change rows are
// insert-only; nothing here updates or deletes them.
type MCPRepository struct {
	database *db.Database
}

// NewMCPRepository returns the repository over database.
func NewMCPRepository(database *db.Database) *MCPRepository {
	return &MCPRepository{database: database}
}

// MCPAgent is an agent and its stored grants. Grants may hold strings outside
// the closed permission set; the server ignores them.
type MCPAgent struct {
	ID        uuid.UUID
	Name      string
	Grants    []string
	CreatedAt time.Time
	RevokedAt *time.Time
}

// MCPCredential is one token of an agent. ID is the token's key id. The
// secret's digest is left out: only GetCredentialForAuth returns it.
type MCPCredential struct {
	ID        uuid.UUID
	AgentID   uuid.UUID
	CreatedAt time.Time
	RevokedAt *time.Time
}

// MCPAgentListing is an agent with every credential it was issued, oldest
// first.
type MCPAgentListing struct {
	Agent       MCPAgent
	Credentials []MCPCredential
}

// MCPCredentialAuth is what authenticating a token needs: the credential, the
// SHA-256 digest of its secret, and its agent.
type MCPCredentialAuth struct {
	Credential   MCPCredential
	SecretSHA256 [32]byte
	Agent        MCPAgent
}

// MCPCall is one call row. The caller sets ID. The database stamps
// CreatedAt and RecordsCreations when the row is inserted, so an insert
// ignores those fields. Reverts names the call a revert_call call reversed.
// RecordsCreations is false only on a row written before the change rows
// recorded the rows a call created.
type MCPCall struct {
	ID, AgentID, CredentialID       uuid.UUID
	Tool                            string
	Intent                          *string
	Arguments                       json.RawMessage
	RequestID                       *string
	ArgumentsSHA256                 []byte
	Outcome                         string
	ErrorCode                       *string
	ReplayOf, ParentCallID, Reverts *uuid.UUID
	Result                          json.RawMessage
	DurationMS                      int32
	CreatedAt                       time.Time
	RecordsCreations                bool
}

// MCPChange is one value a call overwrote. Previous and Current are JSON; an
// absent value is the JSON null, never a nil slice.
type MCPChange struct {
	CallID   uuid.UUID
	Entity   string
	EntityID uuid.UUID
	Field    string
	Previous json.RawMessage
	Current  json.RawMessage
}

// MCPCallFilter selects top-level calls for ListCalls. A nil field matches
// every call. Feedback true selects send_feedback calls, and false excludes
// them. After continues a page after the cursor's call.
type MCPCallFilter struct {
	AgentID  *uuid.UUID
	Tool     *string
	Outcome  *string
	Feedback *bool
	Limit    int32
	After    *Keyset
}

// Keyset is a keyset page's position: the (created_at, id) of the previous
// page's last row, after which the next page starts. Every MCP list tool that
// pages by keyset encodes it as its cursor with mcp.KeysetCursor.
type Keyset struct {
	CreatedAt time.Time
	ID        uuid.UUID
}

// keysetArgs is a keyset position as a query's nullable after parameters.
func keysetArgs(after *Keyset) (*time.Time, *uuid.UUID) {
	if after == nil {
		return nil, nil
	}
	return &after.CreatedAt, &after.ID
}

// MCPCallDetail is a call with its change rows and, for a batch, its child
// calls in the order the batch ran them.
type MCPCallDetail struct {
	Call     MCPCall
	Changes  []MCPChange
	Children []MCPCallDetail
}

// CreateAgent inserts an agent and its first credential in one transaction.
// A name another agent holds returns db.ErrDuplicate.
func (r *MCPRepository) CreateAgent(ctx context.Context, name string, grants []string, keyID uuid.UUID, secretSHA256 [32]byte) (MCPAgent, error) {
	var agent MCPAgent
	err := pgx.BeginFunc(ctx, r.database.Pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		row, err := q.InsertMCPAgent(ctx, db.InsertMCPAgentParams{Name: name, Grants: grants})
		if errors.Is(err, pgx.ErrNoRows) {
			return db.ErrDuplicate
		}
		if err != nil {
			return fmt.Errorf("insert mcp agent: %w", err)
		}
		agent = convertMCPAgent(row)
		if _, err := q.InsertMCPCredential(ctx, db.InsertMCPCredentialParams{
			ID: keyID, AgentID: agent.ID, SecretSha256: secretSHA256[:],
		}); err != nil {
			return fmt.Errorf("insert mcp credential: %w", err)
		}
		return nil
	})
	if err != nil {
		return MCPAgent{}, err
	}
	return agent, nil
}

// RotateCredential revokes the agent's credentials and adds a credential to
// the agent, in one transaction. The revocation comes first because the
// schema admits at most one unrevoked credential per agent; a rotation that
// overlaps another rotation of the same agent fails on that index.
func (r *MCPRepository) RotateCredential(ctx context.Context, agentID uuid.UUID, keyID uuid.UUID, secretSHA256 [32]byte) error {
	return pgx.BeginFunc(ctx, r.database.Pool, func(tx pgx.Tx) error {
		q := db.New(tx)
		now := accelerated.GetCurrentTime()
		if err := q.RevokeMCPAgentCredentials(ctx, db.RevokeMCPAgentCredentialsParams{
			RevokedAt: &now, AgentID: agentID,
		}); err != nil {
			return fmt.Errorf("revoke mcp credentials: %w", err)
		}
		_, err := q.InsertMCPCredential(ctx, db.InsertMCPCredentialParams{
			ID: keyID, AgentID: agentID, SecretSha256: secretSHA256[:],
		})
		return notFoundOnNoRows(err)
	})
}

// RevokeAgent revokes the agent. Revoking a revoked agent keeps its first
// revocation time.
func (r *MCPRepository) RevokeAgent(ctx context.Context, agentID uuid.UUID) error {
	now := accelerated.GetCurrentTime()
	_, err := r.database.Queries.RevokeMCPAgent(ctx, db.RevokeMCPAgentParams{RevokedAt: &now, ID: agentID})
	return notFoundOnNoRows(err)
}

// SetGrants replaces the agent's stored grants.
func (r *MCPRepository) SetGrants(ctx context.Context, agentID uuid.UUID, grants []string) error {
	_, err := r.database.Queries.SetMCPAgentGrants(ctx, db.SetMCPAgentGrantsParams{Grants: grants, ID: agentID})
	return notFoundOnNoRows(err)
}

// GetAgentByName returns the agent with the name.
func (r *MCPRepository) GetAgentByName(ctx context.Context, name string) (MCPAgent, error) {
	row, err := r.database.Queries.GetMCPAgentByName(ctx, name)
	if err != nil {
		return MCPAgent{}, notFoundOnNoRows(err)
	}
	return convertMCPAgent(row), nil
}

// ListAgents returns every agent, revoked ones included, by name, each with
// its credentials.
func (r *MCPRepository) ListAgents(ctx context.Context) ([]MCPAgentListing, error) {
	agents, err := r.database.Queries.ListMCPAgents(ctx)
	if err != nil {
		return nil, fmt.Errorf("list mcp agents: %w", err)
	}
	creds, err := r.database.Queries.ListMCPCredentials(ctx)
	if err != nil {
		return nil, fmt.Errorf("list mcp credentials: %w", err)
	}
	byAgent := make(map[uuid.UUID][]MCPCredential, len(agents))
	for _, c := range creds {
		byAgent[c.AgentID] = append(byAgent[c.AgentID], MCPCredential{
			ID: c.ID, AgentID: c.AgentID, CreatedAt: c.CreatedAt, RevokedAt: c.RevokedAt,
		})
	}
	out := make([]MCPAgentListing, 0, len(agents))
	for _, a := range agents {
		out = append(out, MCPAgentListing{Agent: convertMCPAgent(a), Credentials: byAgent[a.ID]})
	}
	return out, nil
}

// GetCredentialForAuth returns the credential with the key id, its secret's
// digest and its agent, revoked or not. It is the only operation that returns
// a digest.
func (r *MCPRepository) GetCredentialForAuth(ctx context.Context, keyID uuid.UUID) (MCPCredentialAuth, error) {
	row, err := r.database.Queries.GetMCPCredentialForAuth(ctx, keyID)
	if err != nil {
		return MCPCredentialAuth{}, notFoundOnNoRows(err)
	}
	c := row.McpCredential
	// The column's check constraint holds the digest to 32 bytes.
	var digest [32]byte
	copy(digest[:], c.SecretSha256)
	return MCPCredentialAuth{
		Credential:   MCPCredential{ID: c.ID, AgentID: c.AgentID, CreatedAt: c.CreatedAt, RevokedAt: c.RevokedAt},
		SecretSHA256: digest,
		Agent:        convertMCPAgent(&row.McpAgent),
	}, nil
}

// LockRequestTx takes the transaction-scoped advisory lock keyed
// mcp_request:<agent id>:<request id>, waiting while another transaction holds
// it. The lock is released when tx ends.
func (r *MCPRepository) LockRequestTx(ctx context.Context, tx pgx.Tx, agentID uuid.UUID, requestID string) error {
	return db.New(tx).AcquireMCPRequestLock(ctx, db.AcquireMCPRequestLockParams{AgentID: agentID, RequestID: requestID})
}

// LockResearchTx takes the transaction-scoped advisory lock keyed
// mcp_research, waiting while another transaction holds it. The lock is
// released when tx ends.
func (r *MCPRepository) LockResearchTx(ctx context.Context, tx pgx.Tx) error {
	return db.New(tx).AcquireMCPResearchLock(ctx)
}

// FindOKCallTx returns the top-level ok call that owns the agent's request id,
// or nil when none does.
func (r *MCPRepository) FindOKCallTx(ctx context.Context, tx pgx.Tx, agentID uuid.UUID, requestID string) (*MCPCall, error) {
	row, err := db.New(tx).FindMCPOKCall(ctx, db.FindMCPOKCallParams{AgentID: agentID, RequestID: requestID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	call := convertMCPCall(row)
	return &call, nil
}

// ListRequestCallsTx returns every top-level row of the agent's request id,
// whatever its outcome, oldest first.
func (r *MCPRepository) ListRequestCallsTx(ctx context.Context, tx pgx.Tx, agentID uuid.UUID, requestID string) ([]MCPCall, error) {
	rows, err := db.New(tx).ListMCPTopLevelCallsByRequest(ctx, db.ListMCPTopLevelCallsByRequestParams{AgentID: agentID, RequestID: requestID})
	if err != nil {
		return nil, fmt.Errorf("list calls of request id: %w", err)
	}
	out := make([]MCPCall, len(rows))
	for i, row := range rows {
		out[i] = convertMCPCall(row)
	}
	return out, nil
}

// FindRevertOfTx returns the revert_call call that reversed the call, or nil
// when none did.
func (r *MCPRepository) FindRevertOfTx(ctx context.Context, tx pgx.Tx, callID uuid.UUID) (*MCPCall, error) {
	row, err := db.New(tx).FindMCPRevertOf(ctx, callID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	call := convertMCPCall(row)
	return &call, nil
}

// GetCallTx returns the call with its change rows and child calls, whole,
// read in tx.
func (r *MCPRepository) GetCallTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (MCPCallDetail, error) {
	q := db.New(tx)
	row, err := q.GetMCPCall(ctx, id)
	if err != nil {
		return MCPCallDetail{}, notFoundOnNoRows(err)
	}
	details, err := callDetails(ctx, q, []MCPCall{convertMCPCall(row)})
	if err != nil {
		return MCPCallDetail{}, err
	}
	return details[0], nil
}

// InsertCallTx inserts the call row in tx.
func (r *MCPRepository) InsertCallTx(ctx context.Context, tx pgx.Tx, call MCPCall) error {
	return insertMCPCall(ctx, db.New(tx), call)
}

// InsertChangesTx inserts the change rows in tx, in order.
func (r *MCPRepository) InsertChangesTx(ctx context.Context, tx pgx.Tx, changes []MCPChange) error {
	q := db.New(tx)
	for _, c := range changes {
		if err := q.InsertMCPChange(ctx, db.InsertMCPChangeParams{
			CallID: c.CallID, Entity: c.Entity, EntityID: c.EntityID, Field: c.Field,
			Previous: c.Previous, Current: c.Current,
		}); err != nil {
			return err
		}
	}
	return nil
}

// InsertCall inserts the call row in its own statement.
func (r *MCPRepository) InsertCall(ctx context.Context, call MCPCall) error {
	return insertMCPCall(ctx, r.database.Queries, call)
}

func insertMCPCall(ctx context.Context, q *db.Queries, c MCPCall) error {
	return q.InsertMCPCall(ctx, db.InsertMCPCallParams{
		ID: c.ID, AgentID: c.AgentID, CredentialID: c.CredentialID, Tool: c.Tool,
		Intent: c.Intent, Arguments: c.Arguments, RequestID: c.RequestID,
		ArgumentsSha256: c.ArgumentsSHA256, Outcome: c.Outcome, ErrorCode: c.ErrorCode,
		ReplayOf: c.ReplayOf, ParentCallID: c.ParentCallID, Result: c.Result,
		DurationMs: c.DurationMS, Reverts: c.Reverts,
	})
}

// ListCalls returns top-level calls matching f, newest first, at most f.Limit
// of them, after f.After when it is set.
func (r *MCPRepository) ListCalls(ctx context.Context, f MCPCallFilter) ([]MCPCall, error) {
	p := db.ListMCPCallsParams{
		AgentID: f.AgentID, Tool: f.Tool, Outcome: f.Outcome, Feedback: f.Feedback,
		RowLimit: f.Limit,
	}
	p.AfterCreatedAt, p.AfterID = keysetArgs(f.After)
	rows, err := r.database.Queries.ListMCPCalls(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("list mcp calls: %w", err)
	}
	out := make([]MCPCall, 0, len(rows))
	for _, row := range rows {
		out = append(out, convertMCPCall(row))
	}
	return out, nil
}

// GetCall returns the call with its change rows and child calls, whole.
func (r *MCPRepository) GetCall(ctx context.Context, id uuid.UUID) (MCPCallDetail, error) {
	row, err := r.database.Queries.GetMCPCall(ctx, id)
	if err != nil {
		return MCPCallDetail{}, notFoundOnNoRows(err)
	}
	details, err := callDetails(ctx, r.database.Queries, []MCPCall{convertMCPCall(row)})
	if err != nil {
		return MCPCallDetail{}, err
	}
	return details[0], nil
}

// callDetails attaches to each call its change rows and its children's
// details, two queries per level of children.
func callDetails(ctx context.Context, q *db.Queries, calls []MCPCall) ([]MCPCallDetail, error) {
	ids := make([]uuid.UUID, len(calls))
	for i, c := range calls {
		ids[i] = c.ID
	}
	changeRows, err := q.ListMCPChanges(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("list mcp changes: %w", err)
	}
	changes := make(map[uuid.UUID][]MCPChange, len(calls))
	for _, c := range changeRows {
		changes[c.CallID] = append(changes[c.CallID], MCPChange{
			CallID: c.CallID, Entity: c.Entity, EntityID: c.EntityID, Field: c.Field,
			Previous: c.Previous, Current: c.Current,
		})
	}
	childRows, err := q.ListMCPCallChildren(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("list mcp call children: %w", err)
	}
	children := make(map[uuid.UUID][]MCPCallDetail, len(calls))
	if len(childRows) > 0 {
		childCalls := make([]MCPCall, len(childRows))
		for i, c := range childRows {
			childCalls[i] = convertMCPCall(c)
		}
		childDetails, err := callDetails(ctx, q, childCalls)
		if err != nil {
			return nil, err
		}
		for _, d := range childDetails {
			parent := *d.Call.ParentCallID
			children[parent] = append(children[parent], d)
		}
	}
	out := make([]MCPCallDetail, len(calls))
	for i, c := range calls {
		out[i] = MCPCallDetail{Call: c, Changes: changes[c.ID], Children: children[c.ID]}
	}
	return out, nil
}

func convertMCPAgent(a *db.McpAgent) MCPAgent {
	return MCPAgent{ID: a.ID, Name: a.Name, Grants: a.Grants, CreatedAt: a.CreatedAt, RevokedAt: a.RevokedAt}
}

func convertMCPCall(c *db.McpCall) MCPCall {
	return MCPCall{
		ID: c.ID, AgentID: c.AgentID, CredentialID: c.CredentialID, Tool: c.Tool,
		Intent: c.Intent, Arguments: c.Arguments, RequestID: c.RequestID,
		ArgumentsSHA256: c.ArgumentsSha256, Outcome: c.Outcome, ErrorCode: c.ErrorCode,
		ReplayOf: c.ReplayOf, ParentCallID: c.ParentCallID, Reverts: c.Reverts, Result: c.Result,
		DurationMS: c.DurationMs, CreatedAt: c.CreatedAt, RecordsCreations: c.RecordsCreations,
	}
}

// notFoundOnNoRows maps pgx.ErrNoRows to db.ErrNotFound.
func notFoundOnNoRows(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return db.ErrNotFound
	}
	return err
}
