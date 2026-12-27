package mockbunny

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

func TestSetNextError_SingleError(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()

	// Add a zone first
	zoneID := s.AddZone("example.com")

	// Schedule a 503 error for the next request
	s.SetNextError(http.StatusServiceUnavailable, "Service Unavailable", 1)

	// Request should fail with 503
	resp, err := http.Get(fmt.Sprintf("%s/dnszone/%d", s.URL(), zoneID))
	if err != nil {
		t.Fatalf("failed to get zone: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("expected status %d, got %d", http.StatusServiceUnavailable, resp.StatusCode)
	}

	// Next request should succeed
	resp2, err := http.Get(fmt.Sprintf("%s/dnszone/%d", s.URL(), zoneID))
	if err != nil {
		t.Fatalf("failed to get zone: %v", err)
	}
	defer resp2.Body.Close()

	if resp2.StatusCode != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, resp2.StatusCode)
	}
}

func TestSetNextError_MultipleErrors(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()

	zoneID := s.AddZone("example.com")

	// Schedule 3 consecutive 500 errors
	s.SetNextError(http.StatusInternalServerError, "Internal Server Error", 3)

	// First 3 requests should fail
	for i := range 3 {
		resp, err := http.Get(fmt.Sprintf("%s/dnszone/%d", s.URL(), zoneID))
		if err != nil {
			t.Fatalf("request %d failed: %v", i+1, err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusInternalServerError {
			t.Errorf("request %d: expected status %d, got %d", i+1, http.StatusInternalServerError, resp.StatusCode)
		}
	}

	// Fourth request should succeed
	resp, err := http.Get(fmt.Sprintf("%s/dnszone/%d", s.URL(), zoneID))
	if err != nil {
		t.Fatalf("request 4 failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("request 4: expected status %d, got %d", http.StatusOK, resp.StatusCode)
	}
}

func TestSetNextError_ErrorMessage(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()

	zoneID := s.AddZone("example.com")

	// Schedule error with custom message
	s.SetNextError(http.StatusServiceUnavailable, "Maintenance in progress", 1)

	resp, err := http.Get(fmt.Sprintf("%s/dnszone/%d", s.URL(), zoneID))
	if err != nil {
		t.Fatalf("failed to get zone: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read body: %v", err)
	}

	bodyStr := string(body)
	if !bytes.Contains(body, []byte("Maintenance in progress")) {
		t.Errorf("expected message 'Maintenance in progress' in response, got: %s", bodyStr)
	}
}

// getZoneTimed sends GET /dnszone/{id} to the server's handler and returns the
// answer and how long it took. The clock is that of testing/synctest: only the
// injected latency takes time, however busy the machine is.
func getZoneTimed(t *testing.T, s *Server, zoneID int64) (w *httptest.ResponseRecorder, elapsed time.Duration) {
	t.Helper()
	w = httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/dnszone/%d", zoneID), nil)
	synctest.Test(t, func(*testing.T) {
		start := time.Now()
		s.Handler().ServeHTTP(w, r)
		elapsed = time.Since(start)
	})
	return w, elapsed
}

func TestSetLatency(t *testing.T) {
	t.Parallel()
	for _, count := range []int{1, 2} {
		s := New()
		defer s.Close()
		zoneID := s.AddZone("example.com")
		s.SetLatency(100*time.Millisecond, count)

		for i := range count + 1 {
			want := 100 * time.Millisecond
			if i == count { // one request more than has latency
				want = 0
			}
			if w, elapsed := getZoneTimed(t, s, zoneID); w.Code != http.StatusOK || elapsed != want {
				t.Errorf("latency for %d requests, request %d: status %d after %v, want 200 after %v", count, i+1, w.Code, elapsed, want)
			}
		}
	}
}

func TestSetRateLimit_SuccessfulThenLimit(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()

	zoneID := s.AddZone("example.com")

	// Rate limit after 2 successful requests
	s.SetRateLimit(2)

	// First 2 requests should succeed
	for i := range 2 {
		resp, err := http.Get(fmt.Sprintf("%s/dnszone/%d", s.URL(), zoneID))
		if err != nil {
			t.Fatalf("request %d failed: %v", i+1, err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Errorf("request %d: expected status %d, got %d", i+1, http.StatusOK, resp.StatusCode)
		}
	}

	// Third request should be rate limited
	resp, err := http.Get(fmt.Sprintf("%s/dnszone/%d", s.URL(), zoneID))
	if err != nil {
		t.Fatalf("request 3 failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("request 3: expected status %d, got %d", http.StatusTooManyRequests, resp.StatusCode)
	}

	// Fourth request should also be rate limited (rate limit persists)
	resp2, err := http.Get(fmt.Sprintf("%s/dnszone/%d", s.URL(), zoneID))
	if err != nil {
		t.Fatalf("request 4 failed: %v", err)
	}
	defer resp2.Body.Close()

	if resp2.StatusCode != http.StatusTooManyRequests {
		t.Errorf("request 4: expected status %d, got %d", http.StatusTooManyRequests, resp2.StatusCode)
	}
}

func TestSetMalformedResponse_InvalidJSON(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()

	zoneID := s.AddZone("example.com")

	// Schedule 1 malformed response
	s.SetMalformedResponse(1)

	resp, err := http.Get(fmt.Sprintf("%s/dnszone/%d", s.URL(), zoneID))
	if err != nil {
		t.Fatalf("failed to get zone: %v", err)
	}
	defer resp.Body.Close()

	// Should return 200 but with invalid JSON
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read body: %v", err)
	}

	// Try to unmarshal - should fail
	var zone Zone
	if err := json.Unmarshal(body, &zone); err == nil {
		t.Errorf("expected malformed JSON to fail unmarshal, but it succeeded")
	}
}

func TestSetMalformedResponse_Multiple(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()

	zoneID := s.AddZone("example.com")

	// Schedule 2 malformed responses
	s.SetMalformedResponse(2)

	for i := range 2 {
		resp, err := http.Get(fmt.Sprintf("%s/dnszone/%d", s.URL(), zoneID))
		if err != nil {
			t.Fatalf("request %d failed: %v", i+1, err)
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("failed to read body: %v", err)
		}

		var zone Zone
		if err := json.Unmarshal(body, &zone); err == nil {
			t.Errorf("request %d: expected malformed JSON to fail unmarshal, but it succeeded", i+1)
		}
	}

	// Third request should return valid JSON
	resp, err := http.Get(fmt.Sprintf("%s/dnszone/%d", s.URL(), zoneID))
	if err != nil {
		t.Fatalf("request 3 failed: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read body: %v", err)
	}

	var zone Zone
	if err := json.Unmarshal(body, &zone); err != nil {
		t.Errorf("request 3: expected valid JSON, got error: %v, body: %s", err, string(body))
	}
}

func TestAdminReset_ClearFailureState(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()

	zoneID := s.AddZone("example.com")

	// Schedule failures
	s.SetNextError(http.StatusServiceUnavailable, "Service Unavailable", 5)
	s.SetLatency(100*time.Millisecond, 5)
	s.SetRateLimit(0) // Immediate rate limit
	s.SetMalformedResponse(5)

	// Verify that failures are active before reset
	resp, err := http.Get(fmt.Sprintf("%s/dnszone/%d", s.URL(), zoneID))
	if err != nil {
		t.Fatalf("failed to get zone: %v", err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("expected error before reset, got %d", resp.StatusCode)
	}

	// Reset via admin endpoint
	req, err := http.NewRequest("DELETE", fmt.Sprintf("%s/admin/reset", s.URL()), nil)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}
	client := &http.Client{}
	resetResp, err := client.Do(req)
	if err != nil {
		t.Fatalf("failed to reset: %v", err)
	}
	defer resetResp.Body.Close()

	if resetResp.StatusCode != http.StatusNoContent {
		t.Errorf("expected reset status %d, got %d", http.StatusNoContent, resetResp.StatusCode)
	}

	// Add zone again after reset
	zoneID2 := s.AddZone("example.com")

	// Now request should succeed without errors/latency/rate-limit
	w, elapsed := getZoneTimed(t, s, zoneID2)
	if w.Code != http.StatusOK || elapsed != 0 {
		t.Errorf("status %d after %v, want 200 without latency", w.Code, elapsed)
	}

	// Response should be valid JSON
	var zone Zone
	if err := json.Unmarshal(w.Body.Bytes(), &zone); err != nil {
		t.Errorf("expected valid JSON, got error: %v", err)
	}
}

func TestFailureInjection_CombinedScenario(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()

	zoneID := s.AddZone("example.com")

	// Inject error first
	s.SetNextError(http.StatusInternalServerError, "Error", 1)

	// First request fails
	resp1, _ := http.Get(fmt.Sprintf("%s/dnszone/%d", s.URL(), zoneID))
	if resp1.StatusCode != http.StatusInternalServerError {
		t.Errorf("request 1: expected 500, got %d", resp1.StatusCode)
	}
	resp1.Body.Close()

	// Schedule latency for next 2 requests
	s.SetLatency(50*time.Millisecond, 2)

	// Next 2 requests should have latency, the one after them not
	for i, want := range []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 0} {
		if w, elapsed := getZoneTimed(t, s, zoneID); w.Code != http.StatusOK || elapsed != want {
			t.Errorf("request %d: status %d after %v, want 200 after %v", i+2, w.Code, elapsed, want)
		}
	}
}

// TestZoneFailure checks that only the requests for the failing zone fail, and
// only until the failure ends.
func TestZoneFailure(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	failing, healthy := s.AddZone("failing.example"), s.AddZone("healthy.example")
	set := func(zone, body string, want int) {
		t.Helper()
		if status, _, answer := call(t, s, "POST", "/admin/zones/"+zone+"/failure", body); status != want {
			t.Errorf("zone %s, body %s: got %d %q, want %d", zone, body, status, answer, want)
		}
	}
	for _, tt := range []struct{ set, want int }{{503, 503}, {429, 429}, {0, 200}} {
		want := tt.want
		set(fmt.Sprint(failing), fmt.Sprintf(`{"status":%d}`, tt.set), http.StatusNoContent)
		for _, path := range []string{"", "/records"} {
			if status, _, body := call(t, s, "GET", fmt.Sprintf("/dnszone/%d%s", failing, path), ""); status != want {
				t.Errorf("failing zone%s: got %d %q, want %d", path, status, body, want)
			}
		}
		if status, _, body := call(t, s, "GET", fmt.Sprintf("/dnszone/%d", healthy), ""); status != http.StatusOK {
			t.Errorf("healthy zone: got %d %q", status, body)
		}
	}

	set("abc", `{"status":503}`, http.StatusBadRequest)
	set(fmt.Sprint(failing), `{`, http.StatusBadRequest)
	set(fmt.Sprint(failing), `{"status":200}`, http.StatusBadRequest)
	set("999", `{"status":503}`, http.StatusNotFound)
}

// TestDeleteZone_DeletesScan checks that a mockbunny that runs for hours does
// not keep the scans of deleted zones.
func TestDeleteZone_DeletesScan(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	id := s.AddZone("example.com")
	s.StartScan(id)
	if status, _, body := call(t, s, "DELETE", fmt.Sprintf("/dnszone/%d", id), ""); status != http.StatusNoContent {
		t.Fatalf("got %d %q", status, body)
	}
	if n := len(s.state.scans); n != 0 {
		t.Errorf("%d scans left", n)
	}
}
