// Package mcp serves the CRM's MCP server: the closed permission set and the
// grant rules, the agent token format, the tool registry and its access
// policies, and one tool call's path from tool lookup to its one recorded
// outcome.
package mcp

import (
	"context"
	"slices"

	"github.com/google/uuid"
)

// Permission is one entry of the closed permission set (spec "Permissions").
type Permission string

const (
	PermissionCRMRead        Permission = "crm:read"
	PermissionCRMWrite       Permission = "crm:write"
	PermissionResearchSubmit Permission = "research:submit"
	PermissionMessagesRead   Permission = "messages:read"
	PermissionCallsRead      Permission = "calls:read"
)

// permissions is the closed set, in the order the spec's table lists it.
var permissions = []Permission{
	PermissionCRMRead,
	PermissionCRMWrite,
	PermissionResearchSubmit,
	PermissionMessagesRead,
	PermissionCallsRead,
}

// GrantCheck is what ValidateGrants finds in a stored grant set. Permissions
// holds the stored strings inside the closed set and Unknown the others. A
// stored set is valid exactly when Problems is empty.
type GrantCheck struct {
	Permissions []Permission
	Unknown     []string
	Problems    []string
}

// ValidateGrants checks a stored grant set against the spec's "Valid grant
// sets": crm:write and messages:read each need crm:read, and research:submit
// admits no other permission. A string outside the closed set is reported in
// Unknown and breaks no rule. Every broken rule gives one entry in Problems.
func ValidateGrants(stored []string) GrantCheck {
	var check GrantCheck
	for _, s := range stored {
		p := Permission(s)
		switch {
		case !slices.Contains(permissions, p):
			check.Unknown = append(check.Unknown, s)
		case !slices.Contains(check.Permissions, p):
			check.Permissions = append(check.Permissions, p)
		}
	}
	has := func(p Permission) bool { return slices.Contains(check.Permissions, p) }
	if has(PermissionCRMWrite) && !has(PermissionCRMRead) {
		check.Problems = append(check.Problems, "crm:write requires crm:read")
	}
	if has(PermissionMessagesRead) && !has(PermissionCRMRead) {
		check.Problems = append(check.Problems, "messages:read requires crm:read")
	}
	if has(PermissionResearchSubmit) && len(check.Permissions) > 1 {
		check.Problems = append(check.Problems, "research:submit admits no other permission")
	}
	return check
}

// Caller is the authenticated agent a request acts for. Permissions is the
// effective set: GrantCheck.Permissions when the stored set is valid,
// otherwise none.
type Caller struct {
	AgentID      uuid.UUID
	CredentialID uuid.UUID
	Permissions  []Permission
}

type callerKey struct{}

// WithCaller returns ctx carrying c.
func WithCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// CallerFrom returns the Caller ctx carries.
func CallerFrom(ctx context.Context) (Caller, bool) {
	c, ok := ctx.Value(callerKey{}).(Caller)
	return c, ok
}
