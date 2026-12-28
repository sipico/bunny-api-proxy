package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/logging"
	"github.com/sipico/bunny-api-proxy/internal/middleware"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// TokenStore is what Authenticator reads from the storage.
type TokenStore interface {
	// GetTokenByHash returns storage.ErrNotFound if no token has this hash.
	GetTokenByHash(ctx context.Context, keyHash string) (*storage.Token, error)
	GetPermissionsForToken(ctx context.Context, tokenID int64) ([]*storage.Permission, error)
}

// Authenticator handles authentication for API requests.
// Only tokens may use the DNS API. The master key may not, also not before the
// first admin token exists: it then gets the answer of RefuseSetupKey.
type Authenticator struct {
	tokens    TokenStore
	bootstrap *BootstrapService
}

// NewAuthenticator creates a new authentication middleware.
func NewAuthenticator(tokens TokenStore, bootstrap *BootstrapService) *Authenticator {
	return &Authenticator{
		tokens:    tokens,
		bootstrap: bootstrap,
	}
}

// maxScopedBody is the largest request body of a scoped token, which can only
// add and change single records. All data of a record in DNS is at most 64 KB
// (RFC 1035, section 3.2.1), and bunny.net allows much less. The proxy has the
// whole body in memory, so many large ones at the same time would fill it.
const maxScopedBody = 64 << 10

// Authenticate is middleware that validates the API key and sets authentication context.
// It checks in order:
// 1. Master key: always refused, with its own answer in UNCONFIGURED state
// 2. Token from the tokens table (SHA256 hash lookup)
//
// On success, it sets:
// - Token in context
// - Permissions in context (nil for admin tokens)
// - IsAdmin flag
func (m *Authenticator) Authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()

		// Extract API key from AccessKey header
		apiKey := extractAccessKey(r)
		if apiKey == "" {
			LogRefusal(ctx, slog.Default(), r, ReasonMissing, "authentication failed")
			writeJSONError(w, http.StatusUnauthorized, "missing API key")
			return
		}

		// First, check if this is the master key (only during UNCONFIGURED state)
		isMasterKeyValid, err := m.bootstrap.ValidateMasterKey(ctx, apiKey)
		if err != nil {
			internalError(w, r.WithContext(ctx), "failed to check bootstrap state", err)
			return
		}

		if isMasterKeyValid {
			// The first setup is in the admin API: nothing here is part of it.
			RefuseSetupKey(w, r.WithContext(WithMasterKey(ctx, true)), slog.Default())
			return
		}

		// Try token authentication using SHA256 hash
		hash := sha256.Sum256([]byte(apiKey))
		keyHash := hex.EncodeToString(hash[:])

		token, err := m.tokens.GetTokenByHash(ctx, keyHash)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				LogRefusal(ctx, slog.Default(), r, ReasonInvalid, "authentication failed")
				writeJSONError(w, http.StatusUnauthorized, "invalid API key")
				return
			}
			internalError(w, r.WithContext(ctx), "failed to look up the token", err)
			return
		}

		// Set the token in the context first, so that the log names it
		ctx = WithToken(ctx, token)

		// Optional expiry (issue #400): an expired token is rejected
		if token.IsExpired(time.Now()) {
			LogRefusal(ctx, slog.Default(), r, ReasonExpired, "authentication failed", "expired_at", token.ExpiresAt)
			writeJSONError(w, http.StatusUnauthorized, "token expired")
			return
		}

		// Token is valid - set the rest of the context
		ctx = WithMasterKey(ctx, false)
		ctx = WithAdmin(ctx, token.IsAdmin)

		// Load permissions for scoped tokens
		if !token.IsAdmin {
			perms, err := m.tokens.GetPermissionsForToken(ctx, token.ID)
			if err != nil {
				internalError(w, r.WithContext(ctx), "failed to get permissions", err)
				return
			}
			ctx = WithPermissions(ctx, perms)
			r.Body = http.MaxBytesReader(w, r.Body, maxScopedBody)
		}
		ctx = context.WithValue(ctx, recheckKey, &recheck{tokens: m.tokens, token: token})

		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// CheckPermissions is middleware that validates token permissions for proxy requests.
// It must be used after Authenticate middleware.
// Admin tokens bypass permission checks.
// Scoped tokens are validated against their permissions.
func (m *Authenticator) CheckPermissions(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()

		// Admins bypass permission checks
		if IsAdminFromContext(ctx) {
			next.ServeHTTP(w, r)
			return
		}

		// Get permissions from context (set by Authenticate middleware)
		perms := PermissionsFromContext(ctx)
		if perms == nil {
			perms = []*storage.Permission{} // Empty permissions for scoped tokens
		}

		// Parse the request to determine required permissions
		req, err := ParseRequest(r)
		if text, tooLarge := middleware.BodyTooLarge(err); tooLarge {
			writeJSONError(w, http.StatusRequestEntityTooLarge, text)
			return
		}
		if text, late := middleware.OutOfTime(w, err); late {
			writeJSONError(w, http.StatusServiceUnavailable, text)
			return
		}
		if middleware.ClientGone(w, r, slog.Default(), err) {
			return
		}
		if unread, ok := errors.AsType[*bodyReadError](err); ok {
			logging.FromContext(ctx, slog.Default()).Info("could not read the request body",
				"method", r.Method, "path", r.URL.Path, "error", unread.cause)
		}
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}

		// Every action that cannot be granted is for admins, so also a new one
		// until someone adds it to ValidActions.
		if !ValidActions[string(req.Action)] {
			logDenial(r, req)
			writeJSONErrorWithCode(w, http.StatusForbidden, "admin_required", "This endpoint requires an admin token.")
			return
		}

		// Build KeyInfo for permission checking
		token := TokenFromContext(ctx)
		var keyInfo *KeyInfo
		if token != nil {
			keyInfo = &KeyInfo{
				KeyID:       token.ID,
				KeyName:     token.Name,
				Permissions: perms,
			}
		} else {
			// Shouldn't happen if Authenticate ran first, but handle gracefully
			keyInfo = &KeyInfo{
				Permissions: perms,
			}
		}

		// Check permissions
		if err := CheckPermission(keyInfo, req); err != nil {
			logDenial(r, req)
			writeJSONError(w, http.StatusForbidden, "permission denied")
			return
		}

		// Refused, not dropped: a client must not believe that it set them.
		if len(req.AdminOnlyFields) > 0 {
			logDenial(r, req, "fields", strings.Join(req.AdminOnlyFields, ", "))
			WriteAdminOnlyFields(w, req.AdminOnlyFields)
			return
		}

		next.ServeHTTP(w, r.WithContext(withUsedPermission(ctx, keyInfo, req)))
	})
}

// WriteAdminOnlyFields answers a scoped token that sent fields that only an
// admin may set. It names them, but not the value that the record has.
func WriteAdminOnlyFields(w http.ResponseWriter, fields []string) {
	writeJSONErrorWithCode(w, http.StatusBadRequest, "admin_only_field",
		"Only an admin token may set these fields: "+strings.Join(fields, ", ")+". Leave them out.")
}

// GetKeyInfo returns the scope of the request: the permissions of its scoped
// token, which handlers use to filter zones and records.
//
// It returns nil, which means "not restricted", only for an admin. A request
// without a token has an empty scope: no zones and no record types. An admin
// token has no permissions of its own, so a KeyInfo for it would have an empty
// scope and filter everything away (admins saw no zones in GET /dnszone;
// caught by the authorization matrix).
func GetKeyInfo(ctx context.Context) *KeyInfo {
	token := TokenFromContext(ctx)
	if IsAdminFromContext(ctx) || token != nil && token.IsAdmin {
		return nil
	}
	if token == nil {
		return &KeyInfo{}
	}

	perms := PermissionsFromContext(ctx)
	if perms == nil {
		perms = []*storage.Permission{} // a scoped token without permissions sees nothing
	}

	return &KeyInfo{
		KeyID:       token.ID,
		KeyName:     token.Name,
		Permissions: perms,
	}
}

// RefuseSetupKey answers a request with the bunny.net key for something other
// than the first setup. It tells what to do, so it is only for the correct key
// while no admin token exists; after that the key is like any unknown one.
func RefuseSetupKey(w http.ResponseWriter, r *http.Request, logger *slog.Logger) {
	LogRefusal(r.Context(), logger, r, ReasonDenied, "bunny.net key used for something other than the first setup")
	writeJSONErrorWithCode(w, http.StatusForbidden, "no_admin_token_exists",
		"No admin token exists yet. The bunny.net key can only create the first one: "+
			"send POST /admin/api/tokens with a name and is_admin set to true, then use the new token. "+
			"See https://github.com/sipico/bunny-api-proxy#quick-start")
}

// --- Helper functions ---

// internalError logs a failure of the storage and answers 500, or 503 if there
// was no time left, see middleware.OutOfTime.
func internalError(w http.ResponseWriter, r *http.Request, msg string, err error) {
	if middleware.ClientGone(w, r, slog.Default(), err) {
		return
	}
	logging.FromContext(r.Context(), slog.Default()).Error(msg, "error", err)
	if text, late := middleware.OutOfTime(w, err); late {
		writeJSONError(w, http.StatusServiceUnavailable, text)
		return
	}
	writeJSONError(w, http.StatusInternalServerError, "internal error")
}

// extractAccessKey gets API key from "AccessKey" header.
func extractAccessKey(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get("AccessKey"))
}

// writeJSONError writes a JSON error response with just an error message.
func writeJSONError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message}) //nolint:errcheck // the client is gone
}

// writeJSONErrorWithCode writes a JSON error response with code and message.
func writeJSONErrorWithCode(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	resp := map[string]string{
		"error":   code,
		"message": message,
	}
	_ = json.NewEncoder(w).Encode(resp) //nolint:errcheck // the client is gone
}
