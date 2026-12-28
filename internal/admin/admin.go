// Package admin provides administration endpoints and functionality for the proxy.
package admin

import (
	"context"
	"log/slog"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/logging"
	"github.com/sipico/bunny-api-proxy/internal/middleware"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// Handler provides admin endpoints
type Handler struct {
	storage   Storage
	logger    *slog.Logger
	logLevel  *slog.LevelVar
	bootstrap *auth.BootstrapService
	zones     ZoneGetter // nil: zones of new tokens are not checked
	database  middleware.DatabaseCheck

	// noticePause is how long readBodyFirst gives the server to notice that the
	// client has left. It needs far less, unless the machine is very busy.
	noticePause time.Duration
}

// Storage is what the admin API reads and writes.
type Storage interface {
	// Health check
	Ping(ctx context.Context) error

	// Unified token operations
	CreateTokenWithPermissions(ctx context.Context, name string, isAdmin bool, keyHash string, expiresAt *time.Time, perms []*storage.Permission) (*storage.Token, error)
	CreateFirstAdminToken(ctx context.Context, name, keyHash string) (*storage.Token, error)
	GetTokenByID(ctx context.Context, id int64) (*storage.Token, error)
	GetTokenByHash(ctx context.Context, keyHash string) (*storage.Token, error)
	ListTokens(ctx context.Context) ([]*storage.Token, error)
	DeleteToken(ctx context.Context, id int64) error

	// Unified permission operations
	AddPermissionForToken(ctx context.Context, tokenID int64, perm *storage.Permission) (*storage.Permission, error)
	RemovePermissionForToken(ctx context.Context, tokenID, permID int64) error
	GetPermissionsForToken(ctx context.Context, tokenID int64) ([]*storage.Permission, error)
}

// NewHandler creates an admin handler
func NewHandler(storage Storage, logLevel *slog.LevelVar, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	if logLevel == nil {
		logLevel = new(slog.LevelVar)
	}

	return &Handler{
		storage:  storage,
		logLevel: logLevel,
		logger:   logger,

		noticePause: 10 * time.Millisecond,
	}
}

// log returns the logger for a request: with its request ID, and who made it.
func (h *Handler) log(ctx context.Context) *slog.Logger {
	return logging.FromContext(ctx, h.logger)
}

// SetBootstrapService sets the bootstrap service for handling token creation during bootstrap.
// This must be called before using the unified token API endpoints.
func (h *Handler) SetBootstrapService(bs *auth.BootstrapService) {
	h.bootstrap = bs
}
