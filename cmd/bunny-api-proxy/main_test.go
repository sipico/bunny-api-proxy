package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/config"
	"github.com/sipico/bunny-api-proxy/internal/storage"
	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

func TestHealthHandler(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	w := httptest.NewRecorder()

	healthHandler(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}

	body := w.Body.String()
	if !strings.Contains(body, `"status":"ok"`) {
		t.Errorf("expected status ok in response, got %s", body)
	}

	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("expected Content-Type application/json, got %s", ct)
	}
}

func TestReadyHandler(t *testing.T) {
	// Create a temporary in-memory storage for testing
	store, err := storage.New(":memory:")
	if err != nil {
		t.Fatalf("failed to create test storage: %v", err)
	}
	defer store.Close()

	handler := readyHandler(store)
	req := httptest.NewRequest(http.MethodGet, "/ready", nil)
	w := httptest.NewRecorder()

	handler(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}

	body := w.Body.String()
	if !strings.Contains(body, `"status":"ok"`) {
		t.Errorf("expected status ok in response, got %s", body)
	}

	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("expected Content-Type application/json, got %s", ct)
	}
}

func TestReadyHandlerWithClosedStorage(t *testing.T) {
	// Create a storage and close it to simulate database unavailability
	store, err := storage.New(":memory:")
	if err != nil {
		t.Fatalf("failed to create test storage: %v", err)
	}
	store.Close()

	handler := readyHandler(store)
	req := httptest.NewRequest(http.MethodGet, "/ready", nil)
	w := httptest.NewRecorder()

	handler(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("expected status 503, got %d", w.Code)
	}

	body := w.Body.String()
	if !strings.Contains(body, `"status":"not_ready"`) {
		t.Errorf("expected status not_ready in response, got %s", body)
	}
}

// TestReadyHandlerWithDamagedDatabase: SQLite answers some queries without
// looking at the file (#558). Requests with a token fail then.
func TestReadyHandlerWithDamagedDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy.db")
	store, err := storage.New(path)
	if err != nil {
		t.Fatalf("failed to create test storage: %v", err)
	}
	defer store.Close()
	if err := os.Truncate(path, 0); err != nil {
		t.Fatalf("failed to damage the database: %v", err)
	}
	w := httptest.NewRecorder()
	readyHandler(store)(w, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("expected status 503, got %d: %s", w.Code, w.Body)
	}
}

// TestInitializeComponentsLogLevel: LOG_LEVEL sets the level of the proxy's
// logger, which is also the default logger, and logLevel changes it later.
func TestInitializeComponentsLogLevel(t *testing.T) {
	defaultLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(defaultLogger) })
	for name, level := range map[string]slog.Level{"debug": slog.LevelDebug, "info": slog.LevelInfo, "": slog.LevelInfo, "warn": slog.LevelWarn, "error": slog.LevelError} {
		t.Run("LOG_LEVEL="+name, func(t *testing.T) {
			t.Setenv("DATABASE_PATH", ":memory:")
			t.Setenv("LOG_LEVEL", name)
			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("failed to load config: %v", err)
			}
			components, err := initializeComponents(cfg)
			if err != nil {
				t.Fatalf("failed to initialize components: %v", err)
			}
			defer components.store.Close()

			if slog.Default() != components.logger {
				t.Error("the proxy's logger is not the default logger")
			}
			check := func(level slog.Level) {
				t.Helper()
				if !components.logger.Enabled(t.Context(), level) || components.logger.Enabled(t.Context(), level-1) {
					t.Errorf("the logger does not start at level %v", level)
				}
			}
			check(level)
			components.logLevel.Set(slog.LevelWarn + 1)
			check(slog.LevelWarn + 1)
		})
	}
}

// TestInitializeComponentsBunnyClientWithLoggingTransport verifies that the bunny client
// is initialized and can make requests successfully. This test ensures that LoggingTransport
// is properly wired up in main.go - the actual logging behavior is tested in
// internal/bunny/logging_transport_test.go and verified in E2E tests.
func TestInitializeComponentsBunnyClientWithLoggingTransport(t *testing.T) {

	requestCount := 0
	mockAPIServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		// Return a simple zone list response
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"Items":[],"CurrentPage":1,"TotalItems":0,"HasMoreItems":false}`))
	}))
	defer mockAPIServer.Close()

	// Set up environment with mock API URL
	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "debug") // Use debug to enable logging
	t.Setenv("BUNNY_API_URL", mockAPIServer.URL)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	// Initialize components (this will create logger that writes to stdout)
	components, err := initializeComponents(cfg)
	if err != nil {
		t.Fatalf("failed to initialize components: %v", err)
	}
	defer components.store.Close()

	// Make a request through the bunny client
	ctx := context.Background()
	_, err = components.bunnyClient.ListZones(ctx, nil)
	if err != nil {
		t.Fatalf("failed to list zones: %v", err)
	}

	// Verify the request went through (proves LoggingTransport didn't break the client)
	if requestCount != 1 {
		t.Errorf("expected 1 request to mock server, got %d", requestCount)
	}

	// Note: The actual logging behavior (with prefix "BUNNY") is thoroughly tested in
	// internal/bunny/logging_transport_test.go and is verified in E2E tests.
	// This integration test ensures that LoggingTransport is wired up without breaking
	// the bunny client's functionality.
}

func TestInitializeComponentsWithInvalidLogLevel(t *testing.T) {
	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "invalid-level")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	_, err = initializeComponents(cfg)
	if err == nil {
		t.Error("expected error with invalid log level")
	}

	if !strings.Contains(err.Error(), "invalid log level") {
		t.Errorf("expected log level error, got: %v", err)
	}
}

func TestInitializeComponentsWithInvalidDataPath(t *testing.T) {
	t.Setenv("DATABASE_PATH", "/nonexistent/path/does/not/exist/proxy.db")
	t.Setenv("LOG_LEVEL", "info")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	_, err = initializeComponents(cfg)
	if err == nil {
		t.Fatal("expected error with invalid data path")
	}

	if !strings.Contains(err.Error(), "storage initialization failed") {
		t.Errorf("expected storage initialization error, got: %v", err)
	}
}

func TestRunWithInvalidLogLevel(t *testing.T) {
	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "invalid_level")
	t.Setenv("BUNNY_API_KEY", "test-key")
	err := run(net.Listen)
	if err == nil {
		t.Error("expected run() to fail with invalid log level")
	}

	if !strings.Contains(err.Error(), "invalid log level") {
		t.Errorf("expected 'invalid log level' error, got: %v", err)
	}
}

// TestReadyHandlerContextTimeout: when the request is cancelled or its
// deadline has passed, the database was not checked, so the proxy is not ready.
func TestReadyHandlerContextTimeout(t *testing.T) {
	store, err := storage.New(":memory:")
	if err != nil {
		t.Fatalf("failed to create storage: %v", err)
	}
	defer store.Close()

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	for name, ctx := range map[string]context.Context{"cancelled": cancelled, "expired": expired} {
		w := httptest.NewRecorder()
		readyHandler(store)(w, httptest.NewRequest(http.MethodGet, "/ready", nil).WithContext(ctx))
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"status":"not_ready"`) {
			t.Errorf("%s: answer %d %s, want 503 not_ready", name, w.Code, w.Body.String())
		}
	}
}

// TestHealthHandlerContentType validates JSON response format
func TestHealthHandlerContentType(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	w := httptest.NewRecorder()

	healthHandler(w, req)

	ct := w.Header().Get("Content-Type")
	if ct != "application/json" {
		t.Errorf("expected Content-Type application/json, got %s", ct)
	}
}

// TestReadyHandlerContentType validates JSON response format
func TestReadyHandlerContentType(t *testing.T) {
	store, err := storage.New(":memory:")
	if err != nil {
		t.Fatalf("failed to create storage: %v", err)
	}
	defer store.Close()

	handler := readyHandler(store)
	req := httptest.NewRequest(http.MethodGet, "/ready", nil)
	w := httptest.NewRecorder()

	handler(w, req)

	ct := w.Header().Get("Content-Type")
	if ct != "application/json" {
		t.Errorf("expected Content-Type application/json, got %s", ct)
	}
}

// TestReadyHandlerResponseBody validates response structure
func TestReadyHandlerResponseBody(t *testing.T) {
	store, err := storage.New(":memory:")
	if err != nil {
		t.Fatalf("failed to create storage: %v", err)
	}
	defer store.Close()

	handler := readyHandler(store)
	req := httptest.NewRequest(http.MethodGet, "/ready", nil)
	w := httptest.NewRecorder()

	handler(w, req)

	body := w.Body.String()
	expectedBody := `{"status":"ok"}`
	if body != expectedBody {
		t.Errorf("expected body %s, got %s", expectedBody, body)
	}
}

// TestHealthHandlerResponseBody validates response structure
func TestHealthHandlerResponseBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	w := httptest.NewRecorder()

	healthHandler(w, req)

	body := w.Body.String()
	expectedBody := `{"status":"ok"}`
	if body != expectedBody {
		t.Errorf("expected body %s, got %s", expectedBody, body)
	}
}

// TestReadyHandlerErrorResponseFormat validates error response structure
func TestReadyHandlerErrorResponseFormat(t *testing.T) {
	store, err := storage.New(":memory:")
	if err != nil {
		t.Fatalf("failed to create storage: %v", err)
	}
	store.Close()

	handler := readyHandler(store)
	req := httptest.NewRequest(http.MethodGet, "/ready", nil)
	w := httptest.NewRecorder()

	handler(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("expected status 503, got %d", w.Code)
	}

	body := w.Body.String()
	if !strings.Contains(body, `"status":"not_ready"`) {
		t.Errorf("expected not_ready status in response, got %s", body)
	}
	if !strings.Contains(body, `"error":"database unavailable"`) {
		t.Errorf("expected error message in response, got %s", body)
	}
}

// TestReadyHandlerStatusOKResponse validates successful response
func TestReadyHandlerStatusOKResponse(t *testing.T) {
	store, err := storage.New(":memory:")
	if err != nil {
		t.Fatalf("failed to create storage: %v", err)
	}
	defer store.Close()

	handler := readyHandler(store)
	req := httptest.NewRequest(http.MethodGet, "/ready", nil)
	w := httptest.NewRecorder()

	handler(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}
}

// TestInitializeComponentsRouterSetup validates that the main router is properly configured
func TestInitializeComponentsRouterSetup(t *testing.T) {

	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	components, err := initializeComponents(cfg)
	if err != nil {
		t.Fatalf("failed to initialize components: %v", err)
	}
	defer components.store.Close()

	// Verify the main router can handle health endpoint
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	w := httptest.NewRecorder()
	components.mainRouter.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected health endpoint to return 200, got %d", w.Code)
	}
}

// TestInitializeComponentsReadyEndpoint validates that ready endpoint works
func TestInitializeComponentsReadyEndpoint(t *testing.T) {

	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	components, err := initializeComponents(cfg)
	if err != nil {
		t.Fatalf("failed to initialize components: %v", err)
	}
	defer components.store.Close()

	// Verify the main router can handle ready endpoint
	req := httptest.NewRequest(http.MethodGet, "/ready", nil)
	w := httptest.NewRecorder()
	components.mainRouter.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected ready endpoint to return 200, got %d", w.Code)
	}
}

// TestInitializeComponentsStorageCreated validates storage is created and working
func TestInitializeComponentsStorageCreated(t *testing.T) {

	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	components, err := initializeComponents(cfg)
	if err != nil {
		t.Fatalf("failed to initialize components: %v", err)
	}
	defer components.store.Close()

	// Verify storage works
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, storageErr := components.store.ListTokens(ctx)
	// ListTokens should succeed even if no tokens exist
	if storageErr != nil {
		t.Errorf("storage should be accessible, got error: %v", storageErr)
	}
}

// TestRunConfigLoadErrorHandling tests that run() handles config load errors
func TestRunWithInvalidDatabasePath(t *testing.T) {
	t.Setenv("DATABASE_PATH", "/nonexistent/path/that/does/not/exist/db.sqlite")
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("BUNNY_API_KEY", "test-key")
	err := run(net.Listen)
	if err == nil {
		t.Fatal("run() should return error with invalid database path")
	}
	if !strings.Contains(err.Error(), "storage initialization failed") {
		t.Errorf("error should mention storage initialization failure, got: %v", err)
	}
}

// TestInitializeComponentsErrorDoesNotLeakResources tests that failed initialization cleans up
func TestInitializeComponentsErrorHandling(t *testing.T) {
	t.Setenv("DATABASE_PATH", "/invalid/path/proxy.db")
	t.Setenv("LOG_LEVEL", "info")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	_, err = initializeComponents(cfg)
	if err == nil {
		t.Fatal("initializeComponents should fail with invalid data path")
	}

	// Verify the error message is informative
	if !strings.Contains(err.Error(), "storage initialization failed") {
		t.Errorf("error message should be clear, got: %v", err)
	}
}

// TestReadyHandlerDatabaseConnectivity tests ready handler properly checks database
func TestReadyHandlerDatabaseConnectivity(t *testing.T) {
	store, err := storage.New(":memory:")
	if err != nil {
		t.Fatalf("failed to create storage: %v", err)
	}
	defer store.Close()

	handler := readyHandler(store)
	req := httptest.NewRequest(http.MethodGet, "/ready", nil)
	w := httptest.NewRecorder()

	handler(w, req)

	// When database is accessible, should return 200
	if w.Code != http.StatusOK {
		t.Errorf("expected 200 when database accessible, got %d", w.Code)
	}

	// Response should indicate OK status
	if !strings.Contains(w.Body.String(), `"status":"ok"`) {
		t.Errorf("response should contain ok status, got: %s", w.Body.String())
	}
}

// TestHealthHandlerIsAlwaysOK tests that health handler always returns OK
func TestHealthHandlerIsAlwaysOK(t *testing.T) {
	for i := range 5 {
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		w := httptest.NewRecorder()

		healthHandler(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("health handler should always return 200, iteration %d got %d", i, w.Code)
		}
	}
}

// TestReadyHandlerMultipleCalls tests ready handler can be called multiple times
func TestReadyHandlerMultipleCalls(t *testing.T) {
	store, err := storage.New(":memory:")
	if err != nil {
		t.Fatalf("failed to create storage: %v", err)
	}
	defer store.Close()

	handler := readyHandler(store)

	for i := range 3 {
		req := httptest.NewRequest(http.MethodGet, "/ready", nil)
		w := httptest.NewRecorder()

		handler(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("call %d: expected 200, got %d", i, w.Code)
		}
	}
}

// TestCreateServer tests that the server is created with correct configuration
func TestCreateServer(t *testing.T) {
	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("LISTEN_ADDR", ":8080")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	server := createServer(cfg, handler)

	if server == nil {
		t.Fatal("server should not be nil")
		return
	}

	if server.Addr != ":8080" {
		t.Errorf("expected server address :8080, got %s", server.Addr)
	}

	if server.Handler == nil {
		t.Error("server handler should not be nil")
	}

	if server.ReadTimeout != 15*time.Second {
		t.Errorf("expected read timeout 15s, got %v", server.ReadTimeout)
	}

	if server.WriteTimeout != 40*time.Second {
		t.Errorf("expected write timeout 40s, got %v", server.WriteTimeout)
	}

	if server.IdleTimeout != 60*time.Second {
		t.Errorf("expected idle timeout 60s, got %v", server.IdleTimeout)
	}
}

// TestCreateServerWithDifferentPorts tests server creation with different ports
func TestCreateServerWithDifferentPorts(t *testing.T) {
	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("LISTEN_ADDR", ":9000")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	server := createServer(cfg, handler)

	if server.Addr != ":9000" {
		t.Errorf("expected server address :9000, got %s", server.Addr)
	}
}

// TestServerWithReadyAndHealthEndpoints tests that both endpoints are properly mounted
func TestServerWithReadyAndHealthEndpoints(t *testing.T) {

	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	components, err := initializeComponents(cfg)
	if err != nil {
		t.Fatalf("failed to initialize components: %v", err)
	}
	defer components.store.Close()

	// Test health endpoint
	healthReq := httptest.NewRequest(http.MethodGet, "/health", nil)
	healthW := httptest.NewRecorder()
	components.mainRouter.ServeHTTP(healthW, healthReq)

	if healthW.Code != http.StatusOK {
		t.Errorf("health endpoint failed: expected 200, got %d", healthW.Code)
	}

	// Test ready endpoint
	readyReq := httptest.NewRequest(http.MethodGet, "/ready", nil)
	readyW := httptest.NewRecorder()
	components.mainRouter.ServeHTTP(readyW, readyReq)

	if readyW.Code != http.StatusOK {
		t.Errorf("ready endpoint failed: expected 200, got %d", readyW.Code)
	}
}

// TestHealthHandlerResponseHeaders validates response headers are correct
func TestHealthHandlerResponseHeaders(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	w := httptest.NewRecorder()

	healthHandler(w, req)

	contentType := w.Header().Get("Content-Type")
	if contentType != "application/json" {
		t.Errorf("expected Content-Type application/json, got %s", contentType)
	}

	// Verify no other unexpected headers
	if w.Header().Get("Content-Length") != "" && w.Header().Get("Content-Length") != "15" {
		t.Errorf("unexpected Content-Length header: %s", w.Header().Get("Content-Length"))
	}
}

// TestReadyHandlerResponseHeaders validates response headers are correct
func TestReadyHandlerResponseHeaders(t *testing.T) {
	store, err := storage.New(":memory:")
	if err != nil {
		t.Fatalf("failed to create storage: %v", err)
	}
	defer store.Close()

	handler := readyHandler(store)
	req := httptest.NewRequest(http.MethodGet, "/ready", nil)
	w := httptest.NewRecorder()

	handler(w, req)

	contentType := w.Header().Get("Content-Type")
	if contentType != "application/json" {
		t.Errorf("expected Content-Type application/json, got %s", contentType)
	}
}

// TestCreateServerHandlerIsSet tests that server handler is properly assigned
func TestCreateServerHandlerIsSet(t *testing.T) {

	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("LISTEN_ADDR", "8080")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	components, err := initializeComponents(cfg)
	if err != nil {
		t.Fatalf("failed to initialize components: %v", err)
	}
	defer components.store.Close()

	server := createServer(cfg, components.mainRouter)

	if server.Handler != components.mainRouter {
		t.Error("server handler should be the main router")
	}
}

// TestCreateServerTimeouts verifies timeout values are correctly set
func TestCreateServerTimeouts(t *testing.T) {

	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("LISTEN_ADDR", "8080")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	server := createServer(cfg, handler)

	// Verify all timeouts are set to expected values
	timeouts := []struct {
		name     string
		actual   time.Duration
		expected time.Duration
	}{
		{"ReadTimeout", server.ReadTimeout, 15 * time.Second},
		{"WriteTimeout", server.WriteTimeout, 40 * time.Second},
		{"IdleTimeout", server.IdleTimeout, 60 * time.Second},
	}

	for _, tc := range timeouts {
		if tc.actual != tc.expected {
			t.Errorf("%s: expected %v, got %v", tc.name, tc.expected, tc.actual)
		}
	}
}

// TestCreateServerIsServerInitialized tests that createServer initializes all fields
func TestCreateServerIsServerInitialized(t *testing.T) {

	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("LISTEN_ADDR", "8080")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	server := createServer(cfg, handler)

	// Verify all fields are set
	if server.Addr == "" {
		t.Error("server Addr should not be empty")
	}
	if server.Handler == nil {
		t.Error("server Handler should not be nil")
	}
	if server.ReadTimeout == 0 {
		t.Error("server ReadTimeout should not be 0")
	}
	if server.WriteTimeout == 0 {
		t.Error("server WriteTimeout should not be 0")
	}
	if server.IdleTimeout == 0 {
		t.Error("server IdleTimeout should not be 0")
	}
}

// TestRunCompleteFlow tests the full run() function with all components
func TestRunCompleteFlow(t *testing.T) {

	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("LISTEN_ADDR", "0")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	// Initialize components
	components, err := initializeComponents(cfg)
	if err != nil {
		t.Fatalf("failed to initialize components: %v", err)
	}
	defer components.store.Close()

	// Verify we can make HTTP requests to the handlers
	if components.mainRouter == nil {
		t.Fatal("mainRouter should not be nil")
	}

	// Test health endpoint
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	w := httptest.NewRecorder()
	components.mainRouter.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected health status 200, got %d", w.Code)
	}

	// Test ready endpoint
	req = httptest.NewRequest(http.MethodGet, "/ready", nil)
	w = httptest.NewRecorder()
	components.mainRouter.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected ready status 200, got %d", w.Code)
	}
}

// TestConfigLoadsWithDefaults tests that config loads successfully with all defaults
func TestConfigLoadsWithDefaults(t *testing.T) {
	t.Setenv("DATABASE_PATH", "")
	t.Setenv("LOG_LEVEL", "")
	t.Setenv("LISTEN_ADDR", "")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("expected config load to succeed with defaults, got error: %v", err)
	}

	// Verify defaults are applied
	if cfg.LogLevel != "info" {
		t.Errorf("expected default LOG_LEVEL 'info', got %q", cfg.LogLevel)
	}
	if cfg.ListenAddr != ":8080" {
		t.Errorf("expected default LISTEN_ADDR ':8080', got %q", cfg.ListenAddr)
	}
	if cfg.DatabasePath != "/data/proxy.db" {
		t.Errorf("expected default DATABASE_PATH '/data/proxy.db', got %q", cfg.DatabasePath)
	}
}

// TestHealthHandlerAlwaysSucceeds tests that health endpoint is always OK
func TestHealthHandlerAlwaysReturnsOK(t *testing.T) {
	for i := range 10 {
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		w := httptest.NewRecorder()

		healthHandler(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("iteration %d: expected status 200, got %d", i, w.Code)
		}
	}
}

// TestReadyHandlerMultipleRequestsConsistency tests that ready endpoint behaves consistently
func TestReadyHandlerMultipleRequestsConsistency(t *testing.T) {
	store, err := storage.New(":memory:")
	if err != nil {
		t.Fatalf("failed to create test storage: %v", err)
	}
	defer store.Close()

	handler := readyHandler(store)

	for i := range 5 {
		req := httptest.NewRequest(http.MethodGet, "/ready", nil)
		w := httptest.NewRecorder()

		handler(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("iteration %d: expected status 200, got %d", i, w.Code)
		}
	}
}

// TestRunWithHealthEndpoint tests that the server correctly exposes the health endpoint
func TestRunWithHealthEndpoint(t *testing.T) {
	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("LISTEN_ADDR", ":0")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	components, err := initializeComponents(cfg)
	if err != nil {
		t.Fatalf("failed to initialize components: %v", err)
	}
	defer components.store.Close()

	// Create server with components
	server := createServer(cfg, components.mainRouter)

	// Verify all components are properly initialized for routing
	if components.mainRouter == nil {
		t.Error("main router should not be nil")
	}
	if components.store == nil {
		t.Error("store should not be nil")
	}

	// Test health endpoint directly
	healthReq := httptest.NewRequest("GET", "/health", nil)
	healthRec := httptest.NewRecorder()
	components.mainRouter.ServeHTTP(healthRec, healthReq)

	if healthRec.Code != http.StatusOK {
		t.Errorf("expected health endpoint to return 200, got %d", healthRec.Code)
	}

	// Test ready endpoint directly
	readyReq := httptest.NewRequest("GET", "/ready", nil)
	readyRec := httptest.NewRecorder()
	components.mainRouter.ServeHTTP(readyRec, readyReq)

	if readyRec.Code != http.StatusOK {
		t.Errorf("expected ready endpoint to return 200, got %d", readyRec.Code)
	}

	// Verify server address format
	expectedPrefix := ":"
	if !strings.HasPrefix(server.Addr, expectedPrefix) {
		t.Errorf("expected server address to start with ':', got %s", server.Addr)
	}
}

// TestRunInitializeComponentsWithInvalidLogLevel tests that initializeComponents fails with invalid log level
func TestRunInitializeComponentsWithInvalidLogLevel(t *testing.T) {
	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "invalid_level")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config load should succeed: %v", err)
	}

	_, err = initializeComponents(cfg)
	if err == nil {
		t.Error("expected initializeComponents to fail with invalid log level")
	}
	if !strings.Contains(err.Error(), "invalid log level") {
		t.Errorf("expected 'invalid log level' error, got: %v", err)
	}
}

// TestCreateServerAddrFormatting tests correct address formatting
func TestCreateServerAddrFormatting(t *testing.T) {
	tests := []struct {
		addr     string
		expected string
	}{
		{":8080", ":8080"},
		{":3000", ":3000"},
		{"0.0.0.0:9090", "0.0.0.0:9090"},
	}

	for _, tt := range tests {
		t.Run(tt.addr, func(t *testing.T) {
			t.Setenv("DATABASE_PATH", ":memory:")
			t.Setenv("LOG_LEVEL", "info")
			t.Setenv("LISTEN_ADDR", tt.addr)
			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("config load failed: %v", err)
			}

			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
			server := createServer(cfg, handler)

			if server.Addr != tt.expected {
				t.Errorf("expected address %s, got %s", tt.expected, server.Addr)
			}
		})
	}
}

func TestRunInitializeComponentsInvalidLogLevel(t *testing.T) {

	t.Setenv("LOG_LEVEL", "INVALID_LEVEL")
	t.Setenv("BUNNY_API_KEY", "test-key")
	err := run(net.Listen)

	// Expect an error containing "invalid log level"
	if err == nil {
		t.Fatal("expected error from run() with invalid LOG_LEVEL, got nil")
	}

	if !strings.Contains(err.Error(), "invalid log level") {
		t.Errorf("expected error containing 'invalid log level', got: %v", err)
	}
}

// TestDoHealthCheckSuccess tests that doHealthCheck returns 0 when server returns 200 OK
func TestDoHealthCheckSuccess(t *testing.T) {
	// Create a test server that returns 200 OK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer server.Close()

	result := doHealthCheck(server.URL)
	if result != 0 {
		t.Errorf("expected doHealthCheck to return 0 for successful response, got %d", result)
	}
}

// TestDoHealthCheckNon200Status tests that doHealthCheck returns 1 when server returns non-200 status
func TestDoHealthCheckNon200Status(t *testing.T) {
	// Create a test server that returns 503 Service Unavailable
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"status":"not_ready"}`))
	}))
	defer server.Close()

	result := doHealthCheck(server.URL)
	if result != 1 {
		t.Errorf("expected doHealthCheck to return 1 for non-200 response, got %d", result)
	}
}

// TestDoHealthCheckConnectionError tests that doHealthCheck returns 1 when connection fails
func TestDoHealthCheckConnectionError(t *testing.T) {
	// Use an invalid URL that will fail to connect
	result := doHealthCheck("http://localhost:99999/health")
	if result != 1 {
		t.Errorf("expected doHealthCheck to return 1 for connection error, got %d", result)
	}
}

// TestDoHealthCheck404Status tests that doHealthCheck returns 1 when server returns 404
func TestDoHealthCheck404Status(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	result := doHealthCheck(server.URL)
	if result != 1 {
		t.Errorf("expected doHealthCheck to return 1 for 404 response, got %d", result)
	}
}

// TestDoHealthCheck500Status tests that doHealthCheck returns 1 when server returns 500
func TestDoHealthCheck500Status(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	result := doHealthCheck(server.URL)
	if result != 1 {
		t.Errorf("expected doHealthCheck to return 1 for 500 response, got %d", result)
	}
}

// TestRunHealthCheckUsesCorrectURL tests that runHealthCheck calls /health on
// the port in LISTEN_ADDR.
func TestRunHealthCheckUsesCorrectURL(t *testing.T) {
	var path atomic.Value
	var broken atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		path.Store(r.URL.Path)
		if broken.Load() {
			panic(http.ErrAbortHandler) // closes the connection without an answer
		}
	}))
	defer server.Close()
	t.Setenv("LISTEN_ADDR", server.Listener.Addr().String())
	if result := runHealthCheck(); result != 0 || path.Load() != "/health" {
		t.Errorf("runHealthCheck = %d after a request for %v, want 0 after /health", result, path.Load())
	}

	broken.Store(true)
	if result := runHealthCheck(); result != 1 {
		t.Errorf("expected runHealthCheck to return 1 when the server does not answer, got %d", result)
	}
}

// TestMainRouterDoesNotHaveMetricsEndpoint verifies that /metrics is not on the main router
func TestMainRouterDoesNotHaveMetricsEndpoint(t *testing.T) {

	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	components, err := initializeComponents(cfg)
	if err != nil {
		t.Fatalf("failed to initialize components: %v", err)
	}
	defer components.store.Close()

	// Test that /metrics is NOT accessible as a public endpoint on the main router
	// (requests to /metrics will be routed to the proxy and require authentication)
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	components.mainRouter.ServeHTTP(w, req)

	// Should return 401 (unauthorized) since request is routed to auth-protected proxy
	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected /metrics on main router to require auth (401), got %d", w.Code)
	}
}

// TestMetricsRouterHasMetricsEndpoint verifies that /metrics is accessible on the metrics router
func TestMetricsRouterHasMetricsEndpoint(t *testing.T) {

	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	components, err := initializeComponents(cfg)
	if err != nil {
		t.Fatalf("failed to initialize components: %v", err)
	}
	defer components.store.Close()

	// Test that /metrics IS accessible on the metrics router without authentication
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	components.metricsRouter.ServeHTTP(w, req)

	// Should return 200 (success) since /metrics should be on metrics router
	if w.Code != http.StatusOK {
		t.Errorf("expected /metrics on metrics router to return 200, got %d", w.Code)
	}
}

// TestMetricsListenAddrDefaultValue verifies that metrics listen address defaults to localhost:9090
func TestMetricsListenAddrDefaultValue(t *testing.T) {

	t.Setenv("METRICS_LISTEN_ADDR", "")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	if cfg.MetricsListenAddr != "localhost:9090" {
		t.Errorf("expected default metrics address localhost:9090, got %s", cfg.MetricsListenAddr)
	}
}

// TestMetricsListenAddrCustomValue verifies that metrics listen address can be customized
func TestMetricsListenAddrCustomValue(t *testing.T) {
	t.Setenv("METRICS_LISTEN_ADDR", "127.0.0.1:8888")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	if cfg.MetricsListenAddr != "127.0.0.1:8888" {
		t.Errorf("expected custom metrics address 127.0.0.1:8888, got %s", cfg.MetricsListenAddr)
	}
}

// TestCreateMetricsServer verifies metrics server is created correctly
func TestCreateMetricsServer(t *testing.T) {

	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("METRICS_LISTEN_ADDR", "localhost:8888")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	server := createMetricsServer(cfg, handler)

	if server == nil {
		t.Fatal("metrics server should not be nil")
	}

	if server.Addr != "localhost:8888" {
		t.Errorf("expected metrics server address localhost:8888, got %s", server.Addr)
	}

	if server.Handler == nil {
		t.Error("metrics server handler should not be nil")
	}

	if server.ReadTimeout != 15*time.Second {
		t.Errorf("expected read timeout 15s, got %v", server.ReadTimeout)
	}

	if server.WriteTimeout != 15*time.Second {
		t.Errorf("expected write timeout 15s, got %v", server.WriteTimeout)
	}

	if server.IdleTimeout != 60*time.Second {
		t.Errorf("expected idle timeout 60s, got %v", server.IdleTimeout)
	}
}

// TestInitializeComponentsMetricsRouter verifies metrics router is created
func TestInitializeComponentsMetricsRouter(t *testing.T) {

	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	components, err := initializeComponents(cfg)
	if err != nil {
		t.Fatalf("failed to initialize components: %v", err)
	}
	defer components.store.Close()

	if components.metricsRouter == nil {
		t.Error("metrics router should not be nil")
	}

	// Verify metrics router is a valid http.Handler
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	components.metricsRouter.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected /metrics to return 200, got %d", w.Code)
	}
}

// TestCreateMetricsServerWithDifferentAddresses tests metrics server with various addresses
func TestCreateMetricsServerWithDifferentAddresses(t *testing.T) {

	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	testCases := []string{
		"localhost:9090",
		"127.0.0.1:8888",
		":0",
	}

	for _, addr := range testCases {
		t.Run(addr, func(t *testing.T) {
			cfg := &config.Config{
				MetricsListenAddr: addr,
			}

			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
			server := createMetricsServer(cfg, handler)

			if server == nil {
				t.Fatal("server should not be nil")
			}
			if server.Addr != addr {
				t.Errorf("expected address %s, got %s", addr, server.Addr)
			}
		})
	}
}

// TestCreateMetricsServerPreservesTimeout tests metrics server timeout configuration
func TestCreateMetricsServerPreservesTimeout(t *testing.T) {

	cfg := &config.Config{
		MetricsListenAddr: ":9090",
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	server := createMetricsServer(cfg, handler)

	// Verify timeout values match main server
	if server.ReadTimeout != 15*time.Second {
		t.Errorf("expected ReadTimeout 15s, got %v", server.ReadTimeout)
	}
	if server.WriteTimeout != 15*time.Second {
		t.Errorf("expected WriteTimeout 15s, got %v", server.WriteTimeout)
	}
	if server.IdleTimeout != 60*time.Second {
		t.Errorf("expected IdleTimeout 60s, got %v", server.IdleTimeout)
	}
}

// TestInitializeComponentsProducesValidMetricsHandler tests metrics handler works
func TestInitializeComponentsProducesValidMetricsHandler(t *testing.T) {

	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}

	components, err := initializeComponents(cfg)
	if err != nil {
		t.Fatalf("failed to initialize components: %v", err)
	}
	defer components.store.Close()

	// Test that metrics handler returns valid response
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	components.metricsRouter.ServeHTTP(w, req)

	// Should return 200 OK with Prometheus format
	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}

	// Should have Content-Type header for Prometheus
	contentType := w.Header().Get("Content-Type")
	if contentType == "" {
		t.Error("expected Content-Type header in response")
	}

	// Should have body with metrics data
	if w.Body.Len() == 0 {
		t.Error("expected metrics data in response body")
	}
}

// TestHealthCheckURL verifies that the health check targets the port from
// LISTEN_ADDR and always connects to localhost (issue #402).
func TestHealthCheckURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		listenAddr string
		want       string
	}{
		{"", "http://localhost:8080/health"},
		{":8080", "http://localhost:8080/health"},
		{":9090", "http://localhost:9090/health"},
		{"0.0.0.0:3000", "http://localhost:3000/health"},
		{"127.0.0.1:4000", "http://localhost:4000/health"},
		{"[::]:5000", "http://localhost:5000/health"},
		{"7000", "http://localhost:7000/health"},
	}
	for _, tt := range tests {
		t.Run(tt.listenAddr, func(t *testing.T) {
			t.Parallel()
			if got := healthCheckURL(tt.listenAddr); got != tt.want {
				t.Errorf("healthCheckURL(%q) = %q, want %q", tt.listenAddr, got, tt.want)
			}
		})
	}
}

// TestRunHealthCheckReadsListenAddr verifies that runHealthCheck uses the
// port from LISTEN_ADDR: it succeeds against a server on a random port.
func TestRunHealthCheckReadsListenAddr(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("unexpected listener address: %v", err)
	}
	t.Setenv("LISTEN_ADDR", ":"+port)

	if result := runHealthCheck(); result != 0 {
		t.Errorf("expected runHealthCheck to return 0 for a server on port %s, got %d", port, result)
	}
}

// TestMainRouterSetsSecurityHeaders verifies that the assembled main router
// adds the security headers to every kind of response: health, the DNS proxy
// and the admin API, including error responses (issue #398).
func TestMainRouterSetsSecurityHeaders(t *testing.T) {
	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "info")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}
	components, err := initializeComponents(cfg)
	if err != nil {
		t.Fatalf("failed to initialize components: %v", err)
	}
	defer components.store.Close()

	want := map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Cache-Control":          "no-store",
	}
	for _, path := range []string{"/health", "/dnszone", "/admin/api/whoami"} {
		t.Run(path, func(t *testing.T) {
			w := httptest.NewRecorder()
			components.mainRouter.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			for name, value := range want {
				if got := w.Header().Get(name); got != value {
					t.Errorf("%s %s = %q, want %q (status %d)", path, name, got, value, w.Code)
				}
			}
		})
	}
}

// startRun starts run() with the settings in the environment and returns its
// result. Both servers listen on a free port, whatever address they ask for;
// opened maps that address to the listener. The listeners accept connections
// when startRun returns, so a request needs no retry.
func startRun(t *testing.T) (opened map[string]net.Listener, result <-chan error) {
	t.Helper()
	type listener struct {
		address string
		net.Listener
	}
	listeners, done := make(chan listener, 2), make(chan error, 1)
	go func() {
		done <- run(func(network, address string) (net.Listener, error) {
			l, err := net.Listen(network, "127.0.0.1:0")
			if err == nil {
				listeners <- listener{address, l}
			}
			return l, err
		})
	}()
	opened = map[string]net.Listener{}
	for range 2 {
		select {
		case l := <-listeners:
			opened[l.address] = l.Listener
		case err := <-done:
			t.Fatalf("run ended before it listened: %v", err)
		}
	}
	return opened, done
}

// TestRun runs the real server: the proxy and the metrics each have their own
// address, and SIGTERM or SIGINT stops both and ends run without an error.
func TestRun(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) { testRun(t, sig) })
	}
}

func testRun(t *testing.T, sig syscall.Signal) {
	logs := captureStdout(t)
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	mock := mockbunny.New()
	defer mock.Close()
	t.Setenv("BUNNY_API_URL", mock.URL())
	t.Setenv("DATABASE_PATH", filepath.Join(t.TempDir(), "proxy.db"))
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("LISTEN_ADDR", "main.example:1")
	t.Setenv("METRICS_LISTEN_ADDR", "metrics.example:2")

	opened, result := startRun(t)
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	for _, tc := range []struct {
		address, path string
		wantStatus    int
	}{
		{"main.example:1", "/health", http.StatusOK},
		{"main.example:1", "/ready", http.StatusOK},
		{"main.example:1", "/metrics", http.StatusUnauthorized},
		{"metrics.example:2", "/metrics", http.StatusOK},
		{"metrics.example:2", "/health", http.StatusNotFound},
	} {
		listener := opened[tc.address]
		if listener == nil {
			t.Fatalf("nothing listens on %s, only on %v", tc.address, opened)
		}
		resp, err := client.Get("http://" + listener.Addr().String() + tc.path)
		if err != nil {
			t.Fatalf("GET %s%s: %v", tc.address, tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.wantStatus {
			t.Errorf("GET %s%s = %d, want %d", tc.address, tc.path, resp.StatusCode, tc.wantStatus)
		}
	}

	if err := syscall.Kill(os.Getpid(), sig); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Errorf("run after the signal: %v", err)
	}
	for address, listener := range opened {
		if err := listener.Close(); !errors.Is(err, net.ErrClosed) {
			t.Errorf("%s was still open after the shutdown (%v)", address, err)
		}
	}
	for _, want := range []string{"Received signal, shutting down", "Server shut down gracefully"} {
		if !strings.Contains(logs(), want) {
			t.Errorf("%q is not in the log: %s", want, logs())
		}
	}
}

// TestRun_ServerFails: when one of the servers stops by itself, run ends with
// an error that says which one, so that the process does not go on without it.
func TestRun_ServerFails(t *testing.T) {
	for address, want := range map[string]string{"main.example:1": "server error: ", "metrics.example:2": "metrics server error: "} {
		t.Run(address, func(t *testing.T) {
			t.Setenv("BUNNY_API_KEY", "test-key")
			t.Setenv("BUNNY_API_URL", "http://bunny.invalid")
			t.Setenv("DATABASE_PATH", ":memory:")
			t.Setenv("LISTEN_ADDR", "main.example:1")
			t.Setenv("METRICS_LISTEN_ADDR", "metrics.example:2")
			opened, result := startRun(t)
			for _, listener := range opened {
				defer listener.Close()
			}
			if err := opened[address].Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-result:
				if err == nil || !strings.HasPrefix(err.Error(), want) {
					t.Errorf("run = %v, want %q", err, want)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("run goes on without the server")
			}
		})
	}
}

// TestRun_AddressInUse: run ends with an error that says which of the two
// servers cannot listen.
func TestRun_AddressInUse(t *testing.T) {
	used, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer used.Close()
	for _, tc := range []struct{ setting, other, want string }{
		{"LISTEN_ADDR", "METRICS_LISTEN_ADDR", "server error: listen tcp"},
		{"METRICS_LISTEN_ADDR", "LISTEN_ADDR", "metrics server error: listen tcp"},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			t.Setenv("BUNNY_API_KEY", "test-key")
			t.Setenv("BUNNY_API_URL", "http://bunny.invalid")
			t.Setenv("DATABASE_PATH", ":memory:")
			t.Setenv(tc.setting, used.Addr().String())
			t.Setenv(tc.other, "127.0.0.1:0")
			var opened []net.Listener
			err := run(func(network, address string) (net.Listener, error) {
				l, err := net.Listen(network, address)
				if err == nil {
					opened = append(opened, l)
				}
				return l, err
			})
			if err == nil || !strings.HasPrefix(err.Error(), tc.want) || !errors.Is(err, syscall.EADDRINUSE) {
				t.Errorf("run = %v, want %q and address already in use", err, tc.want)
			}
			for _, l := range opened {
				if err := l.Close(); !errors.Is(err, net.ErrClosed) {
					t.Errorf("the other server's port is still open (%v)", err)
				}
			}
		})
	}
}
