package admin

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/middleware"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// setupRoutes are the only requests that the master key may make, and only
// while no admin token exists: to create that token, and to see that the key is
// the right one. Every other route refuses it, also one that is added later.
var setupRoutes = map[string]bool{
	"POST /tokens": true,
	"GET /whoami":  true,
}

// isSetupRequest looks at the path that the router matches against its routes
// (the rest of it, below /api), so that both always see the same request.
func isSetupRequest(r *http.Request) bool {
	routeCtx := chi.RouteContext(r.Context())
	return routeCtx != nil && setupRoutes[r.Method+" "+routeCtx.RoutePath]
}

// TokenAuthMiddleware validates AccessKey tokens for admin API
// It accepts:
// - AccessKey header: validated against stored admin tokens or master API key
//
// It belongs in the router of the API itself, see isSetupRequest.
func (h *Handler) TokenAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()

		token := strings.TrimSpace(r.Header.Get("AccessKey"))
		if token == "" {
			auth.LogRefusal(ctx, h.logger, r, auth.ReasonMissing, "missing admin token")
			WriteError(w, http.StatusUnauthorized, ErrCodeInvalidCredentials, "missing API key")
			return
		}

		// SECURITY: Every request performs the same work (master key check,
		// bootstrap state lookup and token lookup), and a locked master key
		// gets exactly the same response as an unknown key. Otherwise the
		// master key could be identified by response time or by a distinct
		// error (CWE-208, issue #391).
		isMasterKey := false
		canUseMasterKey := false
		if h.bootstrap != nil {
			isMasterKey = h.bootstrap.IsMasterKey(token)
			var err error
			canUseMasterKey, err = h.bootstrap.CanUseMasterKey(ctx)
			if err != nil {
				h.authError(w, r, "failed to check bootstrap state", err)
				return
			}
		}

		// Check against unified tokens (Issue 147)
		unifiedToken, err := h.validateUnifiedToken(ctx, token)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			// Before anything depends on the master key: the answer must not
			// tell it from an unknown key (see above).
			h.authError(w, r, "failed to look up the token", err)
			return
		}

		// Master key is allowed only during bootstrap (UNCONFIGURED state),
		// and only for the bootstrap itself
		if isMasterKey && canUseMasterKey {
			ctx = auth.WithMasterKey(ctx, true)
			if !isSetupRequest(r) {
				auth.RefuseSetupKey(w, r.WithContext(ctx), h.logger)
				return
			}
			ctx = auth.WithAdmin(ctx, true)
			h.log(ctx).Debug("admin API request via master key")
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		if isMasterKey {
			h.refuseMasterKey(w, r)
			return
		}

		if unifiedToken != nil && unifiedToken.IsExpired(time.Now()) {
			// Optional expiry (issue #400)
			ctx = auth.WithToken(ctx, unifiedToken) // so that the log names it
			auth.LogRefusal(ctx, h.logger, r, auth.ReasonExpired, "expired token used", "expired_at", unifiedToken.ExpiresAt)
			WriteError(w, http.StatusUnauthorized, ErrCodeInvalidCredentials, "Token expired")
			return
		}

		if unifiedToken != nil {
			// Add token and admin status to context
			ctx = auth.WithToken(ctx, unifiedToken)
			ctx = auth.WithAdmin(ctx, unifiedToken.IsAdmin)
			h.log(ctx).Debug("admin API request via unified token", "is_admin", unifiedToken.IsAdmin)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		// No valid token found
		auth.LogRefusal(ctx, h.logger, r, auth.ReasonInvalid, "invalid admin token attempt")
		WriteError(w, http.StatusUnauthorized, ErrCodeInvalidCredentials, "Invalid token")
	})
}

// authError logs a failure of the storage and answers 500, or 503 if there was no
// time left, see middleware.OutOfTime.
func (h *Handler) authError(w http.ResponseWriter, r *http.Request, msg string, err error) {
	if middleware.ClientGone(w, r, h.logger, err) {
		return
	}
	h.log(r.Context()).Error(msg, "error", err)
	if text, late := middleware.OutOfTime(w, err); late {
		WriteError(w, http.StatusServiceUnavailable, ErrCodeTimeout, text)
		return
	}
	WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, "Internal error")
}

// refuseMasterKey answers a request with the locked master key. The hint goes
// to the server log only: the client gets the same 401 as any invalid token.
func (h *Handler) refuseMasterKey(w http.ResponseWriter, r *http.Request) {
	auth.LogRefusal(r.Context(), h.logger, r, auth.ReasonInvalid,
		"master API key used after bootstrap; it is locked, use an admin token instead")
	WriteError(w, http.StatusUnauthorized, ErrCodeInvalidCredentials, "Invalid token")
}

// validateUnifiedToken validates a token against the unified token system.
// Returns the token if valid, or nil if not found.
func (h *Handler) validateUnifiedToken(ctx context.Context, token string) (*storage.Token, error) {
	keyHash := auth.HashToken(token)
	return h.storage.GetTokenByHash(ctx, keyHash)
}
