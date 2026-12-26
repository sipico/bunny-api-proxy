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
// It supports both master key authentication (during bootstrap) and token authentication.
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

// Authenticate is middleware that validates the API key and sets authentication context.
// It checks in order:
// 1. Master key (only valid during UNCONFIGURED state)
// 2. Token from the tokens table (SHA256 hash lookup)
//
// On success, it sets:
// - Token in context (nil for master key)
// - Permissions in context (nil for master key or admin tokens)
// - IsMasterKey flag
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
			// Master key authenticated - set context and continue
			ctx = WithMasterKey(ctx, true)
			ctx = WithAdmin(ctx, true)
			// No token or permissions for master key
			next.ServeHTTP(w, r.WithContext(ctx))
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
		}

		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// CheckPermissions is middleware that validates token permissions for proxy requests.
// It must be used after Authenticate middleware.
// Admin tokens and master key bypass permission checks.
// Scoped tokens are validated against their permissions.
func (m *Authenticator) CheckPermissions(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()

		// Admin and master key bypass permission checks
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
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}

		if req.Action == ActionUpdateZone || req.Action == ActionCreateZone || req.Action == ActionDeleteZone || req.Action == ActionCheckAvailability || req.Action == ActionImportRecords || req.Action == ActionExportRecords || req.Action == ActionEnableDNSSEC || req.Action == ActionDisableDNSSEC || req.Action == ActionIssueCertificate || req.Action == ActionGetStatistics || req.Action == ActionTriggerDNSScan || req.Action == ActionGetDNSScanResult {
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

		next.ServeHTTP(w, r)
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

// --- Helper functions ---

// internalError logs a failure of the storage and answers 500.
func internalError(w http.ResponseWriter, r *http.Request, msg string, err error) {
	if middleware.ClientGone(w, r, slog.Default(), err) {
		return
	}
	logging.FromContext(r.Context(), slog.Default()).Error(msg, "error", err)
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
	err := json.NewEncoder(w).Encode(map[string]string{"error": message})
	if err != nil {
		// Encoding errors are not critical for error responses
		_ = err
	}
}

// writeJSONErrorWithCode writes a JSON error response with code and message.
func writeJSONErrorWithCode(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	resp := map[string]string{
		"error":   code,
		"message": message,
	}
	err := json.NewEncoder(w).Encode(resp)
	if err != nil {
		// Encoding errors are not critical for error responses
		_ = err
	}
}
