package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// mockStorage implements minimal Storage interface for testing
type mockStorage struct {
	closeErr error
}

func (m *mockStorage) Ping(ctx context.Context) error {
	return nil
}

func (m *mockStorage) Close() error {
	return m.closeErr
}

// Unified token operations (Issue 147)
func (m *mockStorage) CreateTokenWithPermissions(ctx context.Context, name string, isAdmin bool, keyHash string, expiresAt *time.Time, perms []*storage.Permission) (*storage.Token, error) {
	return &storage.Token{ID: 1, Name: name, IsAdmin: isAdmin, KeyHash: keyHash, ExpiresAt: expiresAt}, nil
}

func (m *mockStorage) CreateFirstAdminToken(ctx context.Context, name, keyHash string) (*storage.Token, error) {
	return &storage.Token{ID: 1, Name: name, IsAdmin: true, KeyHash: keyHash}, nil
}

func (m *mockStorage) GetTokenByID(ctx context.Context, id int64) (*storage.Token, error) {
	return nil, storage.ErrNotFound
}

func (m *mockStorage) ListTokens(ctx context.Context) ([]*storage.Token, error) {
	return make([]*storage.Token, 0), nil
}

func (m *mockStorage) DeleteToken(ctx context.Context, id int64) error {
	return nil
}

func (m *mockStorage) AddPermissionForToken(ctx context.Context, tokenID int64, perm *storage.Permission) (*storage.Permission, error) {
	perm.ID = 1
	perm.TokenID = tokenID
	return perm, nil
}

func (m *mockStorage) RemovePermissionForToken(ctx context.Context, tokenID, permID int64) error {
	return nil
}

func (m *mockStorage) GetPermissionsForToken(ctx context.Context, tokenID int64) ([]*storage.Permission, error) {
	return make([]*storage.Permission, 0), nil
}

func (m *mockStorage) GetTokenByHash(ctx context.Context, keyHash string) (*storage.Token, error) {
	return nil, storage.ErrNotFound
}

// failingPingStorage embeds mockStorage but returns an error from Ping
type failingPingStorage struct {
	mockStorage
}

func (m *failingPingStorage) Ping(ctx context.Context) error {
	return fmt.Errorf("database connection lost")
}

// failingWriter is a ResponseWriter that fails on Write to test error handling
type failingWriter struct {
	header http.Header
	status int
}

func (f *failingWriter) Header() http.Header {
	if f.header == nil {
		f.header = make(http.Header)
	}
	return f.header
}

func (f *failingWriter) Write([]byte) (int, error) {
	return 0, fmt.Errorf("write failed")
}

func (f *failingWriter) WriteHeader(status int) { f.status = status }

func TestHandleHealth(t *testing.T) {
	t.Parallel()
	// Test case 1: Returns 200 OK with status
	h := NewHandler(&mockStorage{}, new(slog.LevelVar), slog.Default())

	req := httptest.NewRequest("GET", "/health", nil)
	w := httptest.NewRecorder()

	h.HandleHealth(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}

	var resp map[string]string
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if resp["status"] != "ok" {
		t.Errorf("expected status=ok, got %s", resp["status"])
	}

	ct := w.Header().Get("Content-Type")
	if ct != "application/json" {
		t.Errorf("expected Content-Type application/json, got %s", ct)
	}
}

func TestHandleReady(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		storage    Storage
		wantStatus int
		wantDB     string
	}{
		{
			name:       "storage connected",
			storage:    &mockStorage{},
			wantStatus: http.StatusOK,
			wantDB:     "connected",
		},
		{
			name:       "storage nil",
			storage:    nil,
			wantStatus: http.StatusServiceUnavailable,
			wantDB:     "not configured",
		},
		{
			name:       "database unavailable",
			storage:    &failingPingStorage{},
			wantStatus: http.StatusServiceUnavailable,
			wantDB:     "unavailable",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := NewHandler(tt.storage, new(slog.LevelVar), slog.Default())

			req := httptest.NewRequest("GET", "/ready", nil)
			w := httptest.NewRecorder()

			h.HandleReady(w, req)

			if w.Code != tt.wantStatus {
				t.Errorf("expected status %d, got %d", tt.wantStatus, w.Code)
			}

			var resp map[string]any
			if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
				t.Fatalf("failed to decode response: %v", err)
			}

			if resp["database"] != tt.wantDB {
				t.Errorf("expected database=%s, got %v", tt.wantDB, resp["database"])
			}
		})
	}
}

func TestNewRouter(t *testing.T) {
	t.Parallel()
	h := NewHandler(&mockStorage{}, new(slog.LevelVar), slog.Default())
	router := h.NewRouter()

	// Test that router is created and routes work
	tests := []struct {
		method string
		path   string
		want   int
	}{
		{"GET", "/health", http.StatusOK},
		{"GET", "/ready", http.StatusOK},
		{"GET", "/nonexistent", http.StatusNotFound},
		{"POST", "/health", http.StatusMethodNotAllowed},
	}

	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, nil)
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			if w.Code != tt.want {
				t.Errorf("expected status %d, got %d", tt.want, w.Code)
			}
		})
	}
}

// TestHealthWriteError: when the answer cannot be written, the status was
// still sent, and nothing panics.
func TestHealthWriteError(t *testing.T) {
	t.Parallel()
	with := NewHandler(&mockStorage{}, new(slog.LevelVar), slog.Default())
	without := NewHandler(nil, new(slog.LevelVar), slog.Default())
	for name, tc := range map[string]struct {
		handle http.HandlerFunc
		want   int
	}{
		"health":                 {with.HandleHealth, http.StatusOK},
		"ready":                  {with.HandleReady, http.StatusOK},
		"ready, without storage": {without.HandleReady, http.StatusServiceUnavailable},
	} {
		w := &failingWriter{}
		tc.handle(w, httptest.NewRequest(http.MethodGet, "/", nil))
		if w.status != tc.want {
			t.Errorf("%s: status %d, want %d", name, w.status, tc.want)
		}
	}
}

// TestHandleReady_Log: the log has the reason once, not for every check. The
// answer never has it.
func TestHandleReady_Log(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	h := NewHandler(&failingPingStorage{}, nil, slog.New(slog.NewJSONHandler(&logs, nil)))
	for range 3 {
		w := httptest.NewRecorder()
		h.NewRouter().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ready", nil))
		if strings.Contains(w.Body.String(), "connection lost") {
			t.Errorf("the reason is in the answer: %s", w.Body)
		}
	}
	const want = `"level":"ERROR","msg":"database unavailable","error":"database connection lost"`
	if got := logs.String(); strings.Count(got, "database unavailable") != 1 || !strings.Contains(got, want) {
		t.Errorf("log %s, want one line with %s", got, want)
	}
}
