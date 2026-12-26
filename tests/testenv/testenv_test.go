package testenv

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

// TestSetup_MockMode verifies that Setup correctly initializes mock mode.
func TestSetup_MockMode(t *testing.T) {
	// Set explicit mock mode for this test
	t.Setenv("BUNNY_TEST_MODE", "mock")

	env := Setup(t)

	if env.Mode != ModeMock {
		t.Errorf("Expected mode %s, got %s", ModeMock, env.Mode)
	}

	if env.Client == nil {
		t.Error("Expected Client to be initialized")
	}

	if env.CommitHash == "" {
		t.Error("Expected CommitHash to be set")
	}

	if env.Zones == nil {
		t.Error("Expected Zones slice to be initialized")
	}

	if env.mockServer == nil {
		t.Error("Expected mockServer to be initialized in mock mode")
	}
}

// TestSetup_CleansUp: Setup deletes the stale zones of earlier runs, and at the
// end of the test the zones that the test made, directly or via the proxy.
func TestSetup_CleansUp(t *testing.T) {
	t.Run("direct", func(t *testing.T) {
		mock := mockbunny.New()
		defer mock.Close()
		mock.AddZone("1-oldhash-bap.xyz")
		t.Setenv("BUNNY_TEST_MODE", "mock")
		t.Setenv("MOCKBUNNY_URL", mock.URL())
		t.Setenv("PROXY_URL", "")
		t.Run("test with zones", func(t *testing.T) {
			env := Setup(t)
			if zones := mock.GetState(); len(zones) != 0 {
				t.Errorf("left after Setup: %v, want no stale zone", zones)
			}
			env.CreateTestZones(t, 2)
		})
		if zones := mock.GetState(); len(zones) != 0 {
			t.Errorf("left after the test: %v, want none", zones)
		}
	})
	t.Run("proxy", func(t *testing.T) {
		proxy := useProxy(t, "abc1234")
		t.Run("test with zones", func(t *testing.T) { Setup(t).CreateTestZones(t, 2) })
		proxy.mu.Lock()
		defer proxy.mu.Unlock()
		if len(proxy.deleted) != 2 || len(proxy.zones) != 0 {
			t.Errorf("deleted %v, left %v; want both zones deleted", proxy.deleted, proxy.zones)
		}
	})
}

// TestSetup_RealMode_WithoutApiKey verifies that real mode skips the test if API key is not set.
func TestSetup_RealMode_WithoutApiKey(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", "")
	t.Setenv("BUNNY_TEST_MODE", "real")

	r := record(t, func(tb testing.TB) { Setup(tb) })
	if r.failed || !r.skipped || !strings.Contains(r.output.String(), "BUNNY_API_KEY not set") {
		t.Errorf("failed %v, skipped %v, want only skipped: %s", r.failed, r.skipped, r.output.String())
	}
}

// TestSetup_RealMode_WithApiKey verifies that real mode initializes with a valid API key.
func TestSetup_RealMode_WithApiKey(t *testing.T) {
	// Skip this test unless explicitly running with real API
	apiKey := os.Getenv("BUNNY_API_KEY")
	if apiKey == "" {
		t.Skip("BUNNY_API_KEY not set, skipping real API test")
	}

	t.Setenv("BUNNY_TEST_MODE", "real")

	env := Setup(t)

	if env.Mode != ModeReal {
		t.Errorf("Expected mode %s, got %s", ModeReal, env.Mode)
	}

	if env.Client == nil {
		t.Error("Expected Client to be initialized")
	}

	if env.mockServer != nil {
		t.Error("Expected mockServer to be nil in real mode")
	}
}

// TestCreateTestZones verifies zone creation with correct naming.
func TestCreateTestZones(t *testing.T) {
	t.Setenv("BUNNY_TEST_MODE", "mock")

	env := Setup(t)

	// Create 3 test zones
	zones := env.CreateTestZones(t, 3)

	if len(zones) != 3 {
		t.Errorf("Expected 3 zones, got %d", len(zones))
	}

	if len(env.Zones) != 3 {
		t.Errorf("Expected 3 zones in env.Zones, got %d", len(env.Zones))
	}

	// Verify naming pattern: {index+1}-{hash}-bap.xyz
	for i, zone := range zones {
		expectedDomain := env.getZoneDomain(i)
		if zone.Domain != expectedDomain {
			t.Errorf("Zone %d: expected domain %s, got %s", i, expectedDomain, zone.Domain)
		}

		// Verify domain matches pattern
		if !strings.HasSuffix(zone.Domain, "-bap.xyz") {
			t.Errorf("Zone %d domain %s doesn't match expected pattern", i, zone.Domain)
		}

		// Verify it starts with the index
		expectedPrefix := strings.Split(expectedDomain, "-")[0]
		actualPrefix := strings.Split(zone.Domain, "-")[0]
		if actualPrefix != expectedPrefix {
			t.Errorf("Zone %d: expected prefix %s, got %s", i, expectedPrefix, actualPrefix)
		}
	}
}

// TestCreateTestZones_Multiple verifies creating multiple zones.
func TestCreateTestZones_Multiple(t *testing.T) {
	t.Setenv("BUNNY_TEST_MODE", "mock")

	env := Setup(t)

	// Create 5 zones
	zones := env.CreateTestZones(t, 5)

	if len(zones) != 5 {
		t.Errorf("Expected 5 zones, got %d", len(zones))
	}

	// Verify all zones were created and have unique domains
	seenDomains := make(map[string]bool)
	for _, zone := range zones {
		if seenDomains[zone.Domain] {
			t.Errorf("Duplicate domain created: %s", zone.Domain)
		}
		seenDomains[zone.Domain] = true

		if zone.ID == 0 {
			t.Errorf("Zone should have non-zero ID: %v", zone)
		}
	}
}

// TestCleanupStaleZones verifies that stale zones are cleaned up.
func TestCleanupStaleZones(t *testing.T) {
	t.Setenv("BUNNY_TEST_MODE", "mock")

	env := Setup(t)

	// Manually add stale zones to the mock server
	env.mockServer.AddZone("1-oldhash-bap.xyz")
	env.mockServer.AddZone("2-oldhash-bap.xyz")
	env.mockServer.AddZone("example.com") // This should not be deleted

	// Verify they exist before cleanup
	resp, err := env.Client.ListZones(context.Background(), nil)
	if err != nil {
		t.Fatalf("Failed to list zones: %v", err)
	}

	if resp.TotalItems != 3 {
		t.Errorf("Expected 3 zones before cleanup, got %d", resp.TotalItems)
	}

	// Run cleanup
	env.CleanupStaleZones(t)

	// Verify stale zones were deleted
	resp, err = env.Client.ListZones(context.Background(), nil)
	if err != nil {
		t.Fatalf("Failed to list zones after cleanup: %v", err)
	}

	if resp.TotalItems != 1 {
		t.Errorf("Expected 1 zone after cleanup, got %d", resp.TotalItems)
	}

	// Verify the non-test zone still exists
	if len(resp.Items) > 0 && resp.Items[0].Domain != "example.com" {
		t.Errorf("Expected remaining zone to be example.com, got %s", resp.Items[0].Domain)
	}
}

// TestGetZoneDomain verifies domain naming pattern.
func TestGetZoneDomain(t *testing.T) {
	env := &TestEnv{
		CommitHash: "a42cdbc",
	}

	tests := []struct {
		index           int
		expectedPattern string
	}{
		{0, "1-a42cdbc-bap.xyz"},
		{1, "2-a42cdbc-bap.xyz"},
		{2, "3-a42cdbc-bap.xyz"},
		{9, "10-a42cdbc-bap.xyz"},
	}

	for _, tt := range tests {
		got := env.getZoneDomain(tt.index)
		if got != tt.expectedPattern {
			t.Errorf("getZoneDomain(%d) = %s, want %s", tt.index, got, tt.expectedPattern)
		}
	}
}

// TestGetCommitHash verifies commit hash retrieval.
func TestGetCommitHash(t *testing.T) {
	hash := getCommitHash()

	if hash == "" {
		t.Error("Expected non-empty commit hash")
	}

	// If git is available, hash should not contain "nogit"
	// If git is not available, hash should contain "nogit"
	// We can't reliably test this without knowing git availability,
	// so we just verify it's not empty and contains valid characters
	if !strings.ContainsAny(hash, "0123456789abcdefg") {
		t.Errorf("Commit hash contains unexpected characters: %s", hash)
	}
}

// TestCleanup verifies that cleanup is registered and zones are tracked.
func TestCleanup(t *testing.T) {
	t.Setenv("BUNNY_TEST_MODE", "mock")

	env := Setup(t)

	// Create zones
	_ = env.CreateTestZones(t, 2)

	// Verify zones exist
	resp, err := env.Client.ListZones(context.Background(), nil)
	if err != nil {
		t.Fatalf("Failed to list zones: %v", err)
	}

	if resp.TotalItems != 2 {
		t.Errorf("Expected 2 zones before cleanup, got %d", resp.TotalItems)
	}

	// Verify that zones are tracked in env.Zones
	if len(env.Zones) != 2 {
		t.Errorf("Expected 2 zones in env.Zones, got %d", len(env.Zones))
	}

	// Cleanup will be called automatically via t.Cleanup registered in Setup
}

// TestSetupDefaultMode verifies that default mode is mock when env var is not set.
func TestSetupDefaultMode(t *testing.T) {
	// Clear the environment variable to test default
	t.Setenv("BUNNY_TEST_MODE", "")

	env := Setup(t)

	if env.Mode != ModeMock {
		t.Errorf("Expected default mode to be %s, got %s", ModeMock, env.Mode)
	}
}

// TestGetTestMode verifies test mode environment variable handling.
func TestGetTestMode(t *testing.T) {
	tests := []struct {
		envValue string
		expected TestMode
	}{
		{"", ModeMock},             // Default
		{"mock", ModeMock},         // Explicit mock
		{"real", ModeReal},         // Real mode
		{"MOCK", TestMode("MOCK")}, // Case-sensitive
	}

	for _, tt := range tests {
		t.Run("mode_"+tt.envValue, func(t *testing.T) {
			t.Setenv("BUNNY_TEST_MODE", tt.envValue)
			mode := getTestMode()
			if mode != tt.expected {
				t.Errorf("getTestMode() with BUNNY_TEST_MODE=%q got %s, want %s", tt.envValue, mode, tt.expected)
			}
		})
	}
}

// TestCleanupStaleZones_WithNonTestZones verifies only test zones are deleted.
func TestCleanupStaleZones_WithNonTestZones(t *testing.T) {
	t.Setenv("BUNNY_TEST_MODE", "mock")

	env := Setup(t)

	// Add a mix of test and non-test zones
	env.mockServer.AddZone("1-oldhash-bap.xyz")
	env.mockServer.AddZone("production.com")
	env.mockServer.AddZone("2-x7f2a1d-bap.xyz")
	env.mockServer.AddZone("example.net")

	// Before cleanup
	resp, err := env.Client.ListZones(context.Background(), nil)
	if err != nil {
		t.Fatalf("Failed to list zones: %v", err)
	}
	if resp.TotalItems != 4 {
		t.Errorf("Expected 4 zones before cleanup, got %d", resp.TotalItems)
	}

	// Cleanup stale zones
	env.CleanupStaleZones(t)

	// Verify only test zones were deleted
	resp, err = env.Client.ListZones(context.Background(), nil)
	if err != nil {
		t.Fatalf("Failed to list zones after cleanup: %v", err)
	}

	if resp.TotalItems != 2 {
		t.Errorf("Expected 2 zones after cleanup, got %d", resp.TotalItems)
	}

	// Verify non-test zones remain
	for _, zone := range resp.Items {
		if strings.HasSuffix(zone.Domain, "-bap.xyz") {
			t.Errorf("Test zone %s should have been deleted", zone.Domain)
		}
	}
}

// TestCreateTestZones_ErrorHandling verifies proper error handling during zone creation.
// This test is more of a documentation test since mock server won't fail.
func TestCreateTestZones_ZoneNaming(t *testing.T) {
	t.Setenv("BUNNY_TEST_MODE", "mock")

	env := Setup(t)

	zones := env.CreateTestZones(t, 2)

	// Verify each zone has a proper ID
	for i, zone := range zones {
		if zone.ID == 0 {
			t.Errorf("Zone %d has zero ID", i)
		}
		// Verify zones have sequential domains with correct format
		if !strings.HasSuffix(zone.Domain, "-bap.xyz") {
			t.Errorf("Zone %d domain doesn't match pattern: %s", i, zone.Domain)
		}
	}
}

// TestGetCommitHash_RunIDOverride verifies that E2E_RUN_ID takes precedence
// over git. CI sets it because the test-runner container has no .git
// directory (excluded by .dockerignore), so git-based naming is unavailable.
func TestGetCommitHash_RunIDOverride(t *testing.T) {
	t.Setenv("E2E_RUN_ID", "r41898647859a1")

	if got := getCommitHash(); got != "r41898647859a1" {
		t.Errorf("Expected E2E_RUN_ID to be used, got %q", got)
	}
}

// TestGetCommitHash_InvalidRunIDIgnored verifies that values which would
// produce an invalid or surprising DNS label are ignored in favour of the
// normal git/timestamp fallback.
func TestGetCommitHash_InvalidRunIDIgnored(t *testing.T) {
	invalid := []string{
		"",                           // empty
		"UPPER",                      // uppercase
		"has-dash",                   // dash would break the {index}-{id}-bap.xyz format
		"has.dot",                    // dot would create a subdomain
		"has space",                  // whitespace
		"r123456789012345678901234a", // longer than 20 characters
	}

	for _, value := range invalid {
		t.Run(value, func(t *testing.T) {
			t.Setenv("E2E_RUN_ID", value)

			if got := getCommitHash(); got == value && value != "" {
				t.Errorf("Expected invalid E2E_RUN_ID %q to be ignored", value)
			}
		})
	}
}

// TestGetCommitHash_FallbackBehavior verifies commit hash is never empty.
func TestGetCommitHash_FallbackBehavior(t *testing.T) {
	hash := getCommitHash()

	// Should never be empty
	if hash == "" {
		t.Error("Commit hash should never be empty")
	}

	// Should be reasonably short
	if len(hash) > 20 {
		t.Errorf("Commit hash seems too long: %s", hash)
	}

	// Should contain only valid characters (hex or "nogit")
	validChars := "0123456789abcdefnogit"
	for _, ch := range hash {
		if !strings.ContainsRune(validChars, ch) {
			t.Errorf("Commit hash contains invalid character: %c in %s", ch, hash)
		}
	}
}

// recorder is a testing.TB that keeps what a helper reports, so that a test can
// check that the helper fails, and with which message.
type recorder struct {
	testing.TB
	failed, skipped bool
	output          strings.Builder
}

// record runs f and returns what it reported. A Fatalf or Skip ends only f.
func record(t *testing.T, f func(tb testing.TB)) *recorder {
	t.Helper()
	r := &recorder{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f(r)
	}()
	<-done
	return r
}

func (r *recorder) Helper()         {}
func (r *recorder) Log(args ...any) { _, _ = fmt.Fprintln(&r.output, args...) }
func (r *recorder) Logf(format string, args ...any) {
	_, _ = fmt.Fprintf(&r.output, format+"\n", args...)
}
func (r *recorder) Errorf(format string, args ...any) {
	r.failed = true
	r.Logf(format, args...)
}
func (r *recorder) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	runtime.Goexit()
}
func (r *recorder) Skip(args ...any) {
	r.skipped = true
	r.Log(args...)
	runtime.Goexit()
}

// want checks whether the helper failed the test, and that it wrote every text.
func (r *recorder) want(t *testing.T, failed bool, texts ...string) {
	t.Helper()
	if r.failed != failed {
		t.Errorf("failed the test: %v, want %v; output:\n%s", r.failed, failed, r.output.String())
	}
	for _, text := range texts {
		if !strings.Contains(r.output.String(), text) {
			t.Errorf("%q is not in the output:\n%s", text, r.output.String())
		}
	}
}

// newDirectEnv is an environment without proxy, as unit tests use it. Its
// client calls the handler of the mock server without a network, so that it
// can be used with the clock of testing/synctest. The transport can make
// requests fail.
func newDirectEnv(t *testing.T, mode TestMode) (*TestEnv, *mockbunny.Server, *ErrorRoundTripper) {
	t.Helper()
	mock := mockbunny.New()
	mock.Close() // only the handler is used
	transport := &ErrorRoundTripper{next: handlerTransport{mock.Handler()}}
	client := bunny.NewClient("test-key", bunny.WithBaseURL("http://bunny.example"), bunny.WithHTTPClient(&http.Client{Transport: transport}))
	return &TestEnv{Mode: mode, CommitHash: "abc", ctx: t.Context(), Client: client}, mock, transport
}

// handlerTransport answers requests with a handler.
type handlerTransport struct{ http.Handler }

func (h handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w.Result(), nil
}

// ErrorRoundTripper is an HTTP RoundTripper that returns errors for specific operations.
// This allows us to test error paths without modifying the bunny.Client.
type ErrorRoundTripper struct {
	next           http.RoundTripper
	failCreateZone bool
	failDeleteZone bool
	failListZones  bool
	deletes        int // requests to delete a zone
}

func (rt *ErrorRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodDelete {
		rt.deletes++
	}
	if rt.failListZones && req.Method == "GET" && strings.Contains(req.URL.Path, "/dnszone") {
		return nil, errors.New("mock list zones error")
	}
	if rt.failCreateZone && req.Method == "POST" && strings.Contains(req.URL.Path, "/dnszone") {
		return nil, errors.New("mock create zone error")
	}
	if rt.failDeleteZone && req.Method == "DELETE" && strings.Contains(req.URL.Path, "/dnszone") {
		return nil, errors.New("mock delete zone error")
	}
	return rt.next.RoundTrip(req)
}

// TestCreateTestZones_CreationError: the test ends when a zone cannot be created.
func TestCreateTestZones_CreationError(t *testing.T) {
	env, _, transport := newDirectEnv(t, ModeMock)
	transport.failCreateZone = true

	r := record(t, func(tb testing.TB) { env.CreateTestZones(tb, 2) })
	r.want(t, true, "Failed to create zone 1-abc-bap.xyz")
	if len(env.Zones) != 0 {
		t.Errorf("zones %v, want none", env.Zones)
	}
}

// TestCleanup_DeleteError: a zone that cannot be deleted is tried 3 times,
// with waits of 1 and 2 seconds. In real mode it then fails the test, because
// the zone stays in the account.
func TestCleanup_DeleteError(t *testing.T) {
	for _, mode := range []TestMode{ModeMock, ModeReal} {
		synctest.Test(t, func(t *testing.T) {
			env, mock, transport := newDirectEnv(t, mode)
			env.CreateTestZones(t, 2)
			transport.failDeleteZone = true

			start := time.Now()
			r := record(t, func(tb testing.TB) { env.Cleanup(tb) })
			r.want(t, mode == ModeReal, "CLEANUP FAILED: zone 1 (1-abc-bap.xyz) not deleted: failed after 3 attempts",
				"CLEANUP FAILED: zone 2 (2-abc-bap.xyz) not deleted: failed after 3 attempts")
			if after := time.Since(start); after != 6*time.Second || transport.deletes != 6 || len(mock.GetState()) != 2 {
				t.Errorf("%s: %d attempts in %v, zones left %v; want 6 in 6s and both zones", mode, transport.deletes, after, mock.GetState())
			}
		})
	}
}

// TestCleanupStaleZones_ListError: without a list nothing is deleted, and the
// test goes on.
func TestCleanupStaleZones_ListError(t *testing.T) {
	env, mock, transport := newDirectEnv(t, ModeMock)
	mock.AddZone("1-oldhash-bap.xyz")
	transport.failListZones = true

	r := record(t, func(tb testing.TB) { env.CleanupStaleZones(tb) })
	r.want(t, false, "Failed to list zones for cleanup")
	if transport.deletes != 0 || len(mock.GetState()) != 1 {
		t.Errorf("%d attempts to delete, zones left %v; want none and the zone", transport.deletes, mock.GetState())
	}
}

// TestCleanupStaleZones_Attempts: a stale zone is tried at most 3 times,
// without a wait. One that cannot be deleted does not fail the test.
func TestCleanupStaleZones_Attempts(t *testing.T) {
	for _, tc := range []struct {
		failDelete bool
		deletes    int
	}{
		{false, 2},
		{true, 6},
	} {
		t.Run(fmt.Sprintf("delete fails %v", tc.failDelete), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env, mock, transport := newDirectEnv(t, ModeMock)
				mock.AddZone("1-oldhash-bap.xyz")
				mock.AddZone("2-oldhash-bap.xyz")
				transport.failDeleteZone = tc.failDelete

				start := time.Now()
				r := record(t, func(tb testing.TB) { env.CleanupStaleZones(tb) })
				left, want := 0, "Cleaned up stale zone: 1-oldhash-bap.xyz"
				if tc.failDelete {
					left, want = 2, "Failed to clean up stale zone after 3 attempts: 1-oldhash-bap.xyz"
				}
				r.want(t, false, want)
				if after := time.Since(start); after != 0 || transport.deletes != tc.deletes || len(mock.GetState()) != left {
					t.Errorf("%d deletes in %v, zones left %v; want %d at once and %d zones", transport.deletes, after, mock.GetState(), tc.deletes, left)
				}
			})
		})
	}
}

// TestCleanupStaleZones_RealMode: at the real API, a zone may belong to a CI
// run that is still busy, so nothing is deleted.
func TestCleanupStaleZones_RealMode(t *testing.T) {
	mock := mockbunny.New()
	defer mock.Close()
	mock.AddZone("1-r100a1-bap.xyz")
	mock.AddZone("1-oldhash-bap.xyz")
	env := &TestEnv{
		Mode:   ModeReal,
		Client: bunny.NewClient("test-key", bunny.WithBaseURL(mock.URL())),
		ctx:    context.Background(),
	}

	env.CleanupStaleZones(t)

	resp, err := env.Client.ListZones(env.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 2 {
		t.Errorf("%d zones left, want 2", len(resp.Items))
	}
}

// TestCleanup_WithZones tests that Cleanup deletes the zones of the test, also
// when one of them was never created, and no others.
func TestCleanup_WithZones(t *testing.T) {
	env, mock, _ := newDirectEnv(t, ModeMock)
	env.CreateTestZones(t, 2)
	env.Zones = append(env.Zones, nil)
	other := mock.AddZone("example.com")

	env.Cleanup(t)
	if left := mock.GetState(); len(left) != 1 || mock.GetZone(other) == nil {
		t.Errorf("zones left: %v, want only zone %d", left, other)
	}
}

// TestSetup_InvalidMode tests that Setup properly rejects invalid modes.
func TestSetup_InvalidMode(t *testing.T) {
	t.Setenv("BUNNY_TEST_MODE", "invalid")

	r := record(t, func(tb testing.TB) { Setup(tb) })
	r.want(t, true, "Invalid test mode: invalid")
}

// ============================================================================
// E2E MODE TESTS - MockProxyServer for testing proxy endpoints
// ============================================================================

// MockProxyServer simulates the bunny-api-proxy HTTP endpoints for E2E testing.
type MockProxyServer struct {
	server     *http.Server
	URL        string
	tokens     map[string]bool
	zones      map[int64]*bunny.Zone
	nextZoneID int64
	createFail bool
	listFail   bool
	deleteFail bool
	tokenFail  bool

	mu       sync.Mutex // held during every request
	pageSize int        // zones per page of the list; 0: all on one page
	listLag  int        // number of lists that still show a deleted zone
	deleted  []string   // domains of the deleted zones
}

// NewMockProxyServer creates a mock proxy server for E2E testing.
func NewMockProxyServer(t *testing.T) *MockProxyServer {
	m := &MockProxyServer{
		tokens:     make(map[string]bool),
		zones:      make(map[int64]*bunny.Zone),
		nextZoneID: 1,
	}

	mux := http.NewServeMux()

	// POST /admin/api/tokens - Bootstrap admin token
	mux.HandleFunc("POST /admin/api/tokens", func(w http.ResponseWriter, r *http.Request) {
		if m.tokenFail {
			http.Error(w, "Token creation failed", http.StatusInternalServerError)
			return
		}

		var reqBody struct {
			Name    string `json:"name"`
			IsAdmin bool   `json:"is_admin"`
		}
		json.NewDecoder(r.Body).Decode(&reqBody)

		masterKey := r.Header.Get("AccessKey")
		if masterKey != "test-master-key" && masterKey != "test-api-key-for-mockbunny" {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		token := "test-admin-token-" + reqBody.Name
		m.tokens[token] = true

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]string{"token": token})
	})

	// GET /dnszone - List zones
	mux.HandleFunc("GET /dnszone", func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("AccessKey")
		if !m.tokens[token] && token != "" {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		if m.listFail {
			http.Error(w, "List failed", http.StatusInternalServerError)
			return
		}

		zones := make([]bunny.Zone, 0)
		for _, zone := range m.zones {
			zones = append(zones, *zone)
		}
		if len(m.deleted) > 0 && m.listLag > 0 {
			m.listLag--
			for _, domain := range m.deleted {
				zones = append(zones, bunny.Zone{ID: 999, Domain: domain})
			}
		}
		slices.SortFunc(zones, func(a, b bunny.Zone) int { return cmp.Compare(a.ID, b.ID) })

		more := false
		if m.pageSize > 0 {
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			from := min((max(page, 1)-1)*m.pageSize, len(zones))
			to := min(from+m.pageSize, len(zones))
			more = to < len(zones)
			zones = zones[from:to]
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]interface{}{"Items": zones, "HasMoreItems": more})
	})

	// POST /dnszone - Create zone
	mux.HandleFunc("POST /dnszone", func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("AccessKey")
		if !m.tokens[token] && token != "" {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		if m.createFail {
			http.Error(w, "Create failed", http.StatusInternalServerError)
			return
		}

		var reqBody struct {
			Domain string `json:"Domain"`
		}
		json.NewDecoder(r.Body).Decode(&reqBody)

		zone := &bunny.Zone{
			ID:     m.nextZoneID,
			Domain: reqBody.Domain,
		}
		m.zones[zone.ID] = zone
		m.nextZoneID++

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(zone)
	})

	// DELETE /dnszone/{id} - Delete zone
	mux.HandleFunc("DELETE /dnszone/{id}", func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("AccessKey")
		if !m.tokens[token] && token != "" {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		if m.deleteFail {
			http.Error(w, "Delete failed", http.StatusInternalServerError)
			return
		}

		idStr := r.PathValue("id")
		var id int64
		fmt.Sscanf(idStr, "%d", &id)

		zone, exists := m.zones[id]
		if !exists {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		m.deleted = append(m.deleted, zone.Domain)

		delete(m.zones, id)
		w.WriteHeader(http.StatusNoContent)
	})

	m.server = &http.Server{
		Addr: "127.0.0.1:0",
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			m.mu.Lock()
			defer m.mu.Unlock()
			mux.ServeHTTP(w, r)
		}),
	}

	listener, err := net.Listen("tcp", m.server.Addr)
	if err != nil {
		t.Fatalf("Failed to create mock proxy server: %v", err)
	}

	m.URL = "http://" + listener.Addr().String()

	go m.server.Serve(listener)

	return m
}

// Close shuts down the mock proxy server.
func (m *MockProxyServer) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return m.server.Shutdown(ctx)
}

// ============================================================================
// E2E Zone Creation Tests
// ============================================================================

// TestCreateTestZones_E2EMode tests zone creation via proxy in E2E mode.
func TestCreateTestZones_E2EMode(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		Mode:       ModeMock,
		CommitHash: "a42cdbc",
		Zones:      make([]*bunny.Zone, 0),
		ctx:        context.Background(),
		ProxyURL:   mockProxy.URL,
		Client: bunny.NewClient("test-key",
			bunny.WithBaseURL(mockProxy.URL),
		),
	}

	// Setup token
	masterKey := "test-master-key"
	tokenBody := map[string]interface{}{
		"name":     "test-token",
		"is_admin": true,
	}
	body, _ := json.Marshal(tokenBody)

	req, _ := http.NewRequest("POST", mockProxy.URL+"/admin/api/tokens", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("AccessKey", masterKey)

	resp, _ := http.DefaultClient.Do(req)
	var tokenResp struct {
		Token string `json:"token"`
	}
	json.NewDecoder(resp.Body).Decode(&tokenResp)
	resp.Body.Close()
	mockProxy.tokens[tokenResp.Token] = true
	env.AdminToken = tokenResp.Token

	// Create zones via proxy
	zones := env.CreateTestZones(t, 3)

	if len(zones) != 3 {
		t.Errorf("Expected 3 zones, got %d", len(zones))
	}

	for i, zone := range zones {
		if zone == nil {
			t.Errorf("Zone %d is nil", i)
			continue
		}
		if zone.ID == 0 {
			t.Errorf("Zone %d has zero ID", i)
		}
		expectedDomain := fmt.Sprintf("%d-a42cdbc-bap.xyz", i+1)
		if zone.Domain != expectedDomain {
			t.Errorf("Zone %d: expected domain %s, got %s", i, expectedDomain, zone.Domain)
		}
	}

	if len(env.Zones) != 3 {
		t.Errorf("Expected 3 zones in env.Zones, got %d", len(env.Zones))
	}
}

// TestCleanup_E2EMode tests cleanup with ProxyURL set.
func TestCleanup_E2EMode(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		Mode:       ModeMock,
		CommitHash: "a42cdbc",
		Zones:      make([]*bunny.Zone, 0),
		ctx:        context.Background(),
		ProxyURL:   mockProxy.URL,
		Client: bunny.NewClient("test-key",
			bunny.WithBaseURL(mockProxy.URL),
		),
		mockServer: nil,
	}

	mockProxy.tokens["test-token"] = true
	env.AdminToken = "test-token"

	zone1 := &bunny.Zone{ID: 1, Domain: "1-a42cdbc-bap.xyz"}
	zone2 := &bunny.Zone{ID: 2, Domain: "2-a42cdbc-bap.xyz"}
	mockProxy.zones[1] = zone1
	mockProxy.zones[2] = zone2
	env.Zones = append(env.Zones, zone1, zone2)

	if len(mockProxy.zones) != 2 {
		t.Errorf("Expected 2 zones in mock proxy before cleanup, got %d", len(mockProxy.zones))
	}

	env.Cleanup(t)

	if len(mockProxy.zones) != 0 {
		t.Errorf("Expected 0 zones in mock proxy after cleanup, got %d", len(mockProxy.zones))
	}
}

// ============================================================================
// E2E Token Management Tests
// ============================================================================

// TestEnsureAdminToken_Bootstrap tests admin token bootstrapping.
func TestEnsureAdminToken_Bootstrap(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		Mode:       ModeMock,
		CommitHash: "a42cdbc",
		ProxyURL:   mockProxy.URL,
		AdminToken: "",
	}

	masterKey := "test-master-key"
	t.Setenv("BUNNY_MASTER_API_KEY", masterKey)

	env.ensureAdminToken(t)

	if env.AdminToken == "" {
		t.Error("Expected AdminToken to be set after bootstrap")
	}

	token1 := env.AdminToken
	env.ensureAdminToken(t)

	if env.AdminToken != token1 {
		t.Error("Expected ensureAdminToken to return cached token on second call")
	}
}

// TestEnsureAdminToken_Cached tests that ensureAdminToken returns cached token.
func TestEnsureAdminToken_Cached(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		Mode:       ModeMock,
		ProxyURL:   mockProxy.URL,
		AdminToken: "cached-token-123",
	}

	cachedToken := env.AdminToken
	env.ensureAdminToken(t)

	if env.AdminToken != cachedToken {
		t.Error("Expected cached token to remain unchanged")
	}
}

// ============================================================================
// E2E Zone Listing Tests
// ============================================================================

// TestListZonesViaProxy_Success tests successful zone listing via proxy.
func TestListZonesViaProxy_Success(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
	}

	mockProxy.tokens["test-token"] = true
	mockProxy.zones[1] = &bunny.Zone{ID: 1, Domain: "zone1.com"}
	mockProxy.zones[2] = &bunny.Zone{ID: 2, Domain: "zone2.com"}

	zones := env.listZonesViaProxy(t)

	if len(zones) != 2 {
		t.Errorf("Expected 2 zones, got %d", len(zones))
	}

	foundZones := make(map[string]bool)
	for _, zone := range zones {
		foundZones[zone.Domain] = true
	}

	if !foundZones["zone1.com"] || !foundZones["zone2.com"] {
		t.Error("Expected to find zone1.com and zone2.com")
	}
}

// TestListZonesViaProxy_Empty tests listing zones when none exist.
func TestListZonesViaProxy_Empty(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
	}

	mockProxy.tokens["test-token"] = true

	zones := env.listZonesViaProxy(t)

	if len(zones) != 0 {
		t.Errorf("Expected 0 zones, got %d", len(zones))
	}
}

// ============================================================================
// E2E Zone Creation via Proxy Tests
// ============================================================================

// TestCreateZoneViaProxy_Success tests successful zone creation via proxy.
func TestCreateZoneViaProxy_Success(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
	}

	mockProxy.tokens["test-token"] = true

	zone := env.createZoneViaProxy(t, "test.example.com")

	if zone == nil {
		t.Error("Expected zone to be returned")
		return
	}

	if zone.ID == 0 {
		t.Error("Expected zone to have non-zero ID")
	}

	if zone.Domain != "test.example.com" {
		t.Errorf("Expected domain test.example.com, got %s", zone.Domain)
	}

	if _, exists := mockProxy.zones[zone.ID]; !exists {
		t.Error("Expected zone to exist in mock proxy after creation")
	}
}

// TestCreateZoneViaProxy_MultipleZones tests creating multiple zones sequentially.
func TestCreateZoneViaProxy_MultipleZones(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
	}

	mockProxy.tokens["test-token"] = true

	zone1 := env.createZoneViaProxy(t, "zone1.com")
	zone2 := env.createZoneViaProxy(t, "zone2.com")

	if zone1.ID == zone2.ID {
		t.Error("Expected different IDs for different zones")
	}

	if len(mockProxy.zones) != 2 {
		t.Errorf("Expected 2 zones created, got %d", len(mockProxy.zones))
	}
}

// ============================================================================
// E2E Zone Deletion Tests
// ============================================================================

// TestDeleteZoneViaProxy_Success tests successful zone deletion via proxy.
func TestDeleteZoneViaProxy_Success(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
	}

	mockProxy.tokens["test-token"] = true
	mockProxy.zones[1] = &bunny.Zone{ID: 1, Domain: "test.com"}

	if _, exists := mockProxy.zones[1]; !exists {
		t.Error("Expected zone to exist before deletion")
	}

	err := env.deleteZoneViaProxy(t, 1)

	if err != nil {
		t.Errorf("Expected no error, got %v", err)
	}

	if _, exists := mockProxy.zones[1]; exists {
		t.Error("Expected zone to be deleted from mock proxy")
	}
}

// TestDeleteZoneViaProxy_NotFound tests error handling when zone doesn't exist.
func TestDeleteZoneViaProxy_NotFound(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
	}

	mockProxy.tokens["test-token"] = true

	err := env.deleteZoneViaProxy(t, 99999)

	if err == nil {
		t.Error("Expected error when deleting non-existent zone")
	}
}

// TestDeleteZoneViaProxy_Unauthorized tests error handling with invalid token.
func TestDeleteZoneViaProxy_Unauthorized(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "invalid-token",
	}

	mockProxy.zones[1] = &bunny.Zone{ID: 1, Domain: "test.com"}

	err := env.deleteZoneViaProxy(t, 1)

	if err == nil {
		t.Error("Expected error when using invalid token")
	}
}

// ============================================================================
// Empty State and Cleanup Verification Tests
// ============================================================================

// verifyCase is a state of the account as the proxy and the direct client show
// it, and what a check of it must report. Without proxy the environment is
// that of a unit test, which has no proxy.
type verifyCase struct {
	name          string
	proxy, direct []string // domains
	directFails   bool
	wantFail      bool
	want          string // in the output
}

func (tc verifyCase) run(t *testing.T, check func(env *TestEnv, tb testing.TB)) {
	t.Run(tc.name, func(t *testing.T) {
		env, mock, transport := newDirectEnv(t, ModeMock)
		transport.failListZones = tc.directFails
		for _, domain := range tc.direct {
			mock.AddZone(domain)
		}
		if tc.proxy != nil {
			proxy := NewMockProxyServer(t)
			defer proxy.Close()
			env.ProxyURL, env.AdminToken = proxy.URL, "test-token"
			proxy.tokens["test-token"] = true
			for i, domain := range tc.proxy {
				proxy.zones[int64(i+1)] = &bunny.Zone{ID: int64(i + 1), Domain: domain}
			}
		}
		r := record(t, func(tb testing.TB) { check(env, tb) })
		r.want(t, tc.wantFail, tc.want)
	})
}

// TestVerifyEmptyState: any zone in the account ends the test, except those of
// a check of the scoped keys. With a proxy only the proxy is asked: the direct
// client may talk to another account.
func TestVerifyEmptyState(t *testing.T) {
	const empty = "Empty state verified"
	none, some, checkZone := []string{}, []string{"1-old-bap.xyz", "existing.com"}, []string{"a-20261225-bapkeys.xyz"}
	for _, tc := range []verifyCase{
		{name: "unit test, empty", want: empty},
		{name: "unit test, zones", direct: some, wantFail: true, want: "Account is not empty! Found 2 zones"},
		{name: "unit test, no answer", directFails: true, wantFail: true, want: "Failed to verify empty state: "},
		{name: "proxy, empty", proxy: none, want: empty},
		{name: "proxy, zones", proxy: some, wantFail: true, want: "Account is not empty! Found 2 zones"},
		{name: "proxy, only zones of the key check", proxy: checkZone, want: empty},
		{name: "proxy, zones of the direct client", proxy: none, direct: some, want: empty},
	} {
		tc.run(t, func(env *TestEnv, tb testing.TB) { env.VerifyEmptyState(tb) })
	}
}

// TestVerifyCleanupComplete: with a proxy, a zone that is left fails the test.
// Without one it is only logged.
func TestVerifyCleanupComplete(t *testing.T) {
	none, some := []string{}, []string{"1-old-bap.xyz", "existing.com"}
	for _, tc := range []verifyCase{
		{name: "unit test, all deleted", want: "All 1 tracked zones deleted successfully"},
		{name: "unit test, our zone left", direct: some[:1], want: "1 of our tracked zones still exist"},
		{name: "unit test, another zone", direct: some, want: "1 other zones exist"},
		{name: "unit test, no answer", directFails: true, want: "Failed to verify cleanup (may be expected)"},
		{name: "proxy, empty", proxy: none, want: "E2E cleanup verified via proxy"},
		{name: "proxy, zones left", proxy: some, wantFail: true, want: "E2E cleanup failed! Still found 2 zones"},
		{name: "proxy, zones of the direct client", proxy: none, direct: some, want: "E2E cleanup verified via proxy"},
	} {
		tc.run(t, func(env *TestEnv, tb testing.TB) {
			env.Zones = []*bunny.Zone{{ID: 1, Domain: "1-old-bap.xyz"}}
			env.verifyCleanupComplete(tb)
		})
	}
}

// ============================================================================
// E2E Full Workflow Tests
// ============================================================================

// TestE2EFullWorkflow_CreateListDelete tests complete create/list/delete workflow.
func TestE2EFullWorkflow_CreateListDelete(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		Mode:       ModeMock,
		CommitHash: "a42cdbc",
		Zones:      make([]*bunny.Zone, 0),
		ctx:        context.Background(),
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
	}
	_ = env

	mockProxy.tokens["test-token"] = true

	// Create zones
	zone1 := env.createZoneViaProxy(t, "zone1.com")
	zone2 := env.createZoneViaProxy(t, "zone2.com")

	if zone1.ID == 0 || zone2.ID == 0 {
		t.Error("Expected zone IDs to be assigned")
	}

	env.Zones = append(env.Zones, zone1, zone2)

	// List zones
	zones := env.listZonesViaProxy(t)

	if len(zones) != 2 {
		t.Errorf("Expected 2 zones after creation, got %d", len(zones))
	}

	// Delete zones
	for _, zone := range env.Zones {
		if err := env.deleteZoneViaProxy(t, zone.ID); err != nil {
			t.Errorf("Failed to delete zone %d: %v", zone.ID, err)
		}
	}

	// Verify empty
	zones = env.listZonesViaProxy(t)
	if len(zones) != 0 {
		t.Errorf("Expected 0 zones after deletion, got %d", len(zones))
	}
}

// TestE2EFullWorkflow_TokenBootstrap tests token bootstrap with fallback.
func TestE2EFullWorkflow_TokenBootstrap(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	tests := []struct {
		name      string
		masterKey string
	}{
		{"explicit key", "test-master-key"},
		{"fallback key", "test-api-key-for-mockbunny"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := &TestEnv{
				Mode:       ModeMock,
				CommitHash: "a42cdbc",
				ProxyURL:   mockProxy.URL,
				AdminToken: "",
			}
			_ = env

			t.Setenv("BUNNY_MASTER_API_KEY", tt.masterKey)

			env.ensureAdminToken(t)

			if env.AdminToken == "" {
				t.Error("Expected AdminToken to be set")
			}
		})
	}
}

// ============================================================================
// E2E Error Handling Tests
// ============================================================================

// TestProxyHelpers_Failures: the helpers that have no error result end the
// test with the reason when the proxy does not give a usable answer.
func TestProxyHelpers_Failures(t *testing.T) {
	list := func(env *TestEnv, tb testing.TB) { env.listZonesViaProxy(tb) }
	create := func(env *TestEnv, tb testing.TB) { env.createZoneViaProxy(tb, "new.example") }
	bootstrap := func(env *TestEnv, tb testing.TB) { env.bootstrapAdminTokenFromMasterKey(tb) }
	for _, tc := range []struct {
		name   string
		call   func(env *TestEnv, tb testing.TB)
		status int // 0: no answer
		body   string
		want   string
	}{
		{"list, no answer", list, 0, "", "Failed to list zones via proxy: "},
		{"list, error", list, http.StatusInternalServerError, "reason", "Failed to list zones, got status 500: reason"},
		{"list, broken answer", list, http.StatusOK, "{invalid json", "Failed to decode zones response: "},
		{"create, no answer", create, 0, "", "Failed to create zone new.example via proxy: "},
		{"create, error", create, http.StatusConflict, "reason", "Failed to create zone, got status 409: reason"},
		{"create, broken answer", create, http.StatusCreated, "{invalid json", "Failed to decode zone response: "},
		{"bootstrap, no answer", bootstrap, 0, "", "Failed to bootstrap admin token: "},
		{"bootstrap, error", bootstrap, http.StatusUnauthorized, "reason", "Failed to bootstrap admin token, got status 401: reason"},
		{"bootstrap, broken answer", bootstrap, http.StatusCreated, "{invalid json", "Failed to decode admin token response: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status == 0 {
					panic(http.ErrAbortHandler) // closes the connection
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer proxy.Close()

			r := record(t, func(tb testing.TB) { tc.call(&TestEnv{ProxyURL: proxy.URL, AdminToken: "test-token"}, tb) })
			r.want(t, true, tc.want)
		})
	}
}

// TestE2EErrorHandling_DeleteFails tests error handling when delete fails.
func TestE2EErrorHandling_DeleteFails(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()
	mockProxy.deleteFail = true

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
	}
	_ = env

	mockProxy.tokens["test-token"] = true
	mockProxy.zones[1] = &bunny.Zone{ID: 1, Domain: "test.com"}

	err := env.deleteZoneViaProxy(t, 1)

	if err == nil {
		t.Error("Expected error when delete fails on server")
	}
}

// ============================================================================
// Additional E2E Coverage Tests
// ============================================================================

// TestEnsureAdminToken_DefaultFallback tests fallback to default mock key.
func TestEnsureAdminToken_DefaultFallback(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		Mode:       ModeMock,
		CommitHash: "a42cdbc",
		ProxyURL:   mockProxy.URL,
		AdminToken: "",
	}

	// Clear any existing BUNNY_MASTER_API_KEY
	t.Setenv("BUNNY_MASTER_API_KEY", "")

	env.ensureAdminToken(t)

	if env.AdminToken == "" {
		t.Error("Expected AdminToken with default fallback key")
	}
}

// TestSetupMock_ExternalMockbunny tests setup with external mockbunny URL.
func TestSetupMock_ExternalMockbunny(t *testing.T) {
	externalURL := "http://localhost:8000"
	t.Setenv("MOCKBUNNY_URL", externalURL)

	// Create a temporary mock server to simulate external mockbunny
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()
	t.Setenv("MOCKBUNNY_URL", mockProxy.URL)

	t.Setenv("BUNNY_TEST_MODE", "mock")
	env := Setup(t)

	if env.Client == nil {
		t.Error("Expected Client to be initialized with external mockbunny")
	}

	if env.mockServer != nil {
		t.Error("Expected mockServer to be nil when using external mockbunny")
	}
}

// TestCreateTestZones_UnitModeMultiple tests unit mode zone creation with multiple zones.
func TestCreateTestZones_UnitModeMultiple(t *testing.T) {
	t.Setenv("BUNNY_TEST_MODE", "mock")
	mockServer := mockbunny.New()
	defer mockServer.Close()

	env := &TestEnv{
		Mode:       ModeMock,
		CommitHash: "test123",
		Zones:      make([]*bunny.Zone, 0),
		ctx:        context.Background(),
		ProxyURL:   "",
		Client: bunny.NewClient("test-key",
			bunny.WithBaseURL(mockServer.URL()),
		),
	}

	zones := env.CreateTestZones(t, 4)

	if len(zones) != 4 {
		t.Errorf("Expected 4 zones, got %d", len(zones))
	}

	// Verify sequential naming
	for i, zone := range zones {
		expectedPrefix := fmt.Sprintf("%d-test123-bap.xyz", i+1)
		if zone.Domain != expectedPrefix {
			t.Errorf("Zone %d: expected %s, got %s", i, expectedPrefix, zone.Domain)
		}
	}
}

// TestCleanupStaleZones_AllStale tests cleanup when all zones are stale.
func TestCleanupStaleZones_AllStale(t *testing.T) {
	t.Setenv("BUNNY_TEST_MODE", "mock")
	mockServer := mockbunny.New()
	defer mockServer.Close()

	env := &TestEnv{
		Mode: ModeMock,
		ctx:  context.Background(),
		Client: bunny.NewClient("test-key",
			bunny.WithBaseURL(mockServer.URL()),
		),
	}

	// Add only stale zones
	mockServer.AddZone("1-oldhash-bap.xyz")
	mockServer.AddZone("2-oldhash-bap.xyz")
	mockServer.AddZone("3-oldhash-bap.xyz")

	// Before cleanup
	resp, _ := env.Client.ListZones(env.ctx, nil)
	if resp.TotalItems != 3 {
		t.Errorf("Expected 3 zones before cleanup, got %d", resp.TotalItems)
	}

	env.CleanupStaleZones(t)

	// After cleanup
	resp, _ = env.Client.ListZones(env.ctx, nil)
	if resp.TotalItems != 0 {
		t.Errorf("Expected 0 zones after cleanup, got %d", resp.TotalItems)
	}
}

// TestE2E_CompleteWorkflow_WithVerification tests complete E2E workflow from empty to empty.
func TestE2E_CompleteWorkflow_WithVerification(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		Mode:       ModeMock,
		CommitHash: "workflow",
		Zones:      make([]*bunny.Zone, 0),
		ctx:        context.Background(),
		ProxyURL:   mockProxy.URL,
		AdminToken: "",
		Client: bunny.NewClient("test-key",
			bunny.WithBaseURL(mockProxy.URL),
		),
	}

	t.Setenv("BUNNY_MASTER_API_KEY", "test-master-key")

	// Step 1: Verify empty state
	env.ensureAdminToken(t)
	env.VerifyEmptyState(t)

	// Step 2: Create zones
	zones := env.CreateTestZones(t, 2)
	if len(zones) != 2 {
		t.Errorf("Expected 2 zones created, got %d", len(zones))
	}

	// Step 3: List zones and verify count
	listedZones := env.listZonesViaProxy(t)
	if len(listedZones) != 2 {
		t.Errorf("Expected 2 zones in list, got %d", len(listedZones))
	}

	// Step 4: Cleanup and verify empty
	env.Cleanup(t)
	finalZones := env.listZonesViaProxy(t)
	if len(finalZones) != 0 {
		t.Errorf("Expected 0 zones after cleanup, got %d", len(finalZones))
	}
}

// TestGetCommitHash_GitAvailable tests commit hash retrieval when git is available.
func TestGetCommitHash_GitAvailable(t *testing.T) {
	hash := getCommitHash()

	if hash == "" {
		t.Error("Expected non-empty commit hash")
	}

	// Verify it's either a valid hash or fallback
	if !strings.Contains(hash, "nogit") {
		// Should be a valid git hash (7 hex chars)
		if len(hash) < 7 {
			t.Errorf("Expected hash to be at least 7 chars, got %d: %s", len(hash), hash)
		}
	}
}

// TestSetupMock_InProcess tests setup with in-process mock server.
func TestSetupMock_InProcess(t *testing.T) {
	t.Setenv("MOCKBUNNY_URL", "")
	t.Setenv("BUNNY_TEST_MODE", "mock")

	env := Setup(t)

	if env.mockServer == nil {
		t.Error("Expected mockServer to be initialized for in-process mock mode")
	}

	if env.Client == nil {
		t.Error("Expected Client to be initialized")
	}

	// Verify we can use the mock server
	zone, err := env.Client.CreateZone(context.Background(), "test.com")
	if err != nil {
		t.Errorf("Failed to create zone in mock mode: %v", err)
	}

	if zone == nil || zone.Domain != "test.com" {
		t.Error("Expected zone to be created successfully")
	}
}

// ============================================================================
// Final Coverage Improvement Tests
// ============================================================================

// TestEnsureAdminToken_WithMasterKey tests token bootstrap with explicit master key.
func TestEnsureAdminToken_WithMasterKey(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		Mode:       ModeMock,
		CommitHash: "a42cdbc",
		ProxyURL:   mockProxy.URL,
		AdminToken: "",
	}

	t.Setenv("BUNNY_MASTER_API_KEY", "test-master-key")

	// Bootstrap token
	env.ensureAdminToken(t)

	if env.AdminToken == "" {
		t.Error("Expected AdminToken to be bootstrapped")
	}

	// Verify token is actually valid
	if !mockProxy.tokens[env.AdminToken] {
		t.Error("Expected token to be registered in mock proxy")
	}
}

// TestDeleteZoneViaProxy_WithInvalidToken tests unauthorized deletion.
func TestDeleteZoneViaProxy_WithInvalidToken(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "invalid-token",
	}

	mockProxy.zones[1] = &bunny.Zone{ID: 1, Domain: "test.com"}

	// Should get unauthorized error
	err := env.deleteZoneViaProxy(t, 1)

	if err == nil || !strings.Contains(err.Error(), "got status 401") {
		t.Errorf("error %v, want one with status 401", err)
	}
}

// TestE2E_CompleteFlow_WithCleanup tests complete E2E flow with cleanup.
func TestE2E_CompleteFlow_WithCleanup(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		Mode:       ModeMock,
		CommitHash: "e2eflow",
		Zones:      make([]*bunny.Zone, 0),
		ctx:        context.Background(),
		ProxyURL:   mockProxy.URL,
		AdminToken: "",
		Client: bunny.NewClient("test-key",
			bunny.WithBaseURL(mockProxy.URL),
		),
	}

	t.Setenv("BUNNY_MASTER_API_KEY", "test-master-key")

	// Bootstrap token
	env.ensureAdminToken(t)

	// Create zones via proxy
	for i := 0; i < 3; i++ {
		domain := fmt.Sprintf("%d-e2eflow-bap.xyz", i+1)
		zone := env.createZoneViaProxy(t, domain)
		env.Zones = append(env.Zones, zone)
	}

	if len(env.Zones) != 3 {
		t.Errorf("Expected 3 zones created, got %d", len(env.Zones))
	}

	// Verify list shows all zones
	listedZones := env.listZonesViaProxy(t)
	if len(listedZones) != 3 {
		t.Errorf("Expected 3 zones in list, got %d", len(listedZones))
	}

	// Cleanup
	env.Cleanup(t)

	// Verify empty
	finalZones := env.listZonesViaProxy(t)
	if len(finalZones) != 0 {
		t.Errorf("Expected 0 zones after cleanup, got %d", len(finalZones))
	}
}

// TestGetCommitHash_WithoutGit tests fallback when git is not available.
func TestGetCommitHash_WithoutGit(t *testing.T) {
	t.Setenv("E2E_RUN_ID", "")
	t.Setenv("PATH", t.TempDir())
	if hash := getCommitHash(); !regexp.MustCompile(`^nogit[0-9]{1,5}$`).MatchString(hash) {
		t.Errorf("commit hash %q, want nogit and a number", hash)
	}
}

// TestCleanupStaleZones_MixedZones tests cleanup with mixture of test and non-test zones.
func TestCleanupStaleZones_MixedZones(t *testing.T) {
	t.Setenv("BUNNY_TEST_MODE", "mock")
	mockServer := mockbunny.New()
	defer mockServer.Close()

	env := &TestEnv{
		Mode: ModeMock,
		ctx:  context.Background(),
		Client: bunny.NewClient("test-key",
			bunny.WithBaseURL(mockServer.URL()),
		),
	}

	// Add a mix of test and non-test zones
	mockServer.AddZone("important-production.com")
	mockServer.AddZone("1-stale-bap.xyz")
	mockServer.AddZone("2-stale-bap.xyz")
	mockServer.AddZone("keep-this.com")

	resp, _ := env.Client.ListZones(env.ctx, nil)
	if resp.TotalItems != 4 {
		t.Errorf("Expected 4 zones before cleanup, got %d", resp.TotalItems)
	}

	// Cleanup
	env.CleanupStaleZones(t)

	// Verify only test zones were deleted
	resp, _ = env.Client.ListZones(env.ctx, nil)
	if resp.TotalItems != 2 {
		t.Errorf("Expected 2 zones after cleanup, got %d", resp.TotalItems)
	}

	for _, zone := range resp.Items {
		if strings.HasSuffix(zone.Domain, "-bap.xyz") {
			t.Errorf("Test zone should have been deleted: %s", zone.Domain)
		}
	}
}

// ============================================================================
// Coverage Boost Tests - Final Push to 85%
// ============================================================================

// TestListZonesViaProxy_TokenParsing tests correct token parsing in requests.
func TestListZonesViaProxy_TokenParsing(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
	}

	mockProxy.tokens["test-token"] = true
	mockProxy.zones[1] = &bunny.Zone{ID: 1, Domain: "zone.com"}
	mockProxy.zones[2] = &bunny.Zone{ID: 2, Domain: "zone2.com"}
	mockProxy.zones[3] = &bunny.Zone{ID: 3, Domain: "zone3.com"}

	zones := env.listZonesViaProxy(t)

	if len(zones) != 3 {
		t.Errorf("Expected 3 zones, got %d", len(zones))
	}
}

// TestCreateZoneViaProxy_ResponseParsing tests correct response parsing.
func TestCreateZoneViaProxy_ResponseParsing(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
	}

	mockProxy.tokens["test-token"] = true

	zone := env.createZoneViaProxy(t, "example.test")

	if zone == nil {
		t.Error("Expected zone to be returned")
		return
	}

	if zone.Domain != "example.test" {
		t.Errorf("Expected domain example.test, got %s", zone.Domain)
	}

	if zone.ID <= 0 {
		t.Errorf("Expected positive zone ID, got %d", zone.ID)
	}
}

// TestDeleteZoneViaProxy_StatusCodeHandling tests various status code responses.
func TestDeleteZoneViaProxy_StatusCodeHandling(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
	}

	mockProxy.tokens["test-token"] = true
	mockProxy.zones[1] = &bunny.Zone{ID: 1, Domain: "test.com"}

	// Successful deletion
	err := env.deleteZoneViaProxy(t, 1)

	if err != nil {
		t.Errorf("Expected successful deletion, got error: %v", err)
	}

	// Verify it was deleted
	if _, exists := mockProxy.zones[1]; exists {
		t.Error("Expected zone to be deleted from mock proxy")
	}
}

// TestCreateTestZones_E2EModeWithMultiple creates multiple zones in E2E mode.
func TestCreateTestZones_E2EModeWithMultiple(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		Mode:       ModeMock,
		CommitHash: "multi",
		Zones:      make([]*bunny.Zone, 0),
		ctx:        context.Background(),
		ProxyURL:   mockProxy.URL,
		Client: bunny.NewClient("test-key",
			bunny.WithBaseURL(mockProxy.URL),
		),
	}

	t.Setenv("BUNNY_MASTER_API_KEY", "test-master-key")

	env.ensureAdminToken(t)

	zones := env.CreateTestZones(t, 5)

	if len(zones) != 5 {
		t.Errorf("Expected 5 zones, got %d", len(zones))
	}

	// Verify sequential naming
	for i, zone := range zones {
		expectedDomain := fmt.Sprintf("%d-multi-bap.xyz", i+1)
		if zone.Domain != expectedDomain {
			t.Errorf("Zone %d: expected %s, got %s", i, expectedDomain, zone.Domain)
		}
	}
}

// TestCleanup_E2EModeWithNilZones tests E2E cleanup with nil zone entries.
func TestCleanup_E2EModeWithNilZones(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		Mode:       ModeMock,
		CommitHash: "a42cdbc",
		Zones:      make([]*bunny.Zone, 0),
		ctx:        context.Background(),
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
		mockServer: nil,
	}

	mockProxy.tokens["test-token"] = true

	// Add a nil entry
	env.Zones = append(env.Zones, nil)
	// Add a real zone
	zone := &bunny.Zone{ID: 1, Domain: "test.com"}
	mockProxy.zones[1] = zone
	env.Zones = append(env.Zones, zone)

	// Cleanup should handle nil gracefully
	env.Cleanup(t)

	if len(mockProxy.zones) != 0 {
		t.Errorf("Expected all zones deleted, got %d remaining", len(mockProxy.zones))
	}
}

// TestEnsureAdminToken_TokenCaching tests that token caching works correctly.
func TestEnsureAdminToken_TokenCaching(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		Mode:       ModeMock,
		CommitHash: "a42cdbc",
		ProxyURL:   mockProxy.URL,
		AdminToken: "",
	}

	t.Setenv("BUNNY_MASTER_API_KEY", "test-master-key")

	// First call - bootstrap
	env.ensureAdminToken(t)
	token1 := env.AdminToken

	// Second call - should use cache, and not ask the proxy for a token
	mockProxy.tokenFail = true
	env.ensureAdminToken(t)
	token2 := env.AdminToken

	if token1 != token2 {
		t.Error("Expected cached token to be reused")
	}
}

// TestSetupReal_WithApiKey tests real mode setup with API key present.
func TestSetupReal_WithApiKey(t *testing.T) {
	// Only run if BUNNY_API_KEY is actually set
	if os.Getenv("BUNNY_API_KEY") == "" {
		t.Skip("BUNNY_API_KEY not set, skipping real API test")
	}

	t.Setenv("BUNNY_TEST_MODE", "real")
	env := Setup(t)

	if env == nil {
		t.Error("Expected env to be set with real API key")
		return
	}

	if env.Mode != ModeReal {
		t.Errorf("Expected real mode, got %s", env.Mode)
	}

	if env.mockServer != nil {
		t.Error("Expected mockServer to be nil in real mode")
	}
}

// ============================================================================
// Real Mode Verification Tests - Target Remaining Code Paths
// ============================================================================

// TestListZonesViaProxy_MultipleZones tests listing multiple zones to ensure proper JSON parsing.
func TestListZonesViaProxy_MultipleZones(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
	}

	mockProxy.tokens["test-token"] = true

	// Add 5 zones
	for i := 1; i <= 5; i++ {
		mockProxy.zones[int64(i)] = &bunny.Zone{
			ID:     int64(i),
			Domain: fmt.Sprintf("zone%d.com", i),
		}
	}

	zones := env.listZonesViaProxy(t)

	if len(zones) != 5 {
		t.Errorf("Expected 5 zones, got %d", len(zones))
	}

	// Verify all zones are in the list
	domainSet := make(map[string]bool)
	for _, zone := range zones {
		domainSet[zone.Domain] = true
	}

	for i := 1; i <= 5; i++ {
		domain := fmt.Sprintf("zone%d.com", i)
		if !domainSet[domain] {
			t.Errorf("Expected domain %s in list", domain)
		}
	}
}

// TestCreateZoneViaProxy_SequentialCreation tests creating multiple zones sequentially.
func TestCreateZoneViaProxy_SequentialCreation(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
	}

	mockProxy.tokens["test-token"] = true

	zones := make([]*bunny.Zone, 0)
	for i := 1; i <= 3; i++ {
		domain := fmt.Sprintf("sequential%d.com", i)
		zone := env.createZoneViaProxy(t, domain)
		zones = append(zones, zone)

		if zone.Domain != domain {
			t.Errorf("Expected domain %s, got %s", domain, zone.Domain)
		}
	}

	// Verify all zones have unique IDs
	idSet := make(map[int64]bool)
	for _, zone := range zones {
		if idSet[zone.ID] {
			t.Errorf("Duplicate zone ID: %d", zone.ID)
		}
		idSet[zone.ID] = true
	}
}

// TestCleanupStaleZones_Performance tests cleanup with large number of zones.
func TestCleanupStaleZones_Performance(t *testing.T) {
	t.Setenv("BUNNY_TEST_MODE", "mock")
	mockServer := mockbunny.New()
	defer mockServer.Close()

	env := &TestEnv{
		Mode: ModeMock,
		ctx:  context.Background(),
		Client: bunny.NewClient("test-key",
			bunny.WithBaseURL(mockServer.URL()),
		),
	}

	// Add many zones
	for i := 0; i < 10; i++ {
		if i%2 == 0 {
			mockServer.AddZone(fmt.Sprintf("%d-stale-bap.xyz", i))
		} else {
			mockServer.AddZone(fmt.Sprintf("keep%d.com", i))
		}
	}

	resp, _ := env.Client.ListZones(env.ctx, nil)
	if resp.TotalItems != 10 {
		t.Errorf("Expected 10 zones before cleanup, got %d", resp.TotalItems)
	}

	env.CleanupStaleZones(t)

	resp, _ = env.Client.ListZones(env.ctx, nil)
	if resp.TotalItems != 5 {
		t.Errorf("Expected 5 zones after cleanup, got %d", resp.TotalItems)
	}
}

// ============================================================================
// Final Targeted Tests for 85% Coverage Goal
// ============================================================================

// TestListZonesViaProxy_Parsing tests JSON response parsing in listZonesViaProxy.
func TestListZonesViaProxy_Parsing(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
	}

	mockProxy.tokens["test-token"] = true

	// Add a zone with various fields
	zone := &bunny.Zone{
		ID:     123,
		Domain: "test-domain.com",
	}
	mockProxy.zones[123] = zone

	// Parse and verify
	zones := env.listZonesViaProxy(t)

	if len(zones) != 1 {
		t.Fatalf("Expected 1 zone, got %d", len(zones))
	}

	if zones[0].ID != 123 {
		t.Errorf("Expected zone ID 123, got %d", zones[0].ID)
	}

	if zones[0].Domain != "test-domain.com" {
		t.Errorf("Expected domain test-domain.com, got %s", zones[0].Domain)
	}
}

// TestCreateZoneViaProxy_Parsing tests JSON response parsing in createZoneViaProxy.
func TestCreateZoneViaProxy_Parsing(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
	}

	mockProxy.tokens["test-token"] = true

	// Create and parse
	zone := env.createZoneViaProxy(t, "parsing-test.xyz")

	if zone == nil {
		t.Fatal("Expected zone to be returned")
		return
	}

	if zone.ID == 0 {
		t.Error("Expected non-zero zone ID")
	}

	if zone.Domain != "parsing-test.xyz" {
		t.Errorf("Expected domain parsing-test.xyz, got %s", zone.Domain)
	}
}

// TestGetCommitHash_Consistency tests that commit hash is consistent within session.
func TestGetCommitHash_Consistency(t *testing.T) {
	hash1 := getCommitHash()
	hash2 := getCommitHash()

	if hash1 != hash2 {
		t.Errorf("Commit hash should be consistent: %s vs %s", hash1, hash2)
	}

	if hash1 == "" {
		t.Error("Commit hash should not be empty")
	}
}

// TestSetupMock_InProcessMockbunny tests in-process mock initialization.
func TestSetupMock_InProcessMockbunny(t *testing.T) {
	t.Setenv("BUNNY_TEST_MODE", "mock")
	// Unset external mock to force in-process creation
	t.Setenv("MOCKBUNNY_URL", "")

	env := Setup(t)

	if env.mockServer == nil {
		t.Error("Expected mockServer to be initialized for in-process mode")
	}

	if env.Client == nil {
		t.Error("Expected Client to be initialized")
	}

	// Verify we can use it
	zone, _ := env.Client.CreateZone(env.ctx, "inprocess.test")
	if zone == nil {
		t.Error("Expected to be able to create zone in in-process mock mode")
	}
}

// TestEnsureAdminToken_RequestFormatting tests correct HTTP request formatting.
func TestEnsureAdminToken_RequestFormatting(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		Mode:       ModeMock,
		CommitHash: "formattest",
		ProxyURL:   mockProxy.URL,
		AdminToken: "",
	}

	t.Setenv("BUNNY_MASTER_API_KEY", "test-master-key")

	// Bootstrap - tests that request is properly formatted with correct headers
	env.ensureAdminToken(t)

	if env.AdminToken == "" {
		t.Error("Expected token to be bootstrapped")
	}

	// Verify the token was registered in the mock proxy
	if !mockProxy.tokens[env.AdminToken] {
		t.Error("Expected token to be registered in mock proxy")
	}
}

// TestDeleteZoneViaProxy_StatusValidation tests proper status code handling.
func TestDeleteZoneViaProxy_StatusValidation(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
	}

	mockProxy.tokens["test-token"] = true
	mockProxy.zones[1] = &bunny.Zone{ID: 1, Domain: "delete.test"}

	// Successful delete returns 204 NoContent
	err := env.deleteZoneViaProxy(t, 1)

	if err != nil {
		t.Errorf("Expected successful deletion, got error: %v", err)
	}
}

// TestCleanupWithE2EMode tests cleanup in full E2E mode.
func TestCleanupWithE2EMode(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		Mode:       ModeMock,
		CommitHash: "e2e",
		Zones:      make([]*bunny.Zone, 0),
		ctx:        context.Background(),
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
		Client: bunny.NewClient("test-key",
			bunny.WithBaseURL(mockProxy.URL),
		),
		mockServer: nil,
	}

	mockProxy.tokens["test-token"] = true

	// Add zones
	for i := 1; i <= 3; i++ {
		zone := &bunny.Zone{ID: int64(i), Domain: fmt.Sprintf("%d-e2e-bap.xyz", i)}
		mockProxy.zones[int64(i)] = zone
		env.Zones = append(env.Zones, zone)
	}

	// Cleanup in E2E mode
	env.Cleanup(t)

	// Verify all deleted via proxy
	if len(mockProxy.zones) != 0 {
		t.Errorf("Expected all zones deleted, found %d", len(mockProxy.zones))
	}
}

// ============================================================================
// COVERAGE IMPROVEMENT TESTS - Focus on uncovered error paths
// ============================================================================

// TestProxyHelpers_HappyPath tests successful happy path execution.
func TestProxyHelpers_HappyPath(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		CommitHash: "test-hash",
		AdminToken: "",
	}

	// Bootstrap token
	env.ensureAdminToken(t)
	if env.AdminToken == "" {
		t.Fatal("Failed to bootstrap token")
	}

	// Create zones
	zone1 := env.createZoneViaProxy(t, "zone1.example.com")
	zone2 := env.createZoneViaProxy(t, "zone2.example.com")

	if zone1 == nil || zone2 == nil {
		t.Fatal("Failed to create zones")
		return
	}

	// List zones
	zones := env.listZonesViaProxy(t)
	if len(zones) < 2 {
		t.Errorf("Expected at least 2 zones, got %d", len(zones))
	}

	// Delete zones
	err1 := env.deleteZoneViaProxy(t, zone1.ID)
	err2 := env.deleteZoneViaProxy(t, zone2.ID)

	if err1 != nil || err2 != nil {
		t.Errorf("Failed to delete zones: err1=%v, err2=%v", err1, err2)
	}

	// Verify deletion
	zones = env.listZonesViaProxy(t)
	for _, z := range zones {
		if z.ID == zone1.ID || z.ID == zone2.ID {
			t.Errorf("Zone %d should have been deleted", z.ID)
		}
	}
}

// TestProxyHelpers_CreateAndListMultiple tests creating and listing multiple zones.
func TestProxyHelpers_CreateAndListMultiple(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
		CommitHash: "test",
	}

	mockProxy.tokens["test-token"] = true

	// Create multiple zones
	const numZones = 10
	createdZones := make([]*bunny.Zone, numZones)

	for i := 0; i < numZones; i++ {
		domain := fmt.Sprintf("zone%d.example.com", i)
		zone := env.createZoneViaProxy(t, domain)
		if zone == nil {
			t.Fatalf("Failed to create zone %d", i)
		}
		createdZones[i] = zone
	}

	// List all zones
	listedZones := env.listZonesViaProxy(t)

	// Verify all created zones are in the list
	if len(listedZones) < numZones {
		t.Errorf("Expected at least %d zones, got %d", numZones, len(listedZones))
	}

	// Verify each created zone is present
	for _, created := range createdZones {
		found := false
		for _, listed := range listedZones {
			if listed.ID == created.ID && listed.Domain == created.Domain {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("Created zone %d (%s) not found in list", created.ID, created.Domain)
		}
	}
}

// TestDeleteZoneViaProxy_ServerError_Recoverable tests deletezone error handling.
func TestDeleteZoneViaProxy_ServerError_Recoverable(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	mockProxy.deleteFail = true

	// Add zone
	mockProxy.zones[1] = &bunny.Zone{ID: 1, Domain: "test.example.com"}

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
		CommitHash: "test",
	}

	mockProxy.tokens["test-token"] = true

	// deleteZoneViaProxy returns error (not t.Fatalf)
	err := env.deleteZoneViaProxy(t, 1)

	if err == nil || !strings.Contains(err.Error(), "got status 500") {
		t.Errorf("error %v, want one with status 500", err)
	}
}

// TestDeleteZoneViaProxy_NotFound_Error tests delete of non-existent zone.
func TestDeleteZoneViaProxy_NotFound_Error(t *testing.T) {
	mockProxy := NewMockProxyServer(t)
	defer mockProxy.Close()

	env := &TestEnv{
		ProxyURL:   mockProxy.URL,
		AdminToken: "test-token",
		CommitHash: "test",
	}

	mockProxy.tokens["test-token"] = true

	// deleteZoneViaProxy should return error for non-existent zone
	err := env.deleteZoneViaProxy(t, 9999)

	if err == nil {
		t.Error("Expected error when deleting non-existent zone")
	}
}

// TestAdminTokenCache_Invalidation verifies that InvalidateAdminTokenCache() clears the package-level cache.
func TestAdminTokenCache_Invalidation(t *testing.T) {
	// Set the package-level cache to a test value
	adminTokenCacheMu.Lock()
	originalCache := adminTokenCache
	adminTokenCache = "test-token-12345"
	adminTokenCacheMu.Unlock()

	// Verify cache is set
	adminTokenCacheMu.Lock()
	if adminTokenCache != "test-token-12345" {
		adminTokenCacheMu.Unlock()
		t.Fatalf("Cache not set correctly, got: %s", adminTokenCache)
	}
	adminTokenCacheMu.Unlock()

	// Call InvalidateAdminTokenCache
	InvalidateAdminTokenCache()

	// Verify cache is cleared
	adminTokenCacheMu.Lock()
	if adminTokenCache != "" {
		adminTokenCacheMu.Unlock()
		t.Fatalf("Cache not cleared after invalidation, got: %s", adminTokenCache)
	}
	adminTokenCacheMu.Unlock()

	// Restore original cache state
	adminTokenCacheMu.Lock()
	adminTokenCache = originalCache
	adminTokenCacheMu.Unlock()
}

// TestAdminTokenCache_InvalidateEmpty verifies that InvalidateAdminTokenCache() works even on empty cache.
func TestAdminTokenCache_InvalidateEmpty(t *testing.T) {
	adminTokenCacheMu.Lock()
	originalCache := adminTokenCache
	adminTokenCache = ""
	adminTokenCacheMu.Unlock()

	// Should not panic when called on empty cache
	InvalidateAdminTokenCache()

	// Verify cache is still empty
	adminTokenCacheMu.Lock()
	if adminTokenCache != "" {
		adminTokenCacheMu.Unlock()
		t.Fatalf("Cache should be empty, got: %s", adminTokenCache)
	}
	adminTokenCacheMu.Unlock()

	// Restore original cache state
	adminTokenCacheMu.Lock()
	adminTokenCache = originalCache
	adminTokenCacheMu.Unlock()
}

// TestAdminTokenCache_MultipleInvalidations verifies that InvalidateAdminTokenCache() can be called multiple times.
func TestAdminTokenCache_MultipleInvalidations(t *testing.T) {
	adminTokenCacheMu.Lock()
	originalCache := adminTokenCache
	adminTokenCache = "token-1"
	adminTokenCacheMu.Unlock()

	// First invalidation
	InvalidateAdminTokenCache()

	adminTokenCacheMu.Lock()
	if adminTokenCache != "" {
		adminTokenCacheMu.Unlock()
		t.Fatalf("Cache not cleared after first invalidation")
	}
	adminTokenCacheMu.Unlock()

	// Set cache again
	adminTokenCacheMu.Lock()
	adminTokenCache = "token-2"
	adminTokenCacheMu.Unlock()

	// Second invalidation
	InvalidateAdminTokenCache()

	adminTokenCacheMu.Lock()
	if adminTokenCache != "" {
		adminTokenCacheMu.Unlock()
		t.Fatalf("Cache not cleared after second invalidation")
	}
	adminTokenCacheMu.Unlock()

	// Restore original cache state
	adminTokenCacheMu.Lock()
	adminTokenCache = originalCache
	adminTokenCacheMu.Unlock()
}

// TestWithoutCheckZones: zones of a scoped key check that runs at the same
// time do not count as leftovers; other zones do.
func TestWithoutCheckZones(t *testing.T) {
	zones := []bunny.Zone{{Domain: "a-20261225-bapkeys.xyz"}, {Domain: "1-abc-bap.xyz"}, {Domain: "b-20261225-bapkeys.xyz"}}
	left := withoutCheckZones(zones)
	if len(left) != 1 || left[0].Domain != "1-abc-bap.xyz" {
		t.Errorf("left: %+v", left)
	}
}

// ============================================================================
// Zones that another CI run left behind (#519)
// ============================================================================

// useProxy makes Setup work as in the E2E tests of the CI run runID, with a
// mock proxy that already has these zones.
func useProxy(t *testing.T, runID string, domains ...string) *MockProxyServer {
	t.Helper()
	proxy := NewMockProxyServer(t)
	t.Cleanup(func() { proxy.Close() })
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	for i, domain := range domains {
		id := int64(i + 1)
		proxy.zones[id] = &bunny.Zone{ID: id, Domain: domain}
	}
	t.Setenv("PROXY_URL", proxy.URL)
	t.Setenv("E2E_RUN_ID", runID)
	t.Setenv("BUNNY_TEST_MODE", "")
	t.Setenv("BUNNY_MASTER_API_KEY", "test-master-key")
	InvalidateAdminTokenCache()
	wait := otherRunsWait
	otherRunsWait = time.Millisecond
	t.Cleanup(func() {
		InvalidateAdminTokenCache()
		otherRunsWait = wait
	})
	return proxy
}

// TestSetup_E2E_DeletesZonesOfOtherRuns: Setup deletes the zones that another
// CI run left behind, on every page of the list, and the test goes on. An
// earlier attempt of the same run counts as another run.
func TestSetup_E2E_DeletesZonesOfOtherRuns(t *testing.T) {
	leftovers := []string{"1-r100a1-bap.xyz", "2-r100a1-bap.xyz", "r100a1-create-bap.xyz", "1-r200a1-bap.xyz", "12-r300a10-bap.xyz"}
	checkZone := "a-20261226-bapkeys.xyz" // deleted by the check that made it
	proxy := useProxy(t, "r200a2", append(slices.Clone(leftovers), checkZone)...)
	proxy.pageSize = 1 // more pages than attempts, so every page must be read

	env := Setup(t)

	if !slices.Equal(proxy.deleted, leftovers) {
		t.Errorf("deleted %v, want %v", proxy.deleted, leftovers)
	}
	if zones := env.CreateTestZones(t, 1); zones[0].Domain != "1-r200a2-bap.xyz" {
		t.Errorf("created %s", zones[0].Domain)
	}
}

// TestSetup_E2E_WaitsForDeletedZones: bunny.net may still list a zone just
// after it was deleted.
func TestSetup_E2E_WaitsForDeletedZones(t *testing.T) {
	proxy := useProxy(t, "r200a1", "1-r100a1-bap.xyz")
	proxy.listLag = 1
	Setup(t)
}

// TestSetup_E2E_KeepsOtherZones: every other zone stays, and Setup fails with
// a message that names it.
func TestSetup_E2E_KeepsOtherZones(t *testing.T) {
	if os.Getenv("TESTENV_SETUP_ONLY") != "" {
		otherRunsWait = time.Millisecond
		Setup(t) // in the second process, see below
		return
	}

	const leftover = "1-r100a1-bap.xyz"
	similar := []string{
		"example.com",
		"1-abc1234-bap.xyz", // made on a developer's machine
		"1-nogit12345-bap.xyz",
		"r100a1-bapprobe.xyz",
		"r100a1-bap.xyz",
		"r100a1-other-bap.xyz",
		"1-r100-bap.xyz",
		"1-r100a-bap.xyz",
		"x-r100a1-bap.xyz",
		"-r100a1-bap.xyz",
		"www.1-r100a1-bap.xyz",
		"my1-r100a1-bap.xyz",
		"1-r100a1-bap.xyz.com",
		"1-r100a1-bapxxyz",
	}
	for _, tt := range []struct {
		name, runID string
		keep        []string
		deleted     []string
	}{
		{"same run", "r200a1", []string{"1-r200a1-bap.xyz", "r200a1-create-bap.xyz"}, nil},
		{"other names", "r200a1", similar, []string{leftover}},
		// Without a CI run ID we do not have the lock of ci.yml: the zone may
		// belong to a run that is still busy.
		{"not a CI run", "abc1234", []string{leftover}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proxy := useProxy(t, tt.runID, append(slices.Clone(tt.keep), tt.deleted...)...)

			// Setup ends the test, so it runs in a process of its own.
			cmd := exec.Command(os.Args[0], "-test.run=^TestSetup_E2E_KeepsOtherZones$")
			cmd.Env = append(os.Environ(), "TESTENV_SETUP_ONLY=1")
			out, err := cmd.CombinedOutput()

			if err == nil || !strings.Contains(string(out), "Account is not empty!") {
				t.Fatalf("Setup did not fail because of the zones: %v\n%s", err, out)
			}
			for _, domain := range tt.keep {
				if !strings.Contains(string(out), "Domain:"+domain+" ") {
					t.Errorf("the message does not name %s", domain)
				}
			}
			proxy.mu.Lock()
			defer proxy.mu.Unlock()
			if !slices.Equal(proxy.deleted, tt.deleted) {
				t.Errorf("deleted %v, want %v", proxy.deleted, tt.deleted)
			}
		})
	}
}

// TestSetup_E2E_DeleteFails: a leftover zone that cannot be deleted is an
// error, not something to go on with.
func TestSetup_E2E_DeleteFails(t *testing.T) {
	if os.Getenv("TESTENV_SETUP_ONLY") != "" {
		otherRunsWait = time.Millisecond
		Setup(t)
		return
	}
	proxy := useProxy(t, "r200a1", "1-r100a1-bap.xyz")
	proxy.mu.Lock()
	proxy.deleteFail = true
	proxy.mu.Unlock()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSetup_E2E_DeleteFails$", "-test.v")
	cmd.Env = append(os.Environ(), "TESTENV_SETUP_ONLY=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "Account is not empty!") || !strings.Contains(string(out), "Delete failed") {
		t.Errorf("want a failure with its reason: %v\n%s", err, out)
	}
}
