// Package testenv provides a reusable test environment for bunny.net API testing.
// It supports both mock and real API modes, with automatic cleanup and zone naming
// based on Git commit hashes for easy identification in logs and dashboards.
package testenv

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/scopedkeys"
	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

// adminTokenCache caches the bootstrapped admin token across all tests in the suite.
// This prevents locked-master-key (401) errors when multiple tests run in sequence.
var (
	adminTokenCache   string
	adminTokenCacheMu sync.Mutex
)

// InvalidateAdminTokenCache clears the package-level admin token cache.
// This should be called by tests that delete or invalidate admin tokens to prevent
// subsequent tests from using stale cached tokens that would fail with 401 errors.
//
// Example usage in an E2E test:
//
//	func TestE2E_MyAdminTokenTest(t *testing.T) {
//		env := testenv.Setup(t)
//		// ... test code that deletes admin tokens ...
//		testenv.InvalidateAdminTokenCache()
//		// ... subsequent tests will get a fresh admin token
//	}
//
// This is only needed for tests that delete or revoke admin tokens.
// Regular token operations (create/list scoped tokens) do not require cache invalidation.
func InvalidateAdminTokenCache() {
	adminTokenCacheMu.Lock()
	defer adminTokenCacheMu.Unlock()
	adminTokenCache = ""
}

// TestMode represents the testing mode.
type TestMode string

const (
	// ModeMock runs tests against a mock bunny.net server.
	ModeMock TestMode = "mock"
	// ModeReal runs tests against the real bunny.net API.
	ModeReal TestMode = "real"
)

// TestEnv provides a test environment that works with both mock and real APIs.
// It handles setup, teardown, zone creation with commit-hash naming, and cleanup
// of stale zones from previous failed test runs.
//
// Two modes of operation:
// 1. Unit test mode (ProxyURL empty): Uses Client directly to talk to backend
// 2. E2E test mode (ProxyURL set): Makes HTTP requests through proxy
type TestEnv struct {
	// Client is the bunny.net API client for direct backend access (unit
	// tests). Not for E2E tests: unless BUNNY_TEST_MODE or MOCKBUNNY_URL is
	// set, it talks to an empty mockbunny of its own, not to the API that the
	// proxy uses.
	Client *bunny.Client
	// Mode is the API that Client talks to: mock or real.
	Mode TestMode
	// CommitHash is the short Git commit hash used in test domain names.
	CommitHash string
	// Zones stores created zones for cleanup.
	Zones []*bunny.Zone
	// ProxyURL is the proxy base URL for E2E tests. If empty, uses direct Client.
	ProxyURL string
	// AdminToken is the cached admin token for E2E tests (bootstrap once).
	AdminToken string
	// FreshDatabase indicates the proxy should start with a fresh/empty database state.
	// When true, ensureAdminToken() is skipped, allowing tests to test the bootstrap flow.
	FreshDatabase bool

	// Internal state
	mockServer *mockbunny.Server
	ctx        context.Context
}

// Setup creates a new test environment based on BUNNY_TEST_MODE env var.
// Default mode is mock. For real mode, BUNNY_API_KEY must be set or the test will skip.
// Verifies account is empty before proceeding, and registers comprehensive cleanup.
//
// For E2E tests, set PROXY_URL environment variable to enable proxy-based operations.
// For fresh database mode (bootstrap flow testing), use SetupFresh instead.
func Setup(t *testing.T) *TestEnv {
	env := SetupFresh(t, false)
	return env
}

// SetupFresh creates a new test environment with optional fresh database mode.
// When fresh=true, the environment will NOT automatically bootstrap an admin token,
// allowing tests to test the bootstrap flow starting from UNCONFIGURED state.
// When fresh=false, behaves identically to Setup().
//
// For bootstrap flow tests that start with a fresh database, use SetupFresh(t, true).
// For normal tests that assume pre-bootstrapped state, use Setup(t) or SetupFresh(t, false).
func SetupFresh(t *testing.T, fresh bool) *TestEnv {
	mode := getTestMode()

	env := &TestEnv{
		Mode:          mode,
		CommitHash:    getCommitHash(),
		Zones:         make([]*bunny.Zone, 0),
		ctx:           context.Background(),
		ProxyURL:      os.Getenv("PROXY_URL"),
		FreshDatabase: fresh,
	}

	switch mode {
	case ModeMock:
		env.setupMock()
	case ModeReal:
		env.setupReal(t)
	default:
		t.Fatalf("Invalid test mode: %s", mode)
	}

	// Verify account is completely empty before starting
	// This ensures tests start with clean state and don't leave garbage
	if env.ProxyURL != "" {
		// E2E tests: Delete what cancelled CI runs left behind, then verify empty
		env.deleteZonesOfOtherRuns(t)
		env.VerifyEmptyState(t)
	} else {
		// Unit tests: Clean up stale zones if any exist
		env.CleanupStaleZones(t)
	}

	// Register cleanup to run when test completes
	t.Cleanup(func() {
		env.Cleanup(t)
	})

	return env
}

// CreateTestZones creates N zones with commit-hash naming.
// Domain format: {index+1}-{commit-hash}-bap.xyz
// Example: 1-a42cdbc-bap.xyz, 2-a42cdbc-bap.xyz
//
// In E2E mode (ProxyURL set): Creates zones via proxy using admin token.
// In unit test mode: Creates zones directly via Client.
func (e *TestEnv) CreateTestZones(t *testing.T, count int) []*bunny.Zone {
	// E2E mode: Ensure we have admin token and create via proxy
	if e.ProxyURL != "" {
		e.ensureAdminToken(t)
		for i := 0; i < count; i++ {
			domain := e.getZoneDomain(i)
			zone := e.createZoneViaProxy(t, domain)
			e.Zones = append(e.Zones, zone)
			t.Logf("Created zone via proxy: %s (ID: %d)", zone.Domain, zone.ID)
		}
		return e.Zones
	}

	// Unit test mode: Create directly via client
	for i := 0; i < count; i++ {
		domain := e.getZoneDomain(i)
		zone, err := e.Client.CreateZone(e.ctx, domain)
		if err != nil {
			t.Fatalf("Failed to create zone %s: %v", domain, err)
		}
		e.Zones = append(e.Zones, zone)
		t.Logf("Created zone directly: %s (ID: %d)", zone.Domain, zone.ID)
	}
	return e.Zones
}

// Cleanup deletes all created zones and verifies account is empty.
// This is registered automatically via t.Cleanup() in Setup().
//
// In E2E mode: Deletes and verifies via proxy.
// In unit test mode: Deletes and verifies via direct client.
func (e *TestEnv) Cleanup(t *testing.T) {
	t.Helper()

	// Delete all tracked zones with retry logic
	if e.ProxyURL != "" {
		// E2E mode: Delete via proxy
		for _, zone := range e.Zones {
			if zone != nil {
				if err := e.deleteZoneWithRetry(t, zone.ID, true); err != nil {
					e.reportCleanupFailure(t, zone.ID, zone.Domain, err)
				} else {
					t.Logf("Deleted zone via proxy: %s (ID: %d)", zone.Domain, zone.ID)
				}
			}
		}
	} else {
		// Unit test mode: Delete via direct client
		for _, zone := range e.Zones {
			if zone != nil {
				if err := e.deleteZoneWithRetry(t, zone.ID, false); err != nil {
					e.reportCleanupFailure(t, zone.ID, zone.Domain, err)
				} else {
					t.Logf("Deleted zone directly: %s (ID: %d)", zone.Domain, zone.ID)
				}
			}
		}
	}

	// Verify cleanup: Account should be empty
	e.verifyCleanupComplete(t)

	if e.mockServer != nil {
		e.mockServer.Close()
	}
}

// deleteZoneWithRetry attempts to delete a zone with exponential backoff retry.
// Retries up to 3 times for transient failures.
func (e *TestEnv) deleteZoneWithRetry(t *testing.T, zoneID int64, viaProxy bool) error {
	t.Helper()

	const maxRetries = 3
	var lastErr error

	for attempt := 1; attempt <= maxRetries; attempt++ {
		var err error
		if viaProxy {
			err = e.deleteZoneViaProxy(t, zoneID)
		} else {
			err = e.Client.DeleteZone(e.ctx, zoneID)
		}

		if err == nil {
			if attempt > 1 {
				t.Logf("Zone %d deleted successfully after %d attempt(s)", zoneID, attempt)
			}
			return nil
		}

		lastErr = err

		// Don't retry on final attempt
		if attempt < maxRetries {
			backoff := time.Duration(attempt) * time.Second
			t.Logf("Retry %d/%d: Failed to delete zone %d, retrying in %v: %v",
				attempt, maxRetries, zoneID, backoff, err)
			time.Sleep(backoff)
		}
	}

	return fmt.Errorf("failed after %d attempts: %w", maxRetries, lastErr)
}

// reportCleanupFailure reports a cleanup failure appropriately based on test mode.
// In real mode, failures are reported as errors (t.Errorf) to make them visible.
// In mock mode, failures are logged as warnings (t.Logf) since they're non-critical.
func (e *TestEnv) reportCleanupFailure(t *testing.T, zoneID int64, zoneDomain string, err error) {
	t.Helper()

	message := fmt.Sprintf("CLEANUP FAILED: zone %d (%s) not deleted: %v",
		zoneID, zoneDomain, err)

	if e.Mode == ModeReal {
		// In real mode, cleanup failures are critical (can cause resource leaks)
		t.Errorf("%s", message)
	} else {
		// In mock mode, cleanup failures are less critical
		t.Logf("Warning: %s", message)
	}
}

// verifyCleanupComplete verifies that all our tracked zones were successfully deleted.
// For E2E mode, fails the test if the proxy still lists a zone.
// For unit tests, only logs information about cleanup status.
func (e *TestEnv) verifyCleanupComplete(t *testing.T) {
	t.Helper()

	// Track which zone IDs we created
	trackedIDs := make(map[int64]bool)
	for _, zone := range e.Zones {
		if zone != nil {
			trackedIDs[zone.ID] = true
		}
	}

	var zones []bunny.Zone
	if e.ProxyURL != "" {
		// E2E mode: Check via proxy - must be completely empty
		zones = e.listZonesViaProxy(t)
		t.Logf("Cleanup verification via proxy: found %d zones", len(zones))

		if len(zones) > 0 {
			t.Errorf("E2E cleanup failed! Still found %d zones after cleanup: %+v", len(zones), zones)
		} else {
			t.Log("✓ E2E cleanup verified via proxy: Account is empty")
		}
	} else {
		// Unit test mode: Check via direct client - just log status (don't fail)
		// Tests may intentionally create scenarios where cleanup fails
		resp, err := e.Client.ListZones(e.ctx, nil)
		if err != nil {
			t.Logf("Note: Failed to verify cleanup (may be expected): %v", err)
			return
		}
		zones = resp.Items

		// Check if any of our tracked zones still exist
		foundOurZones := []bunny.Zone{}
		otherZones := []bunny.Zone{}
		for _, zone := range zones {
			if trackedIDs[zone.ID] {
				foundOurZones = append(foundOurZones, zone)
			} else {
				otherZones = append(otherZones, zone)
			}
		}

		if len(foundOurZones) > 0 {
			t.Logf("Note: %d of our tracked zones still exist (may be expected if delete failed): %+v", len(foundOurZones), foundOurZones)
		} else {
			t.Logf("✓ Cleanup verified: All %d tracked zones deleted successfully", len(trackedIDs))
		}

		if len(otherZones) > 0 {
			t.Logf("Note: %d other zones exist (not created by this test)", len(otherZones))
		}
	}
}

// CleanupStaleZones removes orphaned zones from previous failed test runs.
// It looks for zones matching the pattern "*-bap.xyz" and deletes them.
// Failures are logged but do not cause test failure.
// Only for unit tests: it uses Client. See deleteZonesOfOtherRuns for E2E tests.
//
// For real API mode, adds resilience for eventual consistency:
// - Waits briefly after initial cleanup
// - Retries up to 3 times if stale zones remain after deletion
// - Waits 3 seconds between retries
func (e *TestEnv) CleanupStaleZones(t *testing.T) {
	const maxRetries = 3
	const retryDelay = 3 * time.Second

	for attempt := 0; attempt < maxRetries; attempt++ {
		// List all zones
		resp, err := e.Client.ListZones(e.ctx, nil)
		if err != nil {
			t.Logf("Warning: Failed to list zones for cleanup: %v", err)
			return
		}

		// Find stale zones matching our test pattern: *-bap.xyz
		staleZones := make([]bunny.Zone, 0)
		for _, zone := range resp.Items {
			if strings.HasSuffix(zone.Domain, "-bap.xyz") {
				staleZones = append(staleZones, zone)
			}
		}

		if len(staleZones) == 0 {
			if attempt > 0 {
				t.Logf("✓ Stale zones cleanup completed after %d attempt(s)", attempt)
			}
			return
		}

		t.Logf("Cleanup attempt %d: Found %d stale zone(s) to delete", attempt+1, len(staleZones))

		// Delete the stale zones
		for _, zone := range staleZones {
			if err := e.Client.DeleteZone(e.ctx, zone.ID); err != nil {
				t.Logf("Warning: Failed to clean up stale zone %s (ID: %d): %v", zone.Domain, zone.ID, err)
			} else {
				t.Logf("Cleaned up stale zone: %s (ID: %d)", zone.Domain, zone.ID)
			}
		}

		// If in real mode, wait for eventual consistency before retrying
		if e.Mode == ModeReal && attempt < maxRetries-1 {
			t.Logf("Waiting %v for eventual consistency before retry...", retryDelay)
			time.Sleep(retryDelay)
		}
	}

	// Final warning if we couldn't clean up all stale zones
	resp, err := e.Client.ListZones(e.ctx, nil)
	if err == nil {
		for _, zone := range resp.Items {
			if strings.HasSuffix(zone.Domain, "-bap.xyz") {
				t.Logf("Warning: Failed to clean up stale zone after %d attempts: %s (ID: %d)", maxRetries, zone.Domain, zone.ID)
			}
		}
	}
}

// The zones that the E2E tests make in a CI run: getZoneDomain, and the zone of
// TestE2E_CreateZone. The run ID is E2E_RUN_ID in ci.yml.
var (
	ciRunPattern  = regexp.MustCompile(`^r[0-9]+a[0-9]+$`)
	ciZonePattern = regexp.MustCompile(`^(?:[0-9]+-(r[0-9]+a[0-9]+)|(r[0-9]+a[0-9]+)-create)-bap\.xyz$`)
)

// otherRunsWait is the time bunny.net gets to stop listing deleted zones.
var otherRunsWait = 3 * time.Second

// deleteZonesOfOtherRuns deletes, via the proxy, the zones that another CI run
// left behind because it was cancelled (#519). It only logs problems:
// VerifyEmptyState then fails on what is left.
//
// It deletes nothing else. A zone of our own run means that a test does not
// clean up, and must stay visible. Outside CI it does nothing: only a CI run
// knows, by the lock in ci.yml, that no other run is still busy.
func (e *TestEnv) deleteZonesOfOtherRuns(t *testing.T) {
	t.Helper()

	if !ciRunPattern.MatchString(e.CommitHash) {
		return
	}
	e.ensureAdminToken(t)

	const maxAttempts = 3
	for range maxAttempts {
		found := false
		for _, zone := range e.listZonesViaProxy(t) {
			m := ciZonePattern.FindStringSubmatch(zone.Domain)
			if m == nil || m[1]+m[2] == e.CommitHash {
				continue
			}
			found = true
			if err := e.deleteZoneViaProxy(t, zone.ID); err != nil {
				t.Logf("Warning: could not delete zone %s (ID: %d) of another run: %v", zone.Domain, zone.ID, err)
			} else {
				t.Logf("Deleted zone %s (ID: %d), left behind by another run", zone.Domain, zone.ID)
			}
		}
		if !found {
			return
		}
		time.Sleep(otherRunsWait) // then look again
	}
}

// VerifyEmptyState verifies that no zones exist in the account before tests start.
// E2E tests check via proxy (using admin token), unit tests via Client.
// Fails the test if any zones are found - manual cleanup required.
func (e *TestEnv) VerifyEmptyState(t *testing.T) {
	t.Helper()

	var zones []bunny.Zone
	if e.ProxyURL != "" {
		// E2E mode: Check via proxy
		e.ensureAdminToken(t)
		zones = e.listZonesViaProxy(t)
		t.Logf("Verification via proxy: found %d zones", len(zones))
	} else {
		// Unit test mode: Check via direct client
		resp, err := e.Client.ListZones(e.ctx, nil)
		if err != nil {
			t.Fatalf("Failed to verify empty state: %v", err)
		}
		zones = resp.Items
		t.Logf("Verification via direct client: found %d zones", len(zones))
	}

	if len(zones) > 0 {
		t.Fatalf("Account is not empty! Found %d zones. Please delete all zones before running tests. Zones: %+v", len(zones), zones)
	}

	t.Log("✓ Empty state verified: Account has no zones")
}

// Private helpers

// setupMock initializes the test environment with a mock bunny.net server.
// If MOCKBUNNY_URL is set, uses external mockbunny server (for E2E tests).
// Otherwise creates in-process mockbunny server (for unit tests).
func (e *TestEnv) setupMock() {
	externalMockURL := os.Getenv("MOCKBUNNY_URL")
	if externalMockURL != "" {
		// Use external mockbunny (E2E Docker tests)
		e.Client = bunny.NewClient("test-key",
			bunny.WithBaseURL(externalMockURL),
		)
	} else {
		// Create in-process mockbunny (unit tests)
		e.mockServer = mockbunny.New()
		e.Client = bunny.NewClient("test-key",
			bunny.WithBaseURL(e.mockServer.URL()),
		)
	}
}

// setupReal initializes the test environment with the real bunny.net API.
// Requires BUNNY_API_KEY environment variable. Test will be skipped if not set.
func (e *TestEnv) setupReal(t *testing.T) {
	apiKey := os.Getenv("BUNNY_API_KEY")
	if apiKey == "" {
		t.Skip("BUNNY_API_KEY not set, skipping real API test")
	}

	e.Client = bunny.NewClient(apiKey)
}

// getZoneDomain generates a zone domain with the format: {index+1}-{commit-hash}-bap.xyz
func (e *TestEnv) getZoneDomain(index int) string {
	return fmt.Sprintf("%d-%s-bap.xyz", index+1, e.CommitHash)
}

// getTestMode returns the test mode from the BUNNY_TEST_MODE env var, defaulting to mock.
func getTestMode() TestMode {
	mode := os.Getenv("BUNNY_TEST_MODE")
	if mode == "" {
		return ModeMock
	}
	return TestMode(mode)
}

// runIDPattern limits E2E_RUN_ID to a short lowercase alphanumeric value, so it
// is always a safe part of a DNS label and cannot break the
// {index}-{id}-bap.xyz zone name format (no dashes, dots or whitespace).
var runIDPattern = regexp.MustCompile(`^[a-z0-9]{1,20}$`)

// getCommitHash returns the identifier used in test zone names.
//
// Order of precedence:
//  1. E2E_RUN_ID environment variable (set by CI to a value that is unique per
//     workflow run and attempt). The E2E test-runner container has no .git
//     directory (.dockerignore excludes it), so git is unavailable there.
//  2. The short Git commit hash (7 characters).
//  3. A timestamp-based ID if Git is unavailable. This only has one-second
//     resolution, so runs that start in the same second collide.
func getCommitHash() string {
	if runID := os.Getenv("E2E_RUN_ID"); runIDPattern.MatchString(runID) {
		return runID
	}

	cmd := exec.Command("git", "rev-parse", "--short", "HEAD")
	output, err := cmd.Output()
	if err != nil {
		// Fallback to timestamp if git unavailable
		return fmt.Sprintf("nogit%d", time.Now().Unix()%100000)
	}
	return strings.TrimSpace(string(output))
}

// ensureAdminToken ensures an admin token exists for E2E tests.
// Bootstrap: Creates first admin token using BUNNY_MASTER_API_KEY.
// Subsequent calls return cached token (shared across all E2E tests using same proxy).
// For fresh database tests that need explicit bootstrap control, use BootstrapAdminToken instead.
func (e *TestEnv) ensureAdminToken(t *testing.T) {
	t.Helper()

	// Check instance cache first
	if e.AdminToken != "" {
		return
	}

	// Check package-level cache ONLY if using the shared E2E proxy
	// Unit tests with MockProxyServer shouldn't share tokens
	proxyEnvURL := os.Getenv("PROXY_URL")
	if proxyEnvURL != "" && e.ProxyURL == proxyEnvURL {
		adminTokenCacheMu.Lock()
		if adminTokenCache != "" {
			e.AdminToken = adminTokenCache
			adminTokenCacheMu.Unlock()
			return
		}
		adminTokenCacheMu.Unlock()
	}

	// Bootstrap new admin token
	e.bootstrapAdminTokenFromMasterKey(t)
}

// BootstrapAdminToken explicitly bootstraps an admin token using the master key.
// Unlike ensureAdminToken, this bypasses caching and forces a new token creation.
// This is used by bootstrap flow tests that need to verify the bootstrap sequence.
// Returns the created token string.
func (e *TestEnv) BootstrapAdminToken(t *testing.T) string {
	t.Helper()
	e.bootstrapAdminTokenFromMasterKey(t)
	return e.AdminToken
}

// bootstrapAdminTokenFromMasterKey is the internal helper that creates an admin token from the master key.
func (e *TestEnv) bootstrapAdminTokenFromMasterKey(t *testing.T) {
	t.Helper()

	masterAPIKey := os.Getenv("BUNNY_MASTER_API_KEY")
	if masterAPIKey == "" {
		masterAPIKey = "test-api-key-for-mockbunny" // Default for mock mode
	}

	tokenBody := map[string]interface{}{
		"name":     fmt.Sprintf("testenv-admin-%s", e.CommitHash),
		"is_admin": true,
	}
	body, err := json.Marshal(tokenBody)
	if err != nil {
		t.Fatalf("Failed to marshal token body: %v", err)
	}

	req, err := http.NewRequest("POST", e.ProxyURL+"/admin/api/tokens", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("Failed to create request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("AccessKey", masterAPIKey)

	// In real mode the master key is the bunny.net key.
	resp, err := bunny.NoRedirects(http.DefaultClient).Do(req)
	if err != nil {
		t.Fatalf("Failed to bootstrap admin token: %v", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			t.Logf("Warning: failed to close response body: %v", closeErr)
		}
	}()

	if resp.StatusCode != http.StatusCreated {
		bodyContent, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("Failed to bootstrap admin token, got status %d (could not read body: %v)", resp.StatusCode, err)
		}
		t.Fatalf("Failed to bootstrap admin token, got status %d: %s", resp.StatusCode, string(bodyContent))
	}

	var result struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("Failed to decode admin token response: %v", err)
	}

	// Cache the token in instance
	e.AdminToken = result.Token

	// Also cache at package-level ONLY if using the shared E2E proxy
	// Unit tests with MockProxyServer shouldn't share tokens
	proxyEnvURL := os.Getenv("PROXY_URL")
	if proxyEnvURL != "" && e.ProxyURL == proxyEnvURL {
		adminTokenCacheMu.Lock()
		adminTokenCache = result.Token
		adminTokenCacheMu.Unlock()
	}

	t.Logf("Bootstrapped admin token: %s", e.AdminToken[:12]+"...")
}

// listZonesViaProxy lists all zones, on every page, via the proxy.
func (e *TestEnv) listZonesViaProxy(t *testing.T) []bunny.Zone {
	t.Helper()

	var zones []bunny.Zone
	for page := 1; ; page++ {
		result := e.listZonesPageViaProxy(t, page)
		zones = append(zones, result.Items...)
		if !result.HasMoreItems || len(result.Items) == 0 {
			return withoutCheckZones(zones)
		}
	}
}

// listZonesPageViaProxy gets one page of the zone list via the proxy.
func (e *TestEnv) listZonesPageViaProxy(t *testing.T, page int) bunny.ListZonesResponse {
	t.Helper()

	req, err := http.NewRequest("GET", fmt.Sprintf("%s/dnszone?page=%d", e.ProxyURL, page), nil)
	if err != nil {
		t.Fatalf("Failed to create request: %v", err)
	}
	req.Header.Set("AccessKey", e.AdminToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Failed to list zones via proxy: %v", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			t.Logf("Warning: failed to close response body: %v", closeErr)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		bodyContent, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("Failed to list zones, got status %d (could not read body: %v)", resp.StatusCode, err)
		}
		t.Fatalf("Failed to list zones, got status %d: %s", resp.StatusCode, string(bodyContent))
	}

	var result bunny.ListZonesResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("Failed to decode zones response: %v", err)
	}

	return result
}

// withoutCheckZones leaves out the temporary zones of a check of the scoped
// keys (internal/scopedkeys) that runs at the same time. That check deletes
// them itself.
func withoutCheckZones(zones []bunny.Zone) []bunny.Zone {
	return slices.DeleteFunc(zones, func(z bunny.Zone) bool { return scopedkeys.IsCheckZone(z.Domain) })
}

// createZoneViaProxy creates a zone via HTTP request to proxy.
func (e *TestEnv) createZoneViaProxy(t *testing.T, domain string) *bunny.Zone {
	t.Helper()

	reqBody := map[string]interface{}{
		"Domain": domain,
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		t.Fatalf("Failed to marshal request body: %v", err)
	}

	req, err := http.NewRequest("POST", e.ProxyURL+"/dnszone", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("Failed to create request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("AccessKey", e.AdminToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Failed to create zone %s via proxy: %v", domain, err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			t.Logf("Warning: failed to close response body: %v", closeErr)
		}
	}()

	if resp.StatusCode != http.StatusCreated {
		bodyContent, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("Failed to create zone, got status %d (could not read body: %v)", resp.StatusCode, err)
		}
		t.Fatalf("Failed to create zone, got status %d: %s", resp.StatusCode, string(bodyContent))
	}

	var zone bunny.Zone
	if err := json.NewDecoder(resp.Body).Decode(&zone); err != nil {
		t.Fatalf("Failed to decode zone response: %v", err)
	}

	return &zone
}

// deleteZoneViaProxy deletes a zone via HTTP request to proxy.
func (e *TestEnv) deleteZoneViaProxy(t *testing.T, id int64) error {
	t.Helper()

	req, err := http.NewRequest("DELETE", fmt.Sprintf("%s/dnszone/%d", e.ProxyURL, id), nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("AccessKey", e.AdminToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to delete zone %d via proxy: %w", id, err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			t.Logf("Warning: failed to close response body: %v", closeErr)
		}
	}()

	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		bodyContent, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("failed to delete zone, got status %d (could not read body: %w)", resp.StatusCode, err)
		}
		return fmt.Errorf("failed to delete zone, got status %d: %s", resp.StatusCode, string(bodyContent))
	}

	return nil
}

// MakeRequestWithMasterKey makes an HTTP request to the proxy using the master key.
// This is used by bootstrap flow tests to verify master key authentication behavior.
func (e *TestEnv) MakeRequestWithMasterKey(t *testing.T, method, path string, body interface{}) *http.Response {
	t.Helper()

	masterAPIKey := os.Getenv("BUNNY_MASTER_API_KEY")
	if masterAPIKey == "" {
		masterAPIKey = "test-api-key-for-mockbunny" // Default for mock mode
	}

	var bodyReader io.Reader
	if body != nil {
		if str, ok := body.(string); ok {
			bodyReader = bytes.NewBufferString(str)
		} else {
			jsonBytes, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("failed to marshal body: %v", err)
			}
			bodyReader = bytes.NewBuffer(jsonBytes)
		}
	}

	req, err := http.NewRequest(method, e.ProxyURL+path, bodyReader)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("AccessKey", masterAPIKey)

	// In real mode the master key is the bunny.net key.
	resp, err := bunny.NoRedirects(http.DefaultClient).Do(req)
	if err != nil {
		t.Fatalf("failed to make request with master key: %v", err)
	}

	return resp
}
