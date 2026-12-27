package admin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/sipico/bunny-api-proxy/internal/middleware"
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
	if err := middleware.DecodeJSON(r, &req); err != nil {
		writeBodyError(w, err, "Invalid JSON")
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

	// Reading the body can take a while: the token may be deleted by now.
	if token := auth.TokenFromContext(r.Context()); token != nil {
		_, err := h.storage.GetTokenByID(r.Context(), token.ID)
		if errors.Is(err, storage.ErrNotFound) {
			err = storage.ErrActorGone
		}
		if err != nil {
			h.internalError(w, r, err, "failed to look up the token", "Internal error")
			return
		}
	}

	// Logged at every level: nobody can turn the log off without a trace.
	h.logLevel.Set(min(level, slog.LevelWarn))
	h.log(r.Context()).Warn("log level changed", "new_level", req.Level)
	h.logLevel.Set(level)

	resp := map[string]string{"level": req.Level}
	if level == slog.LevelDebug {
		// Debug logs request/response bodies (masked by allowlist, but DNS
		// record values and bunny.net payloads are visible) (issue #399).
		h.log(r.Context()).Warn("Debug logging enabled: request/response bodies will be logged. " +
			"Do not use in production, sensitive data may be exposed.")
		resp["warning"] = debugLogWarning
	}

	writeJSON(w, http.StatusOK, resp)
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

// validatePermissionValues rejects actions, record types and names that the
// permission check would never match, so a typo fails loudly at creation
// instead of producing a token that silently cannot do anything (issue #392).
// It writes a 400 response and returns false if a value is invalid.
func validatePermissionValues(w http.ResponseWriter, actions, recordTypes, recordNames []string) bool {
	if invalid, ok := auth.ValidateActions(actions); !ok {
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			fmt.Sprintf("Invalid action: %q", invalid),
			"Valid actions are: "+strings.Join(auth.ValidActionsList(), ", "))
		return false
	}
	if invalid, ok := auth.ValidateRecordTypes(recordTypes); !ok {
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
	if recordNames != nil && len(recordNames) == 0 {
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"record_names must not be empty", "Leave it out for all names.")
		return false
	}
	if invalid, problem := auth.ValidateRecordNames(recordNames); problem != "" {
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest, fmt.Sprintf("Invalid record name: %q", invalid), problem)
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
// crypto/rand never returns an error: without randomness the program ends.
func generateRandomKey(length int) string {
	b := make([]byte, length/2)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// =============================================================================
// Unified Token API Handlers (Issue 147)
// =============================================================================

// WhoamiResponse represents the current token's identity.
type WhoamiResponse struct {
	TokenID     int64                `json:"token_id,omitempty"`
	Name        string               `json:"name,omitempty"`
	IsAdmin     bool                 `json:"is_admin"`
	IsMasterKey bool                 `json:"is_master_key"`
	Permissions []PermissionResponse `json:"permissions,omitempty"`
	Warnings    []string             `json:"warnings,omitempty"`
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
				h.internalError(w, r, err, "failed to get permissions", "Failed to get permissions")
				return
			}
			resp.Permissions = permissionResponses(perms)
			resp.Warnings = permissionWarnings(perms)
		}
	}

	writeJSON(w, http.StatusOK, resp)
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
		h.internalError(w, r, err, "failed to list tokens", "Failed to list tokens")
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

	writeJSON(w, http.StatusOK, response)
}

// CreateUnifiedTokenRequest is the request body for POST /api/tokens (unified model).
type CreateUnifiedTokenRequest struct {
	Name        string   `json:"name"`
	IsAdmin     bool     `json:"is_admin"`
	Zones       []int64  `json:"zones,omitempty"`
	Actions     []string `json:"actions,omitempty"`
	RecordTypes []string `json:"record_types,omitempty"`
	// RecordNames is an optional limit to records with these names, scoped
	// tokens only. Left out or null means all names.
	RecordNames []string `json:"record_names,omitzero"`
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
	// RecordNames is the limit to names, if there is one. A release that does
	// not have the limit ignores it in the request, and has no such field here.
	RecordNames []string `json:"record_names,omitzero"`
	// Warnings names zones and record names the token will not work for (see
	// zoneWarnings).
	Warnings []string `json:"warnings,omitempty"`
}

// HandleCreateUnifiedToken creates a new token (admin or scoped).
// POST /api/tokens
// Body: {"name": "...", "is_admin": true/false, "zones": [...], "actions": [...], "record_types": [...], "record_names": [...]}
//
// Bootstrap logic:
//   - During UNCONFIGURED state: only allow creating admin tokens (is_admin: true)
//   - Master key is allowed during bootstrap
//   - After admin exists: master key is locked out, only admin tokens can manage
func (h *Handler) HandleCreateUnifiedToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req CreateUnifiedTokenRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	if !validateTokenFields(w, &req) || !h.mayCreateToken(w, r, req.IsAdmin) {
		return
	}

	var warnings []string
	if !req.IsAdmin {
		if !validateTokenPermissions(w, &req) {
			return
		}
		warnings = h.zoneWarnings(ctx, req.Zones, req.RecordNames)
	}

	plainToken := generateRandomKey(64) // 64 hex chars = 32 bytes = 256 bits

	changeCtx, ok := h.changeContext(w, r)
	if !ok {
		return
	}
	token, err := h.storeToken(changeCtx, &req, plainToken)
	if err != nil {
		if errors.Is(err, storage.ErrAdminExists) { // created by another request in the meantime
			h.refuseMasterKey(w, r)
			return
		}
		if errors.Is(err, storage.ErrDuplicate) {
			WriteErrorWithHint(w, http.StatusConflict, "duplicate_token",
				"A token with this hash already exists", "Try creating the token again.")
			return
		}
		h.internalError(w, r, err, "failed to create token", "Failed to create token")
		return
	}

	h.log(ctx).Info("token created", "id", token.ID, "name", req.Name, "is_admin", req.IsAdmin)

	writeJSON(w, http.StatusCreated, CreateUnifiedTokenResponse{
		ID:          token.ID,
		Name:        req.Name,
		Token:       plainToken, // Return plaintext once
		IsAdmin:     req.IsAdmin,
		ExpiresAt:   formatExpiry(token.ExpiresAt),
		RecordNames: req.RecordNames,
		Warnings:    warnings,
	})
}

// validateTokenFields checks the name of a new token, and the fields that only
// a scoped token can have. It writes a 400 response and returns false if one is
// wrong.
func validateTokenFields(w http.ResponseWriter, req *CreateUnifiedTokenRequest) bool {
	if req.Name == "" {
		WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Token name is required")
		return false
	}

	// Expiry is only supported for scoped tokens. If the last admin token
	// expired, nobody could manage tokens anymore: the master key stays
	// locked while any admin token exists (issue #400, option C).
	if req.ExpiresAt != nil && req.IsAdmin {
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"expires_at is only supported for scoped tokens",
			"Omit expires_at for admin tokens; revoke them by deleting them instead.")
		return false
	}

	// Not ignored: a limit that has no effect must not look like one.
	if req.RecordNames != nil && req.IsAdmin {
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"record_names is only supported for scoped tokens", "Admin tokens have full access.")
		return false
	}

	if req.ExpiresAt != nil && !req.ExpiresAt.After(time.Now()) {
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"expires_at must be in the future",
			"Omit expires_at for a token that never expires.")
		return false
	}

	return true
}

// mayCreateToken checks if the caller may create a token of this kind. It
// writes the error response and returns false if not. Without a bootstrap
// service there is no check; the proxy always has one (see main).
func (h *Handler) mayCreateToken(w http.ResponseWriter, r *http.Request, isAdmin bool) bool {
	if h.bootstrap == nil {
		return true
	}
	state, err := h.bootstrap.GetState(r.Context())
	if err != nil {
		h.internalError(w, r, err, "failed to get bootstrap state", "Failed to check bootstrap state")
		return false
	}

	if state == auth.StateUnconfigured {
		// Only admin tokens can be created during bootstrap
		if !isAdmin {
			WriteErrorWithHint(w, http.StatusUnprocessableEntity, ErrCodeNoAdminTokenExists,
				"No admin token exists. Create an admin token first.",
				"During bootstrap, you must create an admin token (is_admin: true) first.")
			return false
		}
		return true
	}

	// System is CONFIGURED - master key is locked out
	// Master key lockout is enforced by TokenAuthMiddleware, but the
	// first admin token can be created after it let this request through
	if auth.IsMasterKeyFromContext(r.Context()) {
		h.refuseMasterKey(w, r)
		return false
	}
	// Only admin tokens can manage tokens
	if !auth.IsAdminFromContext(r.Context()) {
		WriteError(w, http.StatusForbidden, ErrCodeAdminRequired, "Admin token required to manage tokens")
		return false
	}
	return true
}

// validateTokenPermissions checks the zones, actions, record types and record
// names of a new scoped token. It writes a 400 response and returns false if
// one is missing or wrong.
func validateTokenPermissions(w http.ResponseWriter, req *CreateUnifiedTokenRequest) bool {
	if len(req.Zones) == 0 {
		WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Scoped tokens require at least one zone")
		return false
	}
	for _, id := range req.Zones {
		if id <= 0 {
			WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Zone IDs must be greater than 0")
			return false
		}
	}
	if len(req.Actions) == 0 {
		WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Scoped tokens require at least one action")
		return false
	}
	if len(req.RecordTypes) == 0 {
		WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Scoped tokens require at least one record type")
		return false
	}
	if !validatePermissionValues(w, req.Actions, req.RecordTypes, req.RecordNames) {
		return false
	}
	seen := make(map[int64]bool, len(req.Zones))
	for _, id := range req.Zones {
		if seen[id] {
			WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
				fmt.Sprintf("Zone %d is in the list more than once", id), "List each zone once.")
			return false
		}
		seen[id] = true
	}
	return true
}

// storeToken stores the hash of a new token with all its permissions, or
// nothing. The context is the one of changeContext.
func (h *Handler) storeToken(ctx context.Context, req *CreateUnifiedTokenRequest, plainToken string) (*storage.Token, error) {
	hash := sha256.Sum256([]byte(plainToken))
	keyHash := hex.EncodeToString(hash[:])

	if req.IsAdmin && auth.IsMasterKeyFromContext(ctx) {
		// Bootstrap: only one admin token can be created with the master key
		return h.storage.CreateFirstAdminToken(ctx, req.Name, keyHash)
	}

	var perms []*storage.Permission
	if !req.IsAdmin {
		for _, zoneID := range req.Zones {
			perms = append(perms, &storage.Permission{
				ZoneID:         zoneID,
				AllowedActions: req.Actions,
				RecordTypes:    req.RecordTypes,
				RecordNames:    req.RecordNames,
			})
		}
	}
	return h.storage.CreateTokenWithPermissions(ctx, req.Name, req.IsAdmin, keyHash, req.ExpiresAt, perms)
}

// UnifiedTokenDetailResponse includes token details and permissions.
type UnifiedTokenDetailResponse struct {
	ID          int64                `json:"id"`
	Name        string               `json:"name"`
	IsAdmin     bool                 `json:"is_admin"`
	CreatedAt   string               `json:"created_at"`
	ExpiresAt   *string              `json:"expires_at,omitempty"`
	Permissions []PermissionResponse `json:"permissions,omitempty"`
	Warnings    []string             `json:"warnings,omitempty"`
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
		h.internalError(w, r, err, "failed to get token", "Failed to get token", "id", id)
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
			h.internalError(w, r, err, "failed to get permissions", "Failed to get permissions", "target_token_id", id)
			return
		}
		resp.Permissions = permissionResponses(perms)
		resp.Warnings = permissionWarnings(perms)
	}

	writeJSON(w, http.StatusOK, resp)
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

	changeCtx, ok := h.changeContext(w, r)
	if !ok {
		return
	}
	err = h.storage.DeleteToken(changeCtx, id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			WriteError(w, http.StatusNotFound, ErrCodeNotFound, "Token not found")
			return
		}
		if errors.Is(err, storage.ErrLastAdmin) {
			WriteErrorWithHint(w, http.StatusConflict, ErrCodeCannotDeleteLastAdmin,
				"Cannot delete the last admin token. Create another admin first.",
				"Create a new admin token before deleting this one.")
			return
		}
		h.internalError(w, r, err, "failed to delete token", "Failed to delete token", "id", id)
		return
	}

	h.log(r.Context()).Info("token deleted", "id", id)
	w.WriteHeader(http.StatusNoContent)
}

// AddPermissionRequest is the request body for POST /api/tokens/{id}/permissions.
type AddPermissionRequest struct {
	ZoneID         int64    `json:"zone_id"`
	AllowedActions []string `json:"allowed_actions"`
	RecordTypes    []string `json:"record_types"`
	RecordNames    []string `json:"record_names,omitzero"` // left out: all names
}

// PermissionResponse represents a permission in every API response that has one.
type PermissionResponse struct {
	ID             int64    `json:"id"`
	ZoneID         int64    `json:"zone_id"`
	AllowedActions []string `json:"allowed_actions"`
	RecordTypes    []string `json:"record_types"`
	RecordNames    []string `json:"record_names,omitzero"` // left out: all names
	// Warnings says why a new permission will not work (see zoneWarnings).
	Warnings []string `json:"warnings,omitempty"`
}

func newPermissionResponse(p *storage.Permission) PermissionResponse {
	return PermissionResponse{
		ID:             p.ID,
		ZoneID:         p.ZoneID,
		AllowedActions: p.AllowedActions,
		RecordTypes:    p.RecordTypes,
		RecordNames:    p.RecordNames,
	}
}

func permissionResponses(perms []*storage.Permission) []PermissionResponse {
	out := make([]PermissionResponse, len(perms))
	for i, p := range perms {
		out[i] = newPermissionResponse(p)
	}
	return out
}

// HandleAddTokenPermission adds a permission to a token.
// POST /api/tokens/{id}/permissions
// Body: {"zone_id": 123, "allowed_actions": [...], "record_types": [...], "record_names": [...]}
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
		h.internalError(w, r, err, "failed to get token", "Failed to get token", "id", tokenID)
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
	if !decodeStrict(w, r, &req) {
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
	if !validatePermissionValues(w, req.AllowedActions, req.RecordTypes, req.RecordNames) {
		return
	}

	// Before the check at bunny.net, which can take seconds. The storage checks
	// again when it adds the permission.
	perms, err := h.storage.GetPermissionsForToken(ctx, tokenID)
	if err != nil {
		h.internalError(w, r, err, "failed to get permissions", "Failed to get permissions", "target_token_id", tokenID)
		return
	}
	if slices.ContainsFunc(perms, func(p *storage.Permission) bool { return p.ZoneID == req.ZoneID }) {
		writeDuplicatePermission(w, req.ZoneID)
		return
	}

	warnings := h.zoneWarnings(ctx, []int64{req.ZoneID}, req.RecordNames)

	perm := &storage.Permission{
		ZoneID:         req.ZoneID,
		AllowedActions: req.AllowedActions,
		RecordTypes:    req.RecordTypes,
		RecordNames:    req.RecordNames,
	}

	changeCtx, ok := h.changeContext(w, r)
	if !ok {
		return
	}
	createdPerm, err := h.storage.AddPermissionForToken(changeCtx, tokenID, perm)
	if errors.Is(err, storage.ErrDuplicate) { // added by another request in the meantime
		writeDuplicatePermission(w, req.ZoneID)
		return
	}
	if errors.Is(err, storage.ErrNotFound) { // deleted by another request in the meantime
		WriteError(w, http.StatusNotFound, ErrCodeNotFound, "Token not found")
		return
	}
	if err != nil {
		h.internalError(w, r, err, "failed to add permission", "Failed to add permission", "target_token_id", tokenID)
		return
	}

	h.log(ctx).Info("permission added", "target_token_id", tokenID, "permission_id", createdPerm.ID, "zone_id", req.ZoneID)

	resp := newPermissionResponse(createdPerm)
	resp.Warnings = warnings
	writeJSON(w, http.StatusCreated, resp)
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
		h.internalError(w, r, err, "failed to get token", "Failed to get token", "id", tokenID)
		return
	}

	// Delete the permission (only if it belongs to this token)
	changeCtx, ok := h.changeContext(w, r)
	if !ok {
		return
	}
	err = h.storage.RemovePermissionForToken(changeCtx, tokenID, permID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			WriteError(w, http.StatusNotFound, ErrCodeNotFound, "Permission not found for this token")
			return
		}
		h.internalError(w, r, err, "failed to delete permission", "Failed to delete permission", "target_token_id", tokenID, "permission_id", permID)
		return
	}

	h.log(ctx).Info("permission deleted", "target_token_id", tokenID, "permission_id", permID)
	w.WriteHeader(http.StatusNoContent)
}
