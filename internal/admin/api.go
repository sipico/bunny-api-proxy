package admin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// SetLogLevelRequest is the request body for POST /api/loglevel
type SetLogLevelRequest struct {
	Level string `json:"level"`
}

// HandleSetLogLevel changes runtime log level
// POST /api/loglevel
// Body: {"level": "debug|info|warn|error"}
func (h *Handler) HandleSetLogLevel(w http.ResponseWriter, r *http.Request) {
	var req SetLogLevelRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid JSON")
		return
	}

	var level slog.Level
	switch req.Level {
	case "debug":
		level = slog.LevelDebug
	case "info":
		level = slog.LevelInfo
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"Invalid log level", "Must be one of: debug, info, warn, error")
		return
	}

	h.logLevel.Set(level)
	h.logger.Info("log level changed", "new_level", req.Level)

	resp := map[string]string{"level": req.Level}
	if level == slog.LevelDebug {
		// Debug logs request/response bodies (masked by allowlist, but DNS
		// record values and bunny.net payloads are visible) (issue #399).
		h.logger.Warn("Debug logging enabled: request/response bodies will be logged. " +
			"Do not use in production, sensitive data may be exposed.")
		resp["warning"] = debugLogWarning
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	err := json.NewEncoder(w).Encode(resp)
	if err != nil {
		// Encoding errors are not critical for loglevel response
		_ = err
	}
}

// formatExpiry formats an optional expiry as RFC 3339 (UTC), or nil if the
// token never expires, so the field is omitted from JSON responses.
func formatExpiry(expiresAt *time.Time) *string {
	if expiresAt == nil {
		return nil
	}
	s := expiresAt.UTC().Format(time.RFC3339)
	return &s
}

// debugLogWarning is returned by POST /api/loglevel when debug is enabled.
const debugLogWarning = "Debug logging will expose request/response bodies. Not recommended for production."

// validatePermissionValues rejects actions and record types that the
// permission check would never match, so a typo fails loudly at creation
// instead of producing a token that silently cannot do anything (issue #392).
// It writes a 400 response and returns false if a value is invalid.
func validatePermissionValues(w http.ResponseWriter, actions, recordTypes []string) bool {
	if invalid := auth.ValidateActions(actions); invalid != "" {
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			fmt.Sprintf("Invalid action: %q", invalid),
			"Valid actions are: "+strings.Join(auth.ValidActionsList(), ", "))
		return false
	}
	if invalid := auth.ValidateRecordTypes(recordTypes); invalid != "" {
		if why, deprecated := auth.DeprecatedRecordTypes[invalid]; deprecated {
			WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
				fmt.Sprintf("Record type %q can no longer be granted", invalid), why)
			return false
		}
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			fmt.Sprintf("Invalid record type: %q", invalid),
			"Valid record types are: "+strings.Join(auth.ValidRecordTypesList(), ", "))
		return false
	}
	return true
}

// permissionWarnings explains stored permissions that contain record types
// which no longer exist in bunny.net's API (see auth.DeprecatedRecordTypes).
// Such entries match nothing; the warning tells the admin what to grant.
func permissionWarnings(perms []*storage.Permission) []string {
	var out []string
	for _, p := range perms {
		for _, why := range auth.DeprecatedRecordTypeWarnings(p.RecordTypes) {
			out = append(out, fmt.Sprintf("permission %d (zone %d): %s", p.ID, p.ZoneID, why))
		}
	}
	return out
}

// LogPermissionProblems writes a warning to the log for every stored
// permission that contains a record type which no longer exists in
// bunny.net's API, and for every zone for which a token has more than one
// permission. It is called once at startup so the admin notices after
// an upgrade. Errors are logged, never fatal: the proxy must still start.
func (h *Handler) LogPermissionProblems(ctx context.Context) {
	tokens, err := h.storage.ListTokens(ctx)
	if err != nil {
		h.logger.Error("failed to check the stored permissions", "error", err)
		return
	}
	for _, t := range tokens {
		if t.IsAdmin {
			continue
		}
		perms, err := h.storage.GetPermissionsForToken(ctx, t.ID)
		if err != nil {
			h.logger.Error("failed to check the stored permissions", "error", err, "token_id", t.ID)
			continue
		}
		for _, p := range perms {
			for _, why := range auth.DeprecatedRecordTypeWarnings(p.RecordTypes) {
				h.logger.Warn("permission contains a record type that no longer exists",
					"token_id", t.ID, "token_name", t.Name, "permission_id", p.ID, "zone_id", p.ZoneID,
					"detail", why)
			}
		}
		h.logDuplicatePermissions(t.ID, perms)
	}
}

// logDuplicatePermissions warns once for each zone with more than one
// permission of a token. Older versions stored them; only the first counts.
func (h *Handler) logDuplicatePermissions(tokenID int64, perms []*storage.Permission) {
	ids := make(map[int64][]int64) // zone ID to permission IDs
	for _, p := range perms {
		ids[p.ZoneID] = append(ids[p.ZoneID], p.ID)
	}
	for _, p := range perms { // not over the map, so that the order is always the same
		if permIDs := ids[p.ZoneID]; len(permIDs) > 1 && permIDs[0] == p.ID {
			h.logger.Warn("token has more than one permission for a zone: only the first one counts. "+
				"Delete the ones that are ignored; if you delete the first one, the next one counts",
				"token_id", tokenID, "zone_id", p.ZoneID, "permission_id", p.ID, "ignored_permission_ids", permIDs[1:])
		}
	}
}

// generateRandomKey generates a random hex string of the given length.
// Returns an error if cryptographic randomness is not available.
func generateRandomKey(length int) (string, error) {
	b := make([]byte, length/2)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// =============================================================================
// Unified Token API Handlers (Issue 147)
// =============================================================================

// WhoamiResponse represents the current token's identity.
type WhoamiResponse struct {
	TokenID     int64                 `json:"token_id,omitempty"`
	Name        string                `json:"name,omitempty"`
	IsAdmin     bool                  `json:"is_admin"`
	IsMasterKey bool                  `json:"is_master_key"`
	Permissions []*storage.Permission `json:"permissions,omitempty"`
	Warnings    []string              `json:"warnings,omitempty"`
}

// HandleWhoami returns the current token's identity and permissions.
// GET /api/whoami
func (h *Handler) HandleWhoami(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	resp := WhoamiResponse{
		IsMasterKey: auth.IsMasterKeyFromContext(ctx),
		IsAdmin:     auth.IsAdminFromContext(ctx),
	}

	// Get token from context if available
	token := auth.TokenFromContext(ctx)
	if token != nil {
		resp.TokenID = token.ID
		resp.Name = token.Name
		resp.IsAdmin = token.IsAdmin

		// Get permissions for non-admin tokens
		if !token.IsAdmin {
			perms, err := h.storage.GetPermissionsForToken(ctx, token.ID)
			if err != nil {
				h.logger.Error("failed to get permissions", "error", err)
				WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to get permissions")
				return
			}
			resp.Permissions = perms
			resp.Warnings = permissionWarnings(perms)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	encErr := json.NewEncoder(w).Encode(resp)
	if encErr != nil {
		_ = encErr
	}
}

// UnifiedTokenResponse represents a token in API responses (never includes key).
type UnifiedTokenResponse struct {
	ID        int64   `json:"id"`
	Name      string  `json:"name"`
	IsAdmin   bool    `json:"is_admin"`
	CreatedAt string  `json:"created_at"`
	ExpiresAt *string `json:"expires_at,omitempty"`
}

// HandleListUnifiedTokens returns all tokens (unified model).
// GET /api/tokens
func (h *Handler) HandleListUnifiedTokens(w http.ResponseWriter, r *http.Request) {
	tokens, err := h.storage.ListTokens(r.Context())
	if err != nil {
		h.logger.Error("failed to list tokens", "error", err)
		WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to list tokens")
		return
	}

	response := make([]UnifiedTokenResponse, len(tokens))
	for i, t := range tokens {
		response[i] = UnifiedTokenResponse{
			ID:        t.ID,
			Name:      t.Name,
			IsAdmin:   t.IsAdmin,
			CreatedAt: t.CreatedAt.Format(time.RFC3339),
			ExpiresAt: formatExpiry(t.ExpiresAt),
		}
	}

	w.Header().Set("Content-Type", "application/json")
	encErr := json.NewEncoder(w).Encode(response)
	if encErr != nil {
		_ = encErr
	}
}

// CreateUnifiedTokenRequest is the request body for POST /api/tokens (unified model).
type CreateUnifiedTokenRequest struct {
	Name        string   `json:"name"`
	IsAdmin     bool     `json:"is_admin"`
	Zones       []int64  `json:"zones,omitempty"`
	Actions     []string `json:"actions,omitempty"`
	RecordTypes []string `json:"record_types,omitempty"`
	// ExpiresAt is an optional expiry time (RFC 3339), scoped tokens only.
	// Omit it for a token that never expires; it must lie in the future (issue #400).
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// CreateUnifiedTokenResponse includes the token (shown only once).
type CreateUnifiedTokenResponse struct {
	ID        int64   `json:"id"`
	Name      string  `json:"name"`
	Token     string  `json:"token"` // Plain token, shown once
	IsAdmin   bool    `json:"is_admin"`
	ExpiresAt *string `json:"expires_at,omitempty"`
	// Warnings names zones the token will not work for (see zoneWarnings).
	Warnings []string `json:"warnings,omitempty"`
}

// HandleCreateUnifiedToken creates a new token (admin or scoped).
// POST /api/tokens
// Body: {"name": "...", "is_admin": true/false, "zones": [...], "actions": [...], "record_types": [...]}
//
// Bootstrap logic:
//   - During UNCONFIGURED state: only allow creating admin tokens (is_admin: true)
//   - Master key is allowed during bootstrap
//   - After admin exists: master key is locked out, only admin tokens can manage
func (h *Handler) HandleCreateUnifiedToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req CreateUnifiedTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid JSON in request body")
		return
	}

	if req.Name == "" {
		WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Token name is required")
		return
	}

	// Expiry is only supported for scoped tokens. If the last admin token
	// expired, nobody could manage tokens anymore: the master key stays
	// locked while any admin token exists (issue #400, option C).
	if req.ExpiresAt != nil && req.IsAdmin {
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"expires_at is only supported for scoped tokens",
			"Omit expires_at for admin tokens; revoke them by deleting them instead.")
		return
	}

	if req.ExpiresAt != nil && !req.ExpiresAt.After(time.Now()) {
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"expires_at must be in the future",
			"Omit expires_at for a token that never expires.")
		return
	}

	// Check bootstrap state
	if h.bootstrap != nil {
		state, err := h.bootstrap.GetState(ctx)
		if err != nil {
			h.logger.Error("failed to get bootstrap state", "error", err)
			WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to check bootstrap state")
			return
		}

		// During UNCONFIGURED state
		if state == auth.StateUnconfigured {
			// Only admin tokens can be created during bootstrap
			if !req.IsAdmin {
				WriteErrorWithHint(w, http.StatusUnprocessableEntity, ErrCodeNoAdminTokenExists,
					"No admin token exists. Create an admin token first.",
					"During bootstrap, you must create an admin token (is_admin: true) first.")
				return
			}
		} else {
			// System is CONFIGURED - master key is locked out
			// Master key lockout is enforced by TokenAuthMiddleware
			// Only admin tokens can manage tokens
			if !auth.IsAdminFromContext(ctx) {
				WriteError(w, http.StatusForbidden, ErrCodeAdminRequired, "Admin token required to manage tokens")
				return
			}
		}
	}

	// Validate permissions for scoped tokens
	if !req.IsAdmin {
		if len(req.Zones) == 0 {
			WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Scoped tokens require at least one zone")
			return
		}
		for _, id := range req.Zones {
			if id <= 0 {
				WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Zone IDs must be greater than 0")
				return
			}
		}
		if len(req.Actions) == 0 {
			WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Scoped tokens require at least one action")
			return
		}
		if len(req.RecordTypes) == 0 {
			WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Scoped tokens require at least one record type")
			return
		}
		if !validatePermissionValues(w, req.Actions, req.RecordTypes) {
			return
		}
		seen := make(map[int64]bool, len(req.Zones))
		for _, id := range req.Zones {
			if seen[id] {
				WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
					fmt.Sprintf("Zone %d is in the list more than once", id), "List each zone once.")
				return
			}
			seen[id] = true
		}
	}

	var warnings []string
	if !req.IsAdmin {
		warnings = h.zoneWarnings(ctx, req.Zones)
	}

	// Generate secure token
	plainToken, err := generateRandomKey(64) // 64 hex chars = 32 bytes = 256 bits
	if err != nil {
		h.logger.Error("failed to generate secure token", "error", err)
		WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to generate token")
		return
	}

	// Hash the token for storage
	hash := sha256.Sum256([]byte(plainToken))
	keyHash := hex.EncodeToString(hash[:])

	// Create the token
	token, err := h.storage.CreateTokenWithExpiry(ctx, req.Name, req.IsAdmin, keyHash, req.ExpiresAt)
	if err != nil {
		if errors.Is(err, storage.ErrDuplicate) {
			WriteErrorWithHint(w, http.StatusConflict, "duplicate_token",
				"A token with this hash already exists", "Try creating the token again.")
			return
		}
		h.logger.Error("failed to create token", "error", err)
		WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to create token")
		return
	}

	// Add permissions for scoped tokens
	if !req.IsAdmin && len(req.Zones) > 0 {
		for _, zoneID := range req.Zones {
			perm := &storage.Permission{
				ZoneID:         zoneID,
				AllowedActions: req.Actions,
				RecordTypes:    req.RecordTypes,
			}
			if _, err := h.storage.AddPermissionForToken(ctx, token.ID, perm); err != nil {
				h.logger.Error("failed to add permission", "error", err, "token_id", token.ID, "zone_id", zoneID)
				// Clean up the token we just created
				if delErr := h.storage.DeleteToken(ctx, token.ID); delErr != nil {
					h.logger.Error("failed to clean up token after permission error", "error", delErr)
				}
				WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to add permissions")
				return
			}
		}
	}

	h.logger.Info("token created", "id", token.ID, "name", req.Name, "is_admin", req.IsAdmin)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	encErr := json.NewEncoder(w).Encode(CreateUnifiedTokenResponse{
		ID:        token.ID,
		Name:      req.Name,
		Token:     plainToken, // Return plaintext once
		IsAdmin:   req.IsAdmin,
		ExpiresAt: formatExpiry(token.ExpiresAt),
		Warnings:  warnings,
	})
	if encErr != nil {
		_ = encErr
	}
}

// UnifiedTokenDetailResponse includes token details and permissions.
type UnifiedTokenDetailResponse struct {
	ID          int64                 `json:"id"`
	Name        string                `json:"name"`
	IsAdmin     bool                  `json:"is_admin"`
	CreatedAt   string                `json:"created_at"`
	ExpiresAt   *string               `json:"expires_at,omitempty"`
	Permissions []*storage.Permission `json:"permissions,omitempty"`
	Warnings    []string              `json:"warnings,omitempty"`
}

// HandleGetUnifiedToken returns token details.
// GET /api/tokens/{id}
func (h *Handler) HandleGetUnifiedToken(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid token ID", "Token ID must be a number.")
		return
	}

	ctx := r.Context()

	token, err := h.storage.GetTokenByID(ctx, id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			WriteError(w, http.StatusNotFound, ErrCodeNotFound, "Token not found")
			return
		}
		h.logger.Error("failed to get token", "error", err, "id", id)
		WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to get token")
		return
	}

	resp := UnifiedTokenDetailResponse{
		ID:        token.ID,
		Name:      token.Name,
		IsAdmin:   token.IsAdmin,
		CreatedAt: token.CreatedAt.Format(time.RFC3339),
		ExpiresAt: formatExpiry(token.ExpiresAt),
	}

	// Get permissions for scoped tokens
	if !token.IsAdmin {
		perms, err := h.storage.GetPermissionsForToken(ctx, token.ID)
		if err != nil {
			h.logger.Error("failed to get permissions", "error", err, "token_id", id)
			WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to get permissions")
			return
		}
		resp.Permissions = perms
		resp.Warnings = permissionWarnings(perms)
	}

	w.Header().Set("Content-Type", "application/json")
	encErr := json.NewEncoder(w).Encode(resp)
	if encErr != nil {
		_ = encErr
	}
}

// HandleDeleteUnifiedToken deletes a token with last-admin protection.
// DELETE /api/tokens/{id}
func (h *Handler) HandleDeleteUnifiedToken(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid token ID", "Token ID must be a number.")
		return
	}

	ctx := r.Context()

	// Get the token to check if it's an admin
	token, err := h.storage.GetTokenByID(ctx, id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			WriteError(w, http.StatusNotFound, ErrCodeNotFound, "Token not found")
			return
		}
		h.logger.Error("failed to get token", "error", err, "id", id)
		WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to get token")
		return
	}

	// Last-admin protection: check if this is the last admin token
	if token.IsAdmin {
		count, err := h.storage.CountAdminTokens(ctx)
		if err != nil {
			h.logger.Error("failed to count admin tokens", "error", err)
			WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to check admin count")
			return
		}
		if count <= 1 {
			WriteErrorWithHint(w, http.StatusConflict, ErrCodeCannotDeleteLastAdmin,
				"Cannot delete the last admin token. Create another admin first.",
				"Create a new admin token before deleting this one.")
			return
		}
	}

	err = h.storage.DeleteToken(ctx, id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			WriteError(w, http.StatusNotFound, ErrCodeNotFound, "Token not found")
			return
		}
		h.logger.Error("failed to delete token", "error", err, "id", id)
		WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to delete token")
		return
	}

	h.logger.Info("token deleted", "id", id)
	w.WriteHeader(http.StatusNoContent)
}

// AddPermissionRequest is the request body for POST /api/tokens/{id}/permissions.
type AddPermissionRequest struct {
	ZoneID         int64    `json:"zone_id"`
	AllowedActions []string `json:"allowed_actions"`
	RecordTypes    []string `json:"record_types"`
}

// PermissionResponse represents a permission in API responses.
type PermissionResponse struct {
	ID             int64    `json:"id"`
	ZoneID         int64    `json:"zone_id"`
	AllowedActions []string `json:"allowed_actions"`
	RecordTypes    []string `json:"record_types"`
	// Warnings says why the permission will not work (see zoneWarnings).
	Warnings []string `json:"warnings,omitempty"`
}

// HandleAddTokenPermission adds a permission to a token.
// POST /api/tokens/{id}/permissions
// Body: {"zone_id": 123, "allowed_actions": [...], "record_types": [...]}
func (h *Handler) HandleAddTokenPermission(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	tokenID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid token ID", "Token ID must be a number.")
		return
	}

	ctx := r.Context()

	// Verify token exists
	token, err := h.storage.GetTokenByID(ctx, tokenID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			WriteError(w, http.StatusNotFound, ErrCodeNotFound, "Token not found")
			return
		}
		h.logger.Error("failed to get token", "error", err, "id", tokenID)
		WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to get token")
		return
	}

	// Admin tokens don't use permissions
	if token.IsAdmin {
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"Admin tokens do not use zone permissions",
			"Admin tokens have full access. Permissions are only for scoped tokens.")
		return
	}

	var req AddPermissionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid JSON in request body")
		return
	}

	// Validate required fields
	if req.ZoneID <= 0 {
		WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Zone ID must be greater than 0")
		return
	}
	if len(req.AllowedActions) == 0 {
		WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "At least one action is required")
		return
	}
	if len(req.RecordTypes) == 0 {
		WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "At least one record type is required")
		return
	}
	if !validatePermissionValues(w, req.AllowedActions, req.RecordTypes) {
		return
	}

	// Before the check at bunny.net, which can take seconds. The storage checks
	// again when it adds the permission.
	perms, err := h.storage.GetPermissionsForToken(ctx, tokenID)
	if err != nil {
		h.logger.Error("failed to get permissions", "error", err, "token_id", tokenID)
		WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to get permissions")
		return
	}
	if slices.ContainsFunc(perms, func(p *storage.Permission) bool { return p.ZoneID == req.ZoneID }) {
		writeDuplicatePermission(w, req.ZoneID)
		return
	}

	warnings := h.zoneWarnings(ctx, []int64{req.ZoneID})

	perm := &storage.Permission{
		ZoneID:         req.ZoneID,
		AllowedActions: req.AllowedActions,
		RecordTypes:    req.RecordTypes,
	}

	createdPerm, err := h.storage.AddPermissionForToken(ctx, tokenID, perm)
	if errors.Is(err, storage.ErrDuplicate) { // added by another request in the meantime
		writeDuplicatePermission(w, req.ZoneID)
		return
	}
	if err != nil {
		h.logger.Error("failed to add permission", "error", err, "token_id", tokenID)
		WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to add permission")
		return
	}

	h.logger.Info("permission added", "token_id", tokenID, "permission_id", createdPerm.ID, "zone_id", req.ZoneID)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	encErr := json.NewEncoder(w).Encode(PermissionResponse{
		ID:             createdPerm.ID,
		ZoneID:         createdPerm.ZoneID,
		AllowedActions: createdPerm.AllowedActions,
		RecordTypes:    createdPerm.RecordTypes,
		Warnings:       warnings,
	})
	if encErr != nil {
		_ = encErr
	}
}

// writeDuplicatePermission refuses a second permission for a zone, which
// would have no effect.
func writeDuplicatePermission(w http.ResponseWriter, zoneID int64) {
	WriteErrorWithHint(w, http.StatusConflict, ErrCodeDuplicatePermission,
		fmt.Sprintf("The token already has a permission for zone %d", zoneID),
		"Delete the permission first, then add the new one. The token has no access to the zone in between.")
}

// HandleDeleteTokenPermission removes a permission from a token.
// DELETE /api/tokens/{id}/permissions/{pid}
func (h *Handler) HandleDeleteTokenPermission(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	tokenID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid token ID", "Token ID must be a number.")
		return
	}

	pidStr := chi.URLParam(r, "pid")
	permID, err := strconv.ParseInt(pidStr, 10, 64)
	if err != nil {
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"Invalid permission ID", "Permission ID must be a number.")
		return
	}

	ctx := r.Context()

	// Verify token exists
	_, err = h.storage.GetTokenByID(ctx, tokenID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			WriteError(w, http.StatusNotFound, ErrCodeNotFound, "Token not found")
			return
		}
		h.logger.Error("failed to get token", "error", err, "id", tokenID)
		WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to get token")
		return
	}

	// Delete the permission (only if it belongs to this token)
	err = h.storage.RemovePermissionForToken(ctx, tokenID, permID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			WriteError(w, http.StatusNotFound, ErrCodeNotFound, "Permission not found for this token")
			return
		}
		h.logger.Error("failed to delete permission", "error", err, "token_id", tokenID, "permission_id", permID)
		WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to delete permission")
		return
	}

	h.logger.Info("permission deleted", "token_id", tokenID, "permission_id", permID)
	w.WriteHeader(http.StatusNoContent)
}
