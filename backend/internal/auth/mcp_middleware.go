package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"personal-crm/backend/internal/api"
	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/logger"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"

	"github.com/gin-gonic/gin"
)

// MCPAuthMiddleware authenticates an MCP request by one agent's bearer token
// (spec "Agents, tokens and grants"; MCP-002). On every request it loads the
// token's credential, its agent and the agent's stored grants, and caches
// none of them, so a revocation or a grant change applies to the next
// request. An admitted request carries the mcp.Caller the stored grants give:
// mcp.ValidateGrants' permissions when the set is valid, and none when it is
// not.
//
// It starts the request's mcp.RequestTimeout deadline before it loads the
// credential, and the admitted request carries that deadline.
//
// It refuses with 401 a request that carries X-API-Key or X-Mac-Host-ID
// with any value, an empty one included, so neither the global API key nor a
// Mac host's key authorizes MCP; one without a bearer token mcp.ParseToken
// reads; and one whose key id names no
// credential, whose secret's digest differs from the stored one, or whose
// credential or agent is revoked. Failed authentications are limited per key
// id by the LRU-bounded limiter MacHostAuthMiddleware uses, with its
// defaults: a key id over the limit is answered 429 before its credential is
// loaded or compared.
func MCPAuthMiddleware(calls *repository.MCPRepository) gin.HandlerFunc {
	if calls == nil {
		panic("auth: MCPAuthMiddleware needs the MCP repository")
	}
	limiter := newMacHostAuthLimiter(DefaultMacHostAuthLimiterConfig())
	return func(c *gin.Context) {
		// The request's deadline starts here, so a wait to load the
		// credential counts against it. mcp.NewHandler's own deadline starts
		// later, so the request keeps this one.
		ctx, cancel := context.WithTimeout(c.Request.Context(), mcp.RequestTimeout)
		defer cancel()

		// Presence alone refuses: GetHeader reads only the first value and
		// treats an empty one as absence.
		if len(c.Request.Header.Values("X-API-Key")) > 0 || len(c.Request.Header.Values("X-Mac-Host-ID")) > 0 {
			abortAuth(c, http.StatusUnauthorized, api.ErrCodeAmbiguousAuth, "MCP authenticates by an agent's bearer token alone: send no X-API-Key or X-Mac-Host-ID")
			return
		}
		token, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
		if !ok {
			abortAuth(c, http.StatusUnauthorized, api.ErrCodeMissingBearer, "Authorization: Bearer <token> required")
			return
		}
		keyID, digest, ok := mcp.ParseToken(strings.TrimSpace(token))
		if !ok {
			abortAuth(c, http.StatusUnauthorized, api.ErrCodeInvalidKey, "invalid token")
			return
		}

		reservation := limiter.reserve(keyID)
		if !reservation.Allowed() {
			abortAuth(c, http.StatusTooManyRequests, api.ErrCodeRateLimited, "too many failed authentications for this token")
			return
		}
		stored, err := calls.GetCredentialForAuth(ctx, keyID)
		if errors.Is(err, db.ErrNotFound) {
			reservation.Commit()
			abortAuth(c, http.StatusUnauthorized, api.ErrCodeInvalidKey, "invalid token")
			return
		}
		if err != nil {
			// A failure on the server is not the caller's failed authentication.
			reservation.Refund()
			logger.Error().Err(err).Str("key_id", keyID.String()).Msg("mcp: load credential")
			abortAuth(c, http.StatusInternalServerError, api.ErrCodeAuthError, "internal auth error")
			return
		}
		if subtle.ConstantTimeCompare(digest[:], stored.SecretSHA256[:]) != 1 ||
			stored.Credential.RevokedAt != nil || stored.Agent.RevokedAt != nil {
			reservation.Commit()
			abortAuth(c, http.StatusUnauthorized, api.ErrCodeInvalidKey, "invalid token")
			return
		}
		reservation.Refund()

		agentID := stored.Agent.ID.String()
		check := mcp.ValidateGrants(stored.Agent.Grants)
		if len(check.Unknown) > 0 {
			logger.Warn().Str("agent_id", agentID).Strs("unknown", check.Unknown).
				Msg("mcp: the agent's stored grants hold strings outside the permission set; they are ignored")
		}
		permissions := check.Permissions
		if len(check.Problems) > 0 {
			logger.Warn().Str("agent_id", agentID).Strs("problems", check.Problems).
				Msg("mcp: the agent's stored grant set is invalid; it holds no permission")
			permissions = nil
		}
		c.Request = c.Request.WithContext(mcp.WithCaller(ctx, mcp.Caller{
			AgentID:      stored.Agent.ID,
			CredentialID: stored.Credential.ID,
			Permissions:  permissions,
		}))
		c.Next()
	}
}
