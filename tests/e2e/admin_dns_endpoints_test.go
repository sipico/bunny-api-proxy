//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/tests/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// proxyRequestText makes an authenticated HTTP request with text/plain content type.
// Used for endpoints like import that expect non-JSON bodies.
func proxyRequestText(t *testing.T, method, path, apiKey, body string) *http.Response {
	t.Helper()

	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}

	req, _ := http.NewRequest(method, proxyURL+path, bodyReader)
	req.Header.Set("AccessKey", apiKey)
	if body != "" {
		req.Header.Set("Content-Type", "text/plain")
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Proxy request failed: %v", err)
	}
	return resp
}

// =============================================================================
// Zone Create / Delete / Update (Admin-only DNS endpoints)
// =============================================================================

// TestE2E_CreateZone verifies creating a DNS zone through the proxy with admin token.
func TestE2E_CreateZone(t *testing.T) {
	env := testenv.Setup(t)

	// Create zone via proxy using admin token
	body, _ := json.Marshal(map[string]string{"Domain": env.CommitHash + "-create-bap.xyz"})
	resp := proxyRequest(t, "POST", "/dnszone", env.AdminToken, body)
	defer resp.Body.Close()

	require.Equal(t, http.StatusCreated, resp.StatusCode)

	var zone struct {
		ID          int64  `json:"Id"`
		Domain      string `json:"Domain"`
		Nameserver1 string `json:"Nameserver1"`
		Nameserver2 string `json:"Nameserver2"`
		SoaEmail    string `json:"SoaEmail"`
	}
	err := json.NewDecoder(resp.Body).Decode(&zone)
	require.NoError(t, err)
	require.NotZero(t, zone.ID)
	require.Equal(t, env.CommitHash+"-create-bap.xyz", zone.Domain)
	require.NotEmpty(t, zone.Nameserver1)
	require.NotEmpty(t, zone.Nameserver2)
	require.NotEmpty(t, zone.SoaEmail)

	// Register zone for cleanup
	env.Zones = append(env.Zones, &bunny.Zone{ID: zone.ID, Domain: zone.Domain})

	// Verify zone is accessible
	resp2 := proxyRequest(t, "GET", fmt.Sprintf("/dnszone/%d", zone.ID), env.AdminToken, nil)
	defer resp2.Body.Close()
	require.Equal(t, http.StatusOK, resp2.StatusCode)
}

// TestE2E_CreateZone_DuplicateDomain verifies that creating a duplicate zone returns an error.
func TestE2E_CreateZone_DuplicateDomain(t *testing.T) {
	env := testenv.Setup(t)
	zones := env.CreateTestZones(t, 1)
	zone := zones[0]

	// Try to create a zone with the same domain
	body, _ := json.Marshal(map[string]string{"Domain": zone.Domain})
	resp := proxyRequest(t, "POST", "/dnszone", env.AdminToken, body)
	defer resp.Body.Close()

	// Should not be 201
	require.NotEqual(t, http.StatusCreated, resp.StatusCode,
		"creating duplicate zone should fail")
}

// TestE2E_CreateZone_EmptyDomain verifies that creating a zone with empty domain returns 400.
func TestE2E_CreateZone_EmptyDomain(t *testing.T) {
	env := testenv.Setup(t)

	body, _ := json.Marshal(map[string]string{"Domain": ""})
	resp := proxyRequest(t, "POST", "/dnszone", env.AdminToken, body)
	defer resp.Body.Close()

	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

// TestE2E_DeleteZone verifies deleting a DNS zone through the proxy.
func TestE2E_DeleteZone(t *testing.T) {
	env := testenv.Setup(t)
	zones := env.CreateTestZones(t, 1)
	zone := zones[0]

	// Delete zone
	resp := proxyRequest(t, "DELETE", fmt.Sprintf("/dnszone/%d", zone.ID), env.AdminToken, nil)
	defer resp.Body.Close()

	require.Equal(t, http.StatusNoContent, resp.StatusCode)

	// Verify zone is gone
	resp2 := proxyRequest(t, "GET", fmt.Sprintf("/dnszone/%d", zone.ID), env.AdminToken, nil)
	defer resp2.Body.Close()
	require.Equal(t, http.StatusNotFound, resp2.StatusCode)

	// Remove from tracked zones since we already deleted it
	env.Zones = nil
}

// TestE2E_DeleteZone_NotFound verifies deleting a non-existent zone returns 404.
func TestE2E_DeleteZone_NotFound(t *testing.T) {
	env := testenv.Setup(t)

	resp := proxyRequest(t, "DELETE", "/dnszone/999999999", env.AdminToken, nil)
	defer resp.Body.Close()

	require.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// TestE2E_UpdateZone verifies updating zone settings through the proxy.
func TestE2E_UpdateZone(t *testing.T) {
	env := testenv.Setup(t)
	zones := env.CreateTestZones(t, 1)
	zone := zones[0]

	// Update zone settings (SoaEmail + LoggingEnabled are safe fields validated in explore workflow)
	body, _ := json.Marshal(map[string]interface{}{
		"SoaEmail":       "admin@test.example.com",
		"LoggingEnabled": true,
	})
	resp := proxyRequest(t, "POST", fmt.Sprintf("/dnszone/%d", zone.ID), env.AdminToken, body)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)

	var updated struct {
		ID             int64  `json:"Id"`
		SoaEmail       string `json:"SoaEmail"`
		LoggingEnabled bool   `json:"LoggingEnabled"`
	}
	err := json.NewDecoder(resp.Body).Decode(&updated)
	require.NoError(t, err)
	require.Equal(t, zone.ID, updated.ID)
	require.Equal(t, "admin@test.example.com", updated.SoaEmail)
	require.True(t, updated.LoggingEnabled)
}

// TestE2E_UpdateZone_PartialUpdate verifies that only specified fields are updated.
func TestE2E_UpdateZone_PartialUpdate(t *testing.T) {
	env := testenv.Setup(t)
	zones := env.CreateTestZones(t, 1)
	zone := zones[0]

	// Get original zone state
	resp1 := proxyRequest(t, "GET", fmt.Sprintf("/dnszone/%d", zone.ID), env.AdminToken, nil)
	defer resp1.Body.Close()
	require.Equal(t, http.StatusOK, resp1.StatusCode)

	var original struct {
		SoaEmail       string `json:"SoaEmail"`
		LoggingEnabled bool   `json:"LoggingEnabled"`
	}
	json.NewDecoder(resp1.Body).Decode(&original)

	// Update only SoaEmail (safe field validated in explore workflow)
	body, _ := json.Marshal(map[string]interface{}{
		"SoaEmail": "partial-update@test.example.com",
	})
	resp := proxyRequest(t, "POST", fmt.Sprintf("/dnszone/%d", zone.ID), env.AdminToken, body)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var updated struct {
		SoaEmail       string `json:"SoaEmail"`
		LoggingEnabled bool   `json:"LoggingEnabled"`
	}
	json.NewDecoder(resp.Body).Decode(&updated)

	require.Equal(t, "partial-update@test.example.com", updated.SoaEmail)
	require.Equal(t, original.LoggingEnabled, updated.LoggingEnabled, "LoggingEnabled should not change")
}

// TestE2E_UpdateZone_NotFound verifies updating a non-existent zone returns 404.
func TestE2E_UpdateZone_NotFound(t *testing.T) {
	env := testenv.Setup(t)

	body, _ := json.Marshal(map[string]interface{}{
		"LoggingEnabled": true,
	})
	resp := proxyRequest(t, "POST", "/dnszone/999999999", env.AdminToken, body)
	defer resp.Body.Close()

	require.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// =============================================================================
// Check Availability (Admin-only)
// =============================================================================

// TestE2E_CheckAvailability_Available verifies checking availability of an unused domain.
// Uses a commit-hash-based domain that doesn't exist in either mock or real registries.
func TestE2E_CheckAvailability_Available(t *testing.T) {
	env := testenv.Setup(t)

	// Use a commit-hash-based domain that won't exist anywhere
	domain := env.CommitHash + "-avail-bap.xyz"
	body, _ := json.Marshal(map[string]string{"Name": domain})
	resp := proxyRequest(t, "POST", "/dnszone/checkavailability", env.AdminToken, body)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)

	var result struct {
		Available bool `json:"Available"`
	}
	err := json.NewDecoder(resp.Body).Decode(&result)
	require.NoError(t, err)
	require.True(t, result.Available, "unused domain %s should be available", domain)
}

// TestE2E_CheckAvailability_Unavailable verifies checking availability of a well-known domain.
// Uses amazon.com which is unavailable on both mock (well-known list) and real API (registry check).
func TestE2E_CheckAvailability_Unavailable(t *testing.T) {
	env := testenv.Setup(t)

	body, _ := json.Marshal(map[string]string{"Name": "amazon.com"})
	resp := proxyRequest(t, "POST", "/dnszone/checkavailability", env.AdminToken, body)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)

	var result struct {
		Available bool `json:"Available"`
	}
	err := json.NewDecoder(resp.Body).Decode(&result)
	require.NoError(t, err)
	require.False(t, result.Available, "amazon.com should not be available")
}

// TestE2E_CheckAvailability_EmptyName verifies that checking availability with empty name returns 400.
func TestE2E_CheckAvailability_EmptyName(t *testing.T) {
	env := testenv.Setup(t)

	body, _ := json.Marshal(map[string]string{"Name": ""})
	resp := proxyRequest(t, "POST", "/dnszone/checkavailability", env.AdminToken, body)
	defer resp.Body.Close()

	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

// =============================================================================
// Import / Export Records (Admin-only)
// =============================================================================

// TestE2E_ImportRecords_Success verifies importing records in BIND zone file format.
// Uses the same BIND format validated in the explore workflow.
// The answer must hold bunny.net's three counts (a missing one fails), and the
// records must then be in the zone.
func TestE2E_ImportRecords_Success(t *testing.T) {
	env := testenv.Setup(t)
	zones := env.CreateTestZones(t, 1)
	zone := zones[0]

	// BIND zone file format matching explore workflow conventions
	importData := fmt.Sprintf(
		"%s. 300 IN A 1.2.3.4\n%s. 300 IN TXT \"hello world\"",
		zone.Domain, zone.Domain,
	)

	resp := proxyRequestText(t, "POST", fmt.Sprintf("/dnszone/%d/import", zone.ID), env.AdminToken, importData)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)

	answer, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.JSONEq(t, `{"RecordsSuccessful":2,"RecordsFailed":0,"RecordsSkipped":0}`, string(answer))

	// bunny.net stores the zone's own name as an empty name, and a TXT value
	// without its quotes.
	page := getRecordPage(t, env.AdminToken, zone.ID, "")
	for i := range page.Items {
		page.Items[i].ID = 0 // differs in every run
	}
	assert.Equal(t, []recordItem{
		{Type: 0, Name: "", Value: "1.2.3.4"},
		{Type: 3, Name: "", Value: "hello world"},
	}, page.Items)
}

// TestE2E_ImportRecords_ZoneNotFound verifies importing to non-existent zone returns 404.
func TestE2E_ImportRecords_ZoneNotFound(t *testing.T) {
	env := testenv.Setup(t)

	resp := proxyRequestText(t, "POST", "/dnszone/999999999/import", env.AdminToken, "test.com. 300 IN A 1.2.3.4")
	defer resp.Body.Close()

	require.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// TestE2E_ExportRecords_Success verifies exporting records in BIND zone file format.
func TestE2E_ExportRecords_Success(t *testing.T) {
	env := testenv.Setup(t)
	zones := env.CreateTestZones(t, 1)
	zone := zones[0]

	// Add a record to export
	addBody, _ := json.Marshal(map[string]interface{}{
		"Type":  0, // A
		"Name":  "www",
		"Value": "192.168.1.100",
		"Ttl":   300,
	})
	addResp := proxyRequest(t, "POST", fmt.Sprintf("/dnszone/%d/records", zone.ID), env.AdminToken, addBody)
	addResp.Body.Close()
	require.Equal(t, http.StatusCreated, addResp.StatusCode)

	// Export records
	resp := proxyRequest(t, "GET", fmt.Sprintf("/dnszone/%d/export", zone.ID), env.AdminToken, nil)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)

	// Export should return text/plain
	contentType := resp.Header.Get("Content-Type")
	require.Contains(t, contentType, "text/plain")

	// bunny.net's file name for the zone reaches the client
	require.Equal(t, "attachment; filename=zone_file_"+strings.ReplaceAll(zone.Domain, ".", "_")+".bind",
		resp.Header.Get("Content-Disposition"))

	bodyBytes, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, ";A records\r\nwww."+zone.Domain+".\tIN\t5m\tA\t192.168.1.100\t\r\n\r\n", string(bodyBytes))
}

// TestE2E_ExportRecords_EmptyZone verifies exporting from a zone with no records.
func TestE2E_ExportRecords_EmptyZone(t *testing.T) {
	env := testenv.Setup(t)
	zones := env.CreateTestZones(t, 1)
	zone := zones[0]

	resp := proxyRequest(t, "GET", fmt.Sprintf("/dnszone/%d/export", zone.ID), env.AdminToken, nil)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Empty(t, string(body), "the export of an empty zone has no body")
}

// TestE2E_ExportRecords_ZoneNotFound verifies exporting from non-existent zone returns 404.
func TestE2E_ExportRecords_ZoneNotFound(t *testing.T) {
	env := testenv.Setup(t)

	resp := proxyRequest(t, "GET", "/dnszone/999999999/export", env.AdminToken, nil)
	defer resp.Body.Close()

	require.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// =============================================================================
// DNSSEC Enable / Disable (Admin-only)
// =============================================================================

// TestE2E_EnableDNSSEC_Success verifies enabling DNSSEC through the proxy.
// The real bunny.net API may not immediately enable DNSSEC for freshly created
// test zones (requires proper NS delegation). The explore workflow validated this
// endpoint with established domains where DnsSecEnabled=true and all fields populated.
// For test zones, we verify the proxy forwards correctly and returns a valid response.
func TestE2E_EnableDNSSEC_Success(t *testing.T) {
	env := testenv.Setup(t)
	zones := env.CreateTestZones(t, 1)
	zone := zones[0]

	resp := proxyRequest(t, "POST", fmt.Sprintf("/dnszone/%d/dnssec", zone.ID), env.AdminToken, nil)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)

	var result map[string]interface{}
	err := json.NewDecoder(resp.Body).Decode(&result)
	require.NoError(t, err)
	// Verify the response contains the expected DNSSEC fields (values may differ
	// between mock and real API for fresh test zones)
	_, hasEnabled := result["Enabled"]
	require.True(t, hasEnabled, "response should contain Enabled field")
	t.Logf("DNSSEC response: Enabled=%v, Algorithm=%v", result["Enabled"], result["Algorithm"])
}

// TestE2E_DisableDNSSEC_Success verifies disabling DNSSEC through the proxy.
func TestE2E_DisableDNSSEC_Success(t *testing.T) {
	env := testenv.Setup(t)
	zones := env.CreateTestZones(t, 1)
	zone := zones[0]

	// Enable first
	enableResp := proxyRequest(t, "POST", fmt.Sprintf("/dnszone/%d/dnssec", zone.ID), env.AdminToken, nil)
	enableResp.Body.Close()
	require.Equal(t, http.StatusOK, enableResp.StatusCode)

	// Now disable
	resp := proxyRequest(t, "DELETE", fmt.Sprintf("/dnszone/%d/dnssec", zone.ID), env.AdminToken, nil)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)

	var result map[string]any
	err := json.NewDecoder(resp.Body).Decode(&result)
	require.NoError(t, err)
	require.Equal(t, false, result["Enabled"], "DNSSEC should be disabled")
	// Without DNSSEC these fields are null, not an empty text.
	for _, field := range []string{"DsRecord", "Digest", "DigestType", "PublicKey"} {
		value, present := result[field]
		assert.True(t, present, "%s is missing", field)
		assert.Nil(t, value, "%s should be null", field)
	}
}

// TestE2E_EnableDNSSEC_ZoneNotFound verifies enabling DNSSEC on non-existent zone returns 404.
func TestE2E_EnableDNSSEC_ZoneNotFound(t *testing.T) {
	env := testenv.Setup(t)

	resp := proxyRequest(t, "POST", "/dnszone/999999999/dnssec", env.AdminToken, nil)
	defer resp.Body.Close()

	require.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// TestE2E_DisableDNSSEC_ZoneNotFound verifies disabling DNSSEC on non-existent zone returns 404.
func TestE2E_DisableDNSSEC_ZoneNotFound(t *testing.T) {
	env := testenv.Setup(t)

	resp := proxyRequest(t, "DELETE", "/dnszone/999999999/dnssec", env.AdminToken, nil)
	defer resp.Body.Close()

	require.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// =============================================================================
// Statistics (Admin-only)
// =============================================================================

// TestE2E_GetStatistics_Success verifies retrieving zone statistics through the proxy.
func TestE2E_GetStatistics_Success(t *testing.T) {
	env := testenv.Setup(t)
	zones := env.CreateTestZones(t, 1)
	zone := zones[0]

	resp := proxyRequest(t, "GET", fmt.Sprintf("/dnszone/%d/statistics", zone.ID), env.AdminToken, nil)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)

	var result struct {
		TotalQueriesServed       int64            `json:"TotalQueriesServed"`
		QueriesServedChart       map[string]int64 `json:"QueriesServedChart"`
		QueriesByTypeChart       map[string]int64 `json:"QueriesByTypeChart"`
		NormalQueriesServedChart map[string]int64 `json:"NormalQueriesServedChart"`
		SmartQueriesServedChart  map[string]int64 `json:"SmartQueriesServedChart"`
	}
	err := json.NewDecoder(resp.Body).Decode(&result)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, result.TotalQueriesServed, int64(0), "TotalQueriesServed should be non-negative")
}

// TestE2E_GetStatistics_ZoneNotFound verifies getting statistics for non-existent zone returns 404.
func TestE2E_GetStatistics_ZoneNotFound(t *testing.T) {
	env := testenv.Setup(t)

	resp := proxyRequest(t, "GET", "/dnszone/999999999/statistics", env.AdminToken, nil)
	defer resp.Body.Close()

	require.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// =============================================================================
// DNS Scan (Admin-only)
// =============================================================================

// TestE2E_TriggerScan_Success verifies triggering a DNS scan through the proxy.
// Uses POST /dnszone/records/scan with domain in body (matches real bunny.net API).
// The answer has the ID of the scan job and its status, no records.
func TestE2E_TriggerScan_Success(t *testing.T) {
	env := testenv.Setup(t)
	zones := env.CreateTestZones(t, 1)
	zone := zones[0]

	// Trigger scan with domain in body
	body, _ := json.Marshal(map[string]string{"Domain": zone.Domain})
	resp := proxyRequest(t, "POST", "/dnszone/records/scan", env.AdminToken, body)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)

	var result map[string]any
	err := json.NewDecoder(resp.Body).Decode(&result)
	require.NoError(t, err)
	assert.NotEmpty(t, result["JobId"], "JobId")
	assert.EqualValues(t, 0, result["Status"], "a new scan is pending")
	assert.NotContains(t, result, "Records")
}

// TestE2E_TriggerScan_ByZoneID verifies that a scan can be started with the ID
// of a zone, but not with an ID and a domain.
func TestE2E_TriggerScan_ByZoneID(t *testing.T) {
	env := testenv.Setup(t)
	zone := env.CreateTestZones(t, 1)[0]

	resp := proxyRequest(t, "POST", "/dnszone/records/scan", env.AdminToken, fmt.Appendf(nil, `{"ZoneId":%d}`, zone.ID))
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var result map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
	assert.NotEmpty(t, result["JobId"], "JobId")

	both := proxyRequest(t, "POST", "/dnszone/records/scan", env.AdminToken, fmt.Appendf(nil, `{"ZoneId":%d,"Domain":%q}`, zone.ID, zone.Domain))
	defer both.Body.Close()
	assert.Equal(t, http.StatusBadRequest, both.StatusCode)
}

// TestE2E_TriggerScan_UnknownDomain verifies triggering scan for a domain not in the account.
// The real bunny.net API accepts any domain and returns 200, and so does the mock.
func TestE2E_TriggerScan_UnknownDomain(t *testing.T) {
	env := testenv.Setup(t)

	body, _ := json.Marshal(map[string]string{"Domain": "nonexistent-domain-for-scan.xyz"})
	resp := proxyRequest(t, "POST", "/dnszone/records/scan", env.AdminToken, body)
	defer resp.Body.Close()

	// Both mock and real API return 200 for any domain
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

// TestE2E_GetScanResult_Success verifies the full scan lifecycle through the proxy.
// Triggers a scan, then polls GET /dnszone/{id}/records/scan for results.
// The scan is async: Status 0 (Pending) → 1 (InProgress) → 2 (Completed).
func TestE2E_GetScanResult_Success(t *testing.T) {
	env := testenv.Setup(t)
	zones := env.CreateTestZones(t, 1)
	zone := zones[0]

	// Trigger scan first
	triggerBody, _ := json.Marshal(map[string]string{"Domain": zone.Domain})
	triggerResp := proxyRequest(t, "POST", "/dnszone/records/scan", env.AdminToken, triggerBody)
	defer triggerResp.Body.Close()
	require.Equal(t, http.StatusOK, triggerResp.StatusCode)
	var job struct {
		JobID string `json:"JobId"`
	}
	require.NoError(t, json.NewDecoder(triggerResp.Body).Decode(&job))
	require.NotEmpty(t, job.JobID)

	// Poll for result — the scan is async, so we may need to wait
	// Use exponential backoff to handle variable DNS scan times (especially on real API)
	var finalStatus int
	maxAttempts := 10
	backoff := 500 * time.Millisecond
	maxBackoff := 5 * time.Second

	for i := 0; i < maxAttempts; i++ {
		resp := proxyRequest(t, "GET", fmt.Sprintf("/dnszone/%d/records/scan", zone.ID), env.AdminToken, nil)

		var result struct {
			JobID       string           `json:"JobId"`
			ZoneID      int64            `json:"ZoneId"`
			Status      int              `json:"Status"`
			CreatedAt   string           `json:"CreatedAt"`
			CompletedAt *string          `json:"CompletedAt"`
			Records     []map[string]any `json:"Records"` // nil when null
		}
		err := json.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()
		require.NoError(t, err)

		require.Equal(t, job.JobID, result.JobID, "the result is of the scan that was triggered")
		require.Equal(t, zone.ID, result.ZoneID)
		require.NotEmpty(t, result.CreatedAt)
		if result.Status == 1 || result.Status == 2 { // measured for these two
			finished := result.Status == 2
			require.Equal(t, finished, result.CompletedAt != nil, "CompletedAt is null until the scan is finished")
			require.Equal(t, finished, result.Records != nil, "Records is null until the scan is finished")
		}

		finalStatus = result.Status
		if result.Status == 2 {
			// Completed
			t.Logf("Scan completed after %d poll(s)", i+1)
			break
		}
		// Wait before next poll with exponential backoff
		time.Sleep(backoff)
		// Double backoff for next iteration, capped at maxBackoff
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}

	// Status should reach 2 (Completed) or at least be non-zero
	assert.GreaterOrEqual(t, finalStatus, 1, "scan should progress beyond Pending")
}

// TestE2E_GetScanResult_ZoneNotFound verifies getting scan result for non-existent zone returns 404.
func TestE2E_GetScanResult_ZoneNotFound(t *testing.T) {
	env := testenv.Setup(t)

	resp := proxyRequest(t, "GET", "/dnszone/999999999/records/scan", env.AdminToken, nil)
	defer resp.Body.Close()

	require.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// =============================================================================
// Certificate Issuance (Admin-only)
// =============================================================================

// TestE2E_IssueCertificate_NotDelegated verifies that bunny.net's refusal
// reaches the client: the domains of the test zones are not delegated to
// bunny.net, so it issues no certificate for them.
func TestE2E_IssueCertificate_NotDelegated(t *testing.T) {
	env := testenv.Setup(t)
	zones := env.CreateTestZones(t, 1)
	zone := zones[0]

	body, _ := json.Marshal(map[string]string{"Domain": "*." + zone.Domain})
	resp := proxyRequest(t, "POST", fmt.Sprintf("/dnszone/%d/certificate/issue", zone.ID), env.AdminToken, body)
	defer resp.Body.Close()

	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	var result struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
	require.Equal(t, "DNS Zone not pointing at Bunny Nameservers - "+zone.Domain, result.Error)
}

// TestE2E_IssueCertificate_ZoneNotFound verifies issuing cert for non-existent zone returns 404.
func TestE2E_IssueCertificate_ZoneNotFound(t *testing.T) {
	env := testenv.Setup(t)

	body, _ := json.Marshal(map[string]string{"Domain": "*.nonexistent.com"})
	resp := proxyRequest(t, "POST", "/dnszone/999999999/certificate/issue", env.AdminToken, body)
	defer resp.Body.Close()

	require.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// =============================================================================
// Scoped Token Cannot Access Admin-Only DNS Endpoints
// =============================================================================

// TestE2E_ScopedTokenCannotAccessAdminDNSEndpoints verifies that scoped (non-admin)
// tokens receive 403 Forbidden when accessing admin-only DNS endpoints.
func TestE2E_ScopedTokenCannotAccessAdminDNSEndpoints(t *testing.T) {
	env := testenv.Setup(t)
	zones := env.CreateTestZones(t, 1)
	zone := zones[0]

	scopedKey := createScopedKey(t, env.AdminToken, zone.ID)

	// Each test verifies a scoped token gets 403 on an admin-only endpoint
	tests := []struct {
		name   string
		method string
		path   string
		body   []byte
	}{
		{
			name:   "CreateZone",
			method: "POST",
			path:   "/dnszone",
			body:   []byte(`{"Domain":"should-not-create.xyz"}`),
		},
		{
			name:   "UpdateZone",
			method: "POST",
			path:   fmt.Sprintf("/dnszone/%d", zone.ID),
			body:   []byte(`{"LoggingEnabled":true}`),
		},
		{
			name:   "CheckAvailability",
			method: "POST",
			path:   "/dnszone/checkavailability",
			body:   []byte(`{"Name":"test.com"}`),
		},
		{
			name:   "ImportRecords",
			method: "POST",
			path:   fmt.Sprintf("/dnszone/%d/import", zone.ID),
			body:   []byte("test.com. 300 IN A 1.2.3.4"),
		},
		{
			name:   "ExportRecords",
			method: "GET",
			path:   fmt.Sprintf("/dnszone/%d/export", zone.ID),
		},
		{
			name:   "EnableDNSSEC",
			method: "POST",
			path:   fmt.Sprintf("/dnszone/%d/dnssec", zone.ID),
		},
		{
			name:   "DisableDNSSEC",
			method: "DELETE",
			path:   fmt.Sprintf("/dnszone/%d/dnssec", zone.ID),
		},
		{
			name:   "IssueCertificate",
			method: "POST",
			path:   fmt.Sprintf("/dnszone/%d/certificate/issue", zone.ID),
			body:   []byte(`{"Domain":"*.test.com"}`),
		},
		{
			name:   "GetStatistics",
			method: "GET",
			path:   fmt.Sprintf("/dnszone/%d/statistics", zone.ID),
		},
		{
			name:   "TriggerScan",
			method: "POST",
			path:   "/dnszone/records/scan",
			body:   []byte(fmt.Sprintf(`{"Domain":"%s"}`, zone.Domain)),
		},
		{
			name:   "GetScanResult",
			method: "GET",
			path:   fmt.Sprintf("/dnszone/%d/records/scan", zone.ID),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := proxyRequest(t, tt.method, tt.path, scopedKey, tt.body)
			defer resp.Body.Close()

			require.Equal(t, http.StatusForbidden, resp.StatusCode,
				"scoped token should get 403 on admin-only endpoint %s %s", tt.method, tt.path)
		})
	}
}
