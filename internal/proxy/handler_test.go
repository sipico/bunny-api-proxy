package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// mockBunnyClient implements BunnyClient for testing with customizable behavior
type mockBunnyClient struct {
	listZonesFunc             func(context.Context, *bunny.ListZonesOptions) (*bunny.ListZonesResponse, error)
	createZoneFunc            func(context.Context, string) (*bunny.Zone, error)
	getZoneFunc               func(context.Context, int64) (*bunny.Zone, error)
	listRecordsFunc           func(context.Context, int64, *bunny.ListRecordsOptions) (*bunny.ListRecordsResponse, error)
	deleteZoneFunc            func(context.Context, int64) error
	updateZoneFunc            func(context.Context, int64, *bunny.UpdateZoneRequest) (*bunny.Zone, error)
	addRecordFunc             func(context.Context, int64, *bunny.AddRecordRequest) (*bunny.Record, error)
	updateRecordFunc          func(context.Context, int64, int64, *bunny.AddRecordRequest) (*bunny.Record, error)
	deleteRecordFunc          func(context.Context, int64, int64) error
	checkZoneAvailabilityFunc func(context.Context, string) (*bunny.CheckAvailabilityResponse, error)
	importRecordsFunc         func(context.Context, int64, io.Reader, string) (*bunny.ImportRecordsResponse, error)
	exportRecordsFunc         func(context.Context, int64) (*bunny.ExportRecordsResponse, error)
	enableDNSSECFunc          func(context.Context, int64) (*bunny.DNSSECResponse, error)
	disableDNSSECFunc         func(context.Context, int64) (*bunny.DNSSECResponse, error)
	issueCertificateFunc      func(context.Context, int64, string) error
	getZoneStatisticsFunc     func(context.Context, int64, string, string) (*bunny.ZoneStatisticsResponse, error)
	triggerDNSScanFunc        func(context.Context, *bunny.DNSScanRequest) (*bunny.DNSScanTriggerResponse, error)
	getDNSScanResultFunc      func(context.Context, int64) (*bunny.DNSScanResult, error)
}

func (m *mockBunnyClient) ListZones(ctx context.Context, opts *bunny.ListZonesOptions) (*bunny.ListZonesResponse, error) {
	if m.listZonesFunc != nil {
		return m.listZonesFunc(ctx, opts)
	}
	return nil, nil
}

func (m *mockBunnyClient) CreateZone(ctx context.Context, domain string) (*bunny.Zone, error) {
	if m.createZoneFunc != nil {
		return m.createZoneFunc(ctx, domain)
	}
	return nil, nil
}

func (m *mockBunnyClient) GetZoneKeeping(ctx context.Context, id int64, keep func(*bunny.Record) bool, few bool) (*bunny.Zone, error) {
	if m.getZoneFunc == nil {
		return nil, nil
	}
	zone, err := m.getZoneFunc(ctx, id)
	if zone == nil || zone.Records == nil || keep == nil && !few {
		return zone, err
	}
	if keep == nil {
		return nil, errors.New("few, but it keeps all records")
	}
	kept := *zone
	kept.Records = []bunny.Record{}
	for _, record := range zone.Records {
		if keep(&record) {
			kept.Records = append(kept.Records, record)
		}
	}
	if few && len(kept.Records) > 2 { // two can have the same ID
		return nil, fmt.Errorf("few, but it keeps %d records", len(kept.Records))
	}
	return &kept, err
}

func (m *mockBunnyClient) ListRecords(ctx context.Context, zoneID int64, opts *bunny.ListRecordsOptions) (*bunny.ListRecordsResponse, error) {
	if m.listRecordsFunc != nil {
		return m.listRecordsFunc(ctx, zoneID, opts)
	}
	return &bunny.ListRecordsResponse{}, nil
}

func (m *mockBunnyClient) DeleteZone(ctx context.Context, id int64) error {
	if m.deleteZoneFunc != nil {
		return m.deleteZoneFunc(ctx, id)
	}
	return nil
}

func (m *mockBunnyClient) UpdateZone(ctx context.Context, id int64, req *bunny.UpdateZoneRequest) (*bunny.Zone, error) {
	if m.updateZoneFunc != nil {
		return m.updateZoneFunc(ctx, id, req)
	}
	return nil, nil
}

func (m *mockBunnyClient) AddRecord(ctx context.Context, zoneID int64, req *bunny.AddRecordRequest) (*bunny.Record, error) {
	if m.addRecordFunc != nil {
		return m.addRecordFunc(ctx, zoneID, req)
	}
	return nil, nil
}

func (m *mockBunnyClient) UpdateRecord(ctx context.Context, zoneID, recordID int64, req *bunny.AddRecordRequest) (*bunny.Record, error) {
	if m.updateRecordFunc != nil {
		return m.updateRecordFunc(ctx, zoneID, recordID, req)
	}
	return nil, nil
}

func (m *mockBunnyClient) DeleteRecord(ctx context.Context, zoneID, recordID int64) error {
	if m.deleteRecordFunc != nil {
		return m.deleteRecordFunc(ctx, zoneID, recordID)
	}
	return nil
}

func (m *mockBunnyClient) CheckZoneAvailability(ctx context.Context, name string) (*bunny.CheckAvailabilityResponse, error) {
	if m.checkZoneAvailabilityFunc != nil {
		return m.checkZoneAvailabilityFunc(ctx, name)
	}
	return nil, nil
}

func (m *mockBunnyClient) ImportRecords(ctx context.Context, zoneID int64, body io.Reader, contentType string) (*bunny.ImportRecordsResponse, error) {
	if m.importRecordsFunc != nil {
		return m.importRecordsFunc(ctx, zoneID, body, contentType)
	}
	return nil, nil
}

func (m *mockBunnyClient) ExportRecords(ctx context.Context, zoneID int64) (*bunny.ExportRecordsResponse, error) {
	if m.exportRecordsFunc != nil {
		return m.exportRecordsFunc(ctx, zoneID)
	}
	return nil, nil
}

func (m *mockBunnyClient) EnableDNSSEC(ctx context.Context, zoneID int64) (*bunny.DNSSECResponse, error) {
	if m.enableDNSSECFunc != nil {
		return m.enableDNSSECFunc(ctx, zoneID)
	}
	return nil, nil
}

func (m *mockBunnyClient) DisableDNSSEC(ctx context.Context, zoneID int64) (*bunny.DNSSECResponse, error) {
	if m.disableDNSSECFunc != nil {
		return m.disableDNSSECFunc(ctx, zoneID)
	}
	return nil, nil
}

// newTestRequest creates a test request of an admin with Chi URL parameters
func newTestRequest(method, path string, body io.Reader, params map[string]string) *http.Request {
	r := httptest.NewRequest(method, path, body)

	// Add Chi URL params to context
	rctx := chi.NewRouteContext()
	for k, v := range params {
		rctx.URLParams.Add(k, v)
	}
	r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))

	return asAdmin(r)
}

// asAdmin returns r as the authentication passes it on for an admin.
func asAdmin(r *http.Request) *http.Request {
	return r.WithContext(auth.WithAdmin(r.Context(), true))
}

// newTestRequestWithKeyInfo creates a GET test request with Chi URL parameters and KeyInfo in context
func newTestRequestWithKeyInfo(path string, params map[string]string, keyInfo *auth.KeyInfo) *http.Request {
	r := newTestRequest(http.MethodGet, path, nil, params)

	// Convert KeyInfo to Token and Permissions for the new context model
	token := &storage.Token{
		ID:      keyInfo.KeyID,
		Name:    keyInfo.KeyName,
		IsAdmin: false, // Tests can override if needed
	}
	ctx := auth.WithToken(r.Context(), token)
	ctx = auth.WithAdmin(ctx, false)
	ctx = auth.WithPermissions(ctx, keyInfo.Permissions)
	return r.WithContext(ctx)
}

// TestNewHandler_WithLogger tests handler creation with non-nil logger
func (m *mockBunnyClient) IssueCertificate(ctx context.Context, zoneID int64, domain string) error {
	if m.issueCertificateFunc != nil {
		return m.issueCertificateFunc(ctx, zoneID, domain)
	}
	return nil
}

func (m *mockBunnyClient) GetZoneStatistics(ctx context.Context, zoneID int64, dateFrom, dateTo string) (*bunny.ZoneStatisticsResponse, error) {
	if m.getZoneStatisticsFunc != nil {
		return m.getZoneStatisticsFunc(ctx, zoneID, dateFrom, dateTo)
	}
	return nil, nil
}

func (m *mockBunnyClient) TriggerDNSScan(ctx context.Context, req *bunny.DNSScanRequest) (*bunny.DNSScanTriggerResponse, error) {
	if m.triggerDNSScanFunc != nil {
		return m.triggerDNSScanFunc(ctx, req)
	}
	return nil, nil
}

func (m *mockBunnyClient) GetDNSScanResult(ctx context.Context, zoneID int64) (*bunny.DNSScanResult, error) {
	if m.getDNSScanResultFunc != nil {
		return m.getDNSScanResultFunc(ctx, zoneID)
	}
	return nil, nil
}

func TestNewHandler_WithLogger(t *testing.T) {
	t.Parallel()
	logger := slog.New(slog.NewTextHandler(nil, nil))
	client := &mockBunnyClient{}

	handler := NewHandler(client, logger)

	if handler == nil {
		t.Fatalf("expected non-nil handler, got nil")
		return
	}
	if handler.logger != logger {
		t.Errorf("expected handler.logger to be the provided logger")
	}
	if handler.client != client {
		t.Errorf("expected handler.client to be the provided client")
	}
}

// TestNewHandler_NilLogger tests handler creation with nil logger
func TestNewHandler_NilLogger(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}

	handler := NewHandler(client, nil)

	if handler == nil {
		t.Fatalf("expected non-nil handler, got nil")
		return
	}
	if handler.logger != slog.Default() {
		t.Errorf("expected handler.logger to be slog.Default()")
	}
	if handler.client != client {
		t.Errorf("expected handler.client to be the provided client")
	}
}

// TestWriteJSON_Success tests successful JSON encoding
func TestWriteJSON_Success(t *testing.T) {
	t.Parallel()
	w := httptest.NewRecorder()

	type testData struct {
		Name  string `json:"name"`
		Value int    `json:"value"`
	}

	data := testData{Name: "test", Value: 42}
	writeJSON(w, newTestRequest(http.MethodGet, "/", nil, nil), http.StatusOK, data)

	// Check status code
	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	// Check Content-Type header
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("expected Content-Type 'application/json', got %q", ct)
	}

	// Check JSON body
	var result testData
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if result.Name != "test" || result.Value != 42 {
		t.Errorf("expected data %+v, got %+v", data, result)
	}
}

// TestWriteError_VariousStatuses tests error responses with different status codes
func TestWriteError_VariousStatuses(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		status  int
		message string
	}{
		{http.StatusBadRequest, "bad request"},
		{http.StatusForbidden, "forbidden"},
		{http.StatusNotFound, "not found"},
		{http.StatusInternalServerError, "internal error"},
		{http.StatusBadGateway, "bad gateway"},
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("status_%d", tc.status), func(t *testing.T) {
			w := httptest.NewRecorder()
			writeError(w, tc.status, tc.message)

			// Check status code
			if w.Code != tc.status {
				t.Errorf("expected status %d, got %d", tc.status, w.Code)
			}

			// Check Content-Type header
			if ct := w.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("expected Content-Type 'application/json', got %q", ct)
			}

			// Check error format
			var result map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatalf("failed to unmarshal response: %v", err)
			}
			if result["error"] != tc.message {
				t.Errorf("expected error message %q, got %q", tc.message, result["error"])
			}
		})
	}
}

// TestHandleBunnyError_NotFound tests ErrNotFound error mapping
func TestHandleBunnyError_NotFound(t *testing.T) {
	t.Parallel()
	w := httptest.NewRecorder()
	handleBunnyError(w, newTestRequest(http.MethodGet, "/dnszone", nil, nil), bunny.ErrNotFound)

	// Check status code
	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d, got %d", http.StatusNotFound, w.Code)
	}

	// Check error message
	var result map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if result["error"] != "resource not found" {
		t.Errorf("expected error message 'resource not found', got %q", result["error"])
	}
}

// TestHandleBunnyError_Unauthorized tests ErrUnauthorized error mapping
func TestHandleBunnyError_Unauthorized(t *testing.T) {
	t.Parallel()
	w := httptest.NewRecorder()
	handleBunnyError(w, newTestRequest(http.MethodGet, "/dnszone", nil, nil), bunny.ErrUnauthorized)

	// Check status code
	if w.Code != http.StatusBadGateway {
		t.Errorf("expected status %d, got %d", http.StatusBadGateway, w.Code)
	}

	// Check error message
	var result map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if result["error"] != "upstream authentication failed" {
		t.Errorf("expected error message containing 'upstream', got %q", result["error"])
	}
}

// TestHandleBunnyError_Forbidden: bunny.net refuses the proxy's own key. The
// client gets 502, never 403 (its own token is fine); the log says why.
func TestHandleBunnyError_Forbidden(t *testing.T) { // not parallel: replaces the default logger
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)

	w := httptest.NewRecorder()
	handleBunnyError(w, newTestRequest(http.MethodGet, "/dnszone", nil, nil), fmt.Errorf("list zones: %w", &bunny.APIError{
		StatusCode: http.StatusForbidden, ErrorKey: "scopedApiKey.forbidden", Message: "No permission."}))

	if w.Code != http.StatusBadGateway {
		t.Errorf("status %d, want 502", w.Code)
	}
	if body := w.Body.String(); !strings.Contains(body, "the proxy's bunny.net key is not allowed to do this") {
		t.Errorf("body does not name the cause: %s", body)
	}
	var line map[string]any
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
		t.Fatalf("want one log line, got %s", logs.String())
	}
	if line["level"] != "ERROR" || line["error_key"] != "scopedApiKey.forbidden" || strings.Contains(logs.String(), "No permission.") {
		t.Errorf("log line %v", line)
	}
}

// TestHandleBunnyError_GenericError tests generic error mapping
func TestHandleBunnyError_GenericError(t *testing.T) {
	t.Parallel()
	w := httptest.NewRecorder()
	err := fmt.Errorf("network timeout")
	handleBunnyError(w, newTestRequest(http.MethodGet, "/dnszone", nil, nil), err)

	// Check status code
	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}

	// Check error message
	var result map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if result["error"] != "internal server error" {
		t.Errorf("expected error message 'internal server error', got %q", result["error"])
	}
}

// TestHandleBunnyError_WrappedErrors tests error mapping with wrapped errors
func TestHandleBunnyError_WrappedErrors(t *testing.T) {
	t.Parallel()
	w := httptest.NewRecorder()
	err := fmt.Errorf("failed: %w", bunny.ErrNotFound)
	handleBunnyError(w, newTestRequest(http.MethodGet, "/dnszone", nil, nil), err)

	// Check status code - should still map to 404 because errors.Is unwraps
	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d, got %d", http.StatusNotFound, w.Code)
	}

	// Check error message
	var result map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if result["error"] != "resource not found" {
		t.Errorf("expected error message 'resource not found', got %q", result["error"])
	}
}

// TestHandleBunnyError_APIError400 tests that APIError with StatusCode=400 is forwarded as 400
func TestHandleBunnyError_APIError400(t *testing.T) {
	t.Parallel()
	w := httptest.NewRecorder()
	apiErr := &bunny.APIError{
		StatusCode: http.StatusBadRequest,
		ErrorKey:   "validation_error",
		Field:      "Value",
		Message:    "Value is required",
	}
	handleBunnyError(w, newTestRequest(http.MethodGet, "/dnszone", nil, nil), apiErr)

	// Check status code - should be 400
	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}

	// Check error message
	var result map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if result["error"] != "Value is required" {
		t.Errorf("expected error message 'Value is required', got %q", result["error"])
	}
}

// TestHandleListZones_Success tests successful listing of zones with no params
func TestHandleListZones_Success(t *testing.T) {
	t.Parallel()
	zones := &bunny.ListZonesResponse{
		Items: []bunny.Zone{
			{ID: 1, Domain: "example.com"},
			{ID: 2, Domain: "test.com"},
		},
	}

	client := &mockBunnyClient{
		listZonesFunc: func(ctx context.Context, opts *bunny.ListZonesOptions) (*bunny.ListZonesResponse, error) {
			return zones, nil
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodGet, "/dnszone", nil, nil)

	handler.HandleListZones(w, r)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	var result bunny.ListZonesResponse
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if len(result.Items) != 2 {
		t.Errorf("expected 2 zones, got %d", len(result.Items))
	}
}

// TestHandleListZones_WithParams tests query parameter parsing
func TestHandleListZones_WithParams(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		listZonesFunc: func(ctx context.Context, opts *bunny.ListZonesOptions) (*bunny.ListZonesResponse, error) {
			if opts.Page != 2 || opts.PerPage != 10 || opts.Search != "test" {
				t.Errorf("expected page=2, perPage=10, search=test; got page=%d, perPage=%d, search=%s",
					opts.Page, opts.PerPage, opts.Search)
			}
			return &bunny.ListZonesResponse{}, nil
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodGet, "/dnszone?page=2&perPage=10&search=test", nil, nil)

	handler.HandleListZones(w, r)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}
}

// TestHandleListZones_InvalidPage tests handling of invalid page parameter
func TestHandleListZones_InvalidPage(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodGet, "/dnszone?page=invalid", nil, nil)

	handler.HandleListZones(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}

	var result map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if result["error"] != "invalid page parameter" {
		t.Errorf("expected error message 'invalid page parameter', got %q", result["error"])
	}
}

// TestHandleListZones_ClientError tests handling of client errors
func TestHandleListZones_ClientError(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		listZonesFunc: func(ctx context.Context, opts *bunny.ListZonesOptions) (*bunny.ListZonesResponse, error) {
			return nil, fmt.Errorf("network error")
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodGet, "/dnszone", nil, nil)

	handler.HandleListZones(w, r)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

// TestHandleListZones_NotFound tests ErrNotFound response
func TestHandleListZones_NotFound(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		listZonesFunc: func(ctx context.Context, opts *bunny.ListZonesOptions) (*bunny.ListZonesResponse, error) {
			return nil, bunny.ErrNotFound
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodGet, "/dnszone", nil, nil)

	handler.HandleListZones(w, r)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d, got %d", http.StatusNotFound, w.Code)
	}
}

// TestHandleCreateZone_Success tests successful zone creation
func TestHandleCreateZone_Success(t *testing.T) {
	t.Parallel()
	zone := &bunny.Zone{ID: 123, Domain: "example.com"}

	client := &mockBunnyClient{
		createZoneFunc: func(ctx context.Context, domain string) (*bunny.Zone, error) {
			if domain != "example.com" {
				t.Errorf("expected domain example.com, got %s", domain)
			}
			return zone, nil
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	body := bytes.NewBufferString(`{"Domain":"example.com"}`)
	r := httptest.NewRequest(http.MethodPost, "/dnszone", body)

	handler.HandleCreateZone(w, r)

	if w.Code != http.StatusCreated {
		t.Errorf("expected status %d, got %d", http.StatusCreated, w.Code)
	}

	var result bunny.Zone
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if result.ID != 123 {
		t.Errorf("expected zone ID 123, got %d", result.ID)
	}
}

// TestHandleCreateZone_InvalidJSON tests handling of invalid JSON
func TestHandleCreateZone_InvalidJSON(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	body := bytes.NewBufferString(`invalid json`)
	r := httptest.NewRequest(http.MethodPost, "/dnszone", body)

	handler.HandleCreateZone(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleCreateZone_MissingDomain tests handling of missing domain
func TestHandleCreateZone_MissingDomain(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	body := bytes.NewBufferString(`{"Domain":""}`)
	r := httptest.NewRequest(http.MethodPost, "/dnszone", body)

	handler.HandleCreateZone(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleCreateZone_ClientError tests handling of client errors
func TestHandleCreateZone_ClientError(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		createZoneFunc: func(ctx context.Context, domain string) (*bunny.Zone, error) {
			return nil, fmt.Errorf("network error")
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	body := bytes.NewBufferString(`{"Domain":"example.com"}`)
	r := httptest.NewRequest(http.MethodPost, "/dnszone", body)

	handler.HandleCreateZone(w, r)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

// TestHandleGetZone_Success tests successful zone retrieval
func TestHandleGetZone_Success(t *testing.T) {
	t.Parallel()
	zone := &bunny.Zone{ID: 123, Domain: "example.com"}

	client := &mockBunnyClient{
		getZoneFunc: func(ctx context.Context, id int64) (*bunny.Zone, error) {
			if id != 123 {
				t.Errorf("expected zone ID 123, got %d", id)
			}
			return zone, nil
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodGet, "/dnszone/123", nil, map[string]string{"zoneID": "123"})

	handler.HandleGetZone(w, r)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	var result bunny.Zone
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if result.ID != 123 {
		t.Errorf("expected zone ID 123, got %d", result.ID)
	}
}

// TestHandleGetZone_InvalidID tests non-numeric zone ID
func TestHandleGetZone_InvalidID(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodGet, "/dnszone/invalid", nil, map[string]string{"zoneID": "invalid"})

	handler.HandleGetZone(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleGetZone_MissingID tests missing zone ID parameter
func TestHandleGetZone_MissingID(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodGet, "/dnszone", nil, map[string]string{})

	handler.HandleGetZone(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleGetZone_NotFound tests ErrNotFound response
func TestHandleGetZone_NotFound(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		getZoneFunc: func(ctx context.Context, id int64) (*bunny.Zone, error) {
			return nil, bunny.ErrNotFound
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodGet, "/dnszone/999", nil, map[string]string{"zoneID": "999"})

	handler.HandleGetZone(w, r)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d, got %d", http.StatusNotFound, w.Code)
	}
}

// TestHandleDeleteZone_Success tests successful zone deletion
func TestHandleDeleteZone_Success(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		deleteZoneFunc: func(ctx context.Context, id int64) error {
			if id != 123 {
				t.Errorf("expected zone ID 123, got %d", id)
			}
			return nil
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodDelete, "/dnszone/123", nil, map[string]string{"zoneID": "123"})

	handler.HandleDeleteZone(w, r)

	if w.Code != http.StatusNoContent {
		t.Errorf("expected status %d, got %d", http.StatusNoContent, w.Code)
	}
}

// TestIDs_OnlyDecimal: an ID is a decimal number, 0x1 is not zone or record 1.
func TestIDs_OnlyDecimal(t *testing.T) {
	t.Parallel()
	// A request that gets this far gives a 502.
	h := NewHandler(bunny.NewClient("key", bunny.WithBaseURL("http://127.0.0.1:1")), nil)
	for name, tc := range map[string]struct {
		handle           http.HandlerFunc
		zoneID, recordID string
		want             string
	}{
		"zone":            {h.HandleGetZone, "0x1", "", "invalid zone ID"},
		"list of records": {h.HandleListRecords, "0x1", "", "invalid zone ID"},
		"record":          {h.HandleDeleteRecord, "1", "0x1", "invalid record ID"},
	} {
		w := httptest.NewRecorder()
		tc.handle(w, newTestRequest(http.MethodGet, "/", nil, map[string]string{"zoneID": tc.zoneID, "recordID": tc.recordID}))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s: %d %s, want 400 %q", name, w.Code, w.Body, tc.want)
		}
	}
}

// TestHandleDeleteZone_InvalidID tests handling of invalid zone ID
func TestHandleDeleteZone_InvalidID(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodDelete, "/dnszone/invalid", nil, map[string]string{"zoneID": "invalid"})

	handler.HandleDeleteZone(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleDeleteZone_MissingID tests handling of missing zone ID
func TestHandleDeleteZone_MissingID(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodDelete, "/dnszone", nil, map[string]string{})

	handler.HandleDeleteZone(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleDeleteZone_ClientError tests handling of client errors
func TestHandleDeleteZone_ClientError(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		deleteZoneFunc: func(ctx context.Context, id int64) error {
			return fmt.Errorf("network error")
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodDelete, "/dnszone/123", nil, map[string]string{"zoneID": "123"})

	handler.HandleDeleteZone(w, r)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

// TestHandleDeleteZone_NotFound tests ErrNotFound response
func TestHandleDeleteZone_NotFound(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		deleteZoneFunc: func(ctx context.Context, id int64) error {
			return bunny.ErrNotFound
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodDelete, "/dnszone/123", nil, map[string]string{"zoneID": "123"})

	handler.HandleDeleteZone(w, r)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d, got %d", http.StatusNotFound, w.Code)
	}
}

// TestHandleUpdateZone_Success tests successful zone update
func TestHandleUpdateZone_Success(t *testing.T) {
	t.Parallel()
	zone := &bunny.Zone{
		ID:                       123,
		Domain:                   "example.com",
		CustomNameserversEnabled: false,
		Nameserver1:              "new.ns1.bunny.net",
		Nameserver2:              "new.ns2.bunny.net",
		SoaEmail:                 "admin@example.com",
		LoggingEnabled:           true,
	}

	client := &mockBunnyClient{
		updateZoneFunc: func(ctx context.Context, id int64, req *bunny.UpdateZoneRequest) (*bunny.Zone, error) {
			if id != 123 {
				t.Errorf("expected zone ID 123, got %d", id)
			}
			if req == nil {
				t.Error("expected non-nil request")
			}
			return zone, nil
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()

	reqBody := `{"Nameserver1":"new.ns1.bunny.net","Nameserver2":"new.ns2.bunny.net","SoaEmail":"admin@example.com","LoggingEnabled":true}`
	r := newTestRequest(http.MethodPost, "/dnszone/123", bytes.NewReader([]byte(reqBody)), map[string]string{"zoneID": "123"})

	handler.HandleUpdateZone(w, r)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	var responseZone bunny.Zone
	if err := json.Unmarshal(w.Body.Bytes(), &responseZone); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if responseZone.ID != 123 {
		t.Errorf("expected zone ID 123, got %d", responseZone.ID)
	}
}

// TestHandleUpdateZone_InvalidZoneID tests handling of invalid zone ID
func TestHandleUpdateZone_InvalidZoneID(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodPost, "/dnszone/invalid", bytes.NewReader([]byte(`{}`)), map[string]string{"zoneID": "invalid"})

	handler.HandleUpdateZone(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleUpdateZone_MissingZoneID tests handling of missing zone ID
func TestHandleUpdateZone_MissingZoneID(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodPost, "/dnszone/", bytes.NewReader([]byte(`{}`)), map[string]string{"zoneID": ""})

	handler.HandleUpdateZone(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleUpdateZone_InvalidBody tests handling of invalid request body
func TestHandleUpdateZone_InvalidBody(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodPost, "/dnszone/123", bytes.NewReader([]byte(`invalid json`)), map[string]string{"zoneID": "123"})

	handler.HandleUpdateZone(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleUpdateZone_NotFound tests handling of non-existent zone
func TestHandleUpdateZone_NotFound(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		updateZoneFunc: func(ctx context.Context, id int64, req *bunny.UpdateZoneRequest) (*bunny.Zone, error) {
			return nil, bunny.ErrNotFound
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodPost, "/dnszone/999", bytes.NewReader([]byte(`{"LoggingEnabled":true}`)), map[string]string{"zoneID": "999"})

	handler.HandleUpdateZone(w, r)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d, got %d", http.StatusNotFound, w.Code)
	}
}

// TestHandleUpdateZone_ClientError tests handling of client errors
func TestHandleUpdateZone_ClientError(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		updateZoneFunc: func(ctx context.Context, id int64, req *bunny.UpdateZoneRequest) (*bunny.Zone, error) {
			return nil, fmt.Errorf("network error")
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodPost, "/dnszone/123", bytes.NewReader([]byte(`{"LoggingEnabled":true}`)), map[string]string{"zoneID": "123"})

	handler.HandleUpdateZone(w, r)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

// TestHandleAddRecord_Success tests successful record creation
func TestHandleAddRecord_Success(t *testing.T) {
	t.Parallel()
	record := &bunny.Record{ID: 1, Type: 3, Name: new("_acme-challenge")} // TXT

	client := &mockBunnyClient{
		addRecordFunc: func(ctx context.Context, zoneID int64, req *bunny.AddRecordRequest) (*bunny.Record, error) {
			if zoneID != 123 {
				t.Errorf("expected zone ID 123, got %d", zoneID)
			}
			if req.Type == nil || *req.Type != 3 { // TXT
				t.Errorf("expected record type 3 (TXT), got %v", req.Type)
			}
			return record, nil
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()

	body := []byte(`{"Type":3,"Name":"_acme-challenge","Value":"token123","Ttl":300}`)
	r := newTestRequest(http.MethodPost, "/dnszone/123/records", bytes.NewReader(body), map[string]string{"zoneID": "123"})

	handler.HandleAddRecord(w, r)

	if w.Code != http.StatusCreated {
		t.Errorf("expected status %d, got %d", http.StatusCreated, w.Code)
	}

	var result bunny.Record
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if result.Type != 3 { // TXT
		t.Errorf("expected record type %d (TXT), got %d", 3, result.Type)
	}
}

// TestHandleAddRecord_InvalidJSON tests malformed JSON body
func TestHandleAddRecord_InvalidJSON(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()

	body := []byte(`{invalid json}`)
	r := newTestRequest(http.MethodPost, "/dnszone/123/records", bytes.NewReader(body), map[string]string{"zoneID": "123"})

	handler.HandleAddRecord(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleAddRecord_InvalidZoneID tests invalid zone ID
func TestHandleAddRecord_InvalidZoneID(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()

	body := []byte(`{"Type":3,"Name":"test"}`)
	r := newTestRequest(http.MethodPost, "/dnszone/invalid/records", bytes.NewReader(body), map[string]string{"zoneID": "invalid"})

	handler.HandleAddRecord(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleAddRecord_ZoneNotFound tests zone not found error
func TestHandleAddRecord_ZoneNotFound(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		addRecordFunc: func(ctx context.Context, zoneID int64, req *bunny.AddRecordRequest) (*bunny.Record, error) {
			return nil, bunny.ErrNotFound
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()

	body := []byte(`{"Type":3,"Name":"test"}`)
	r := newTestRequest(http.MethodPost, "/dnszone/999/records", bytes.NewReader(body), map[string]string{"zoneID": "999"})

	handler.HandleAddRecord(w, r)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d, got %d", http.StatusNotFound, w.Code)
	}
}

// TestHandleAddRecord_ClientError tests client error handling
func TestHandleAddRecord_ClientError(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		addRecordFunc: func(ctx context.Context, zoneID int64, req *bunny.AddRecordRequest) (*bunny.Record, error) {
			return nil, fmt.Errorf("server error")
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()

	body := []byte(`{"Type":3,"Name":"test"}`)
	r := newTestRequest(http.MethodPost, "/dnszone/123/records", bytes.NewReader(body), map[string]string{"zoneID": "123"})

	handler.HandleAddRecord(w, r)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

// TestHandleDeleteRecord_Success tests successful record deletion
func TestHandleDeleteRecord_Success(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		deleteRecordFunc: func(ctx context.Context, zoneID, recordID int64) error {
			if zoneID != 123 || recordID != 456 {
				t.Errorf("expected zone ID 123 and record ID 456, got %d and %d", zoneID, recordID)
			}
			return nil
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodDelete, "/dnszone/123/records/456", nil, map[string]string{"zoneID": "123", "recordID": "456"})

	handler.HandleDeleteRecord(w, r)

	if w.Code != http.StatusNoContent {
		t.Errorf("expected status %d, got %d", http.StatusNoContent, w.Code)
	}

	if len(w.Body.Bytes()) > 0 {
		t.Errorf("expected empty response body, got %s", w.Body.String())
	}
}

// TestHandleDeleteRecord_InvalidZoneID tests invalid zone ID
func TestHandleDeleteRecord_InvalidZoneID(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodDelete, "/dnszone/invalid/records/456", nil, map[string]string{"zoneID": "invalid", "recordID": "456"})

	handler.HandleDeleteRecord(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleDeleteRecord_InvalidRecordID tests invalid record ID
func TestHandleDeleteRecord_InvalidRecordID(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodDelete, "/dnszone/123/records/invalid", nil, map[string]string{"zoneID": "123", "recordID": "invalid"})

	handler.HandleDeleteRecord(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleDeleteRecord_NotFound tests record not found error
func TestHandleDeleteRecord_NotFound(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		deleteRecordFunc: func(ctx context.Context, zoneID, recordID int64) error {
			return bunny.ErrNotFound
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodDelete, "/dnszone/123/records/999", nil, map[string]string{"zoneID": "123", "recordID": "999"})

	handler.HandleDeleteRecord(w, r)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d, got %d", http.StatusNotFound, w.Code)
	}
}

// TestHandleDeleteRecord_ClientError tests client error handling
func TestHandleDeleteRecord_ClientError(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		deleteRecordFunc: func(ctx context.Context, zoneID, recordID int64) error {
			return fmt.Errorf("server error")
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodDelete, "/dnszone/123/records/456", nil, map[string]string{"zoneID": "123", "recordID": "456"})

	handler.HandleDeleteRecord(w, r)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

// TestHandleUpdateRecord_Success tests successful record update
func TestHandleUpdateRecord_Success(t *testing.T) {
	t.Parallel()
	record := &bunny.Record{ID: 456, Type: 0, Name: new("www"), Value: new("2.3.4.5")}

	client := &mockBunnyClient{
		updateRecordFunc: func(ctx context.Context, zoneID, recordID int64, req *bunny.AddRecordRequest) (*bunny.Record, error) {
			if zoneID != 123 || recordID != 456 {
				t.Errorf("expected zone ID 123 and record ID 456, got %d and %d", zoneID, recordID)
			}
			if req.Type == nil || *req.Type != 0 { // A
				t.Errorf("expected record type 0 (A), got %v", req.Type)
			}
			return record, nil
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()

	body := []byte(`{"Type":0,"Name":"www","Value":"2.3.4.5","Ttl":300}`)
	r := newTestRequest(http.MethodPost, "/dnszone/123/records/456", bytes.NewReader(body), map[string]string{"zoneID": "123", "recordID": "456"})

	handler.HandleUpdateRecord(w, r)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	var result bunny.Record
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if result.Type != 0 { // A
		t.Errorf("expected record type %d (A), got %d", 0, result.Type)
	}
	if result.Name == nil || *result.Name != "www" {
		t.Errorf("expected record name www, got %v", result.Name)
	}
}

// TestHandleUpdateRecord_InvalidJSON tests malformed JSON body
func TestHandleUpdateRecord_InvalidJSON(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()

	body := []byte(`{invalid json}`)
	r := newTestRequest(http.MethodPost, "/dnszone/123/records/456", bytes.NewReader(body), map[string]string{"zoneID": "123", "recordID": "456"})

	handler.HandleUpdateRecord(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleUpdateRecord_InvalidZoneID tests invalid zone ID
func TestHandleUpdateRecord_InvalidZoneID(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()

	body := []byte(`{"Type":0,"Name":"test"}`)
	r := newTestRequest(http.MethodPost, "/dnszone/invalid/records/456", bytes.NewReader(body), map[string]string{"zoneID": "invalid", "recordID": "456"})

	handler.HandleUpdateRecord(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleUpdateRecord_InvalidRecordID tests invalid record ID
func TestHandleUpdateRecord_InvalidRecordID(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()

	body := []byte(`{"Type":0,"Name":"test"}`)
	r := newTestRequest(http.MethodPost, "/dnszone/123/records/invalid", bytes.NewReader(body), map[string]string{"zoneID": "123", "recordID": "invalid"})

	handler.HandleUpdateRecord(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleUpdateRecord_ZoneNotFound tests zone not found error
func TestHandleUpdateRecord_ZoneNotFound(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		updateRecordFunc: func(ctx context.Context, zoneID, recordID int64, req *bunny.AddRecordRequest) (*bunny.Record, error) {
			return nil, bunny.ErrNotFound
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()

	body := []byte(`{"Type":0,"Name":"test","Value":"1.2.3.4"}`)
	r := newTestRequest(http.MethodPost, "/dnszone/999/records/456", bytes.NewReader(body), map[string]string{"zoneID": "999", "recordID": "456"})

	handler.HandleUpdateRecord(w, r)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d, got %d", http.StatusNotFound, w.Code)
	}
}

// TestHandleUpdateRecord_ClientError tests client error handling
func TestHandleUpdateRecord_ClientError(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		updateRecordFunc: func(ctx context.Context, zoneID, recordID int64, req *bunny.AddRecordRequest) (*bunny.Record, error) {
			return nil, fmt.Errorf("server error")
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()

	body := []byte(`{"Type":0,"Name":"test","Value":"1.2.3.4"}`)
	r := newTestRequest(http.MethodPost, "/dnszone/123/records/456", bytes.NewReader(body), map[string]string{"zoneID": "123", "recordID": "456"})

	handler.HandleUpdateRecord(w, r)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

// TestHandleUpdateRecord_NoContent tests 204 No Content response (nil record)
func TestHandleUpdateRecord_NoContent(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		updateRecordFunc: func(ctx context.Context, zoneID, recordID int64, req *bunny.AddRecordRequest) (*bunny.Record, error) {
			// Return nil record (204 No Content from backend)
			return nil, nil
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()

	body := []byte(`{"Type":0,"Name":"www","Value":"2.3.4.5","Ttl":300}`)
	r := newTestRequest(http.MethodPost, "/dnszone/123/records/456", bytes.NewReader(body), map[string]string{"zoneID": "123", "recordID": "456"})

	handler.HandleUpdateRecord(w, r)

	if w.Code != http.StatusNoContent {
		t.Errorf("expected status %d, got %d", http.StatusNoContent, w.Code)
	}

	if len(w.Body.Bytes()) > 0 {
		t.Errorf("expected empty response body for 204, got %s", w.Body.String())
	}
}

// TestHandleUpdateRecord_BackendValidationError tests that backend 400 validation errors
// are forwarded to the client (proxy does not validate — delegates to backend).
func TestHandleUpdateRecord_BackendValidationError(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		updateRecordFunc: func(ctx context.Context, zoneID, recordID int64, req *bunny.AddRecordRequest) (*bunny.Record, error) {
			return nil, &bunny.APIError{
				StatusCode: http.StatusBadRequest,
				ErrorKey:   "validation_error",
				Field:      "Value",
				Message:    "Value is required",
			}
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()

	body := []byte(`{"Type":0,"Name":"www","Ttl":300}`)
	r := newTestRequest(http.MethodPost, "/dnszone/123/records/456", bytes.NewReader(body), map[string]string{"zoneID": "123", "recordID": "456"})

	handler.HandleUpdateRecord(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}

	var result map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if result["error"] != "Value is required" {
		t.Errorf("expected error message 'Value is required', got %q", result["error"])
	}
}

// TestHandleListZones_FiltersToPermittedZones tests filtering zones to permitted zones only.
func TestHandleListZones_FiltersToPermittedZones(t *testing.T) {
	t.Parallel()
	zones := &bunny.ListZonesResponse{
		Items: []bunny.Zone{
			{ID: 1, Domain: "example.com"},
			{ID: 2, Domain: "test.com"},
			{ID: 3, Domain: "other.com"},
		},
		TotalItems: 3,
	}

	client := clientWithZones(t, zones.Items...)

	// Key with permission for zones 1 and 2 only
	keyInfo := &auth.KeyInfo{
		KeyID:   1,
		KeyName: "test-key",
		Permissions: []*storage.Permission{
			{ID: 1, TokenID: 1, ZoneID: 1},
			{ID: 2, TokenID: 1, ZoneID: 2},
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequestWithKeyInfo("/dnszone", map[string]string{}, keyInfo)

	handler.HandleListZones(w, r)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	var result bunny.ListZonesResponse
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if len(result.Items) != 2 {
		t.Errorf("expected 2 zones after filtering, got %d", len(result.Items))
	}

	if result.TotalItems != 2 {
		t.Errorf("expected TotalItems=2, got %d", result.TotalItems)
	}

	if result.HasMoreItems != false {
		t.Errorf("expected HasMoreItems=false after filtering")
	}

	// Verify correct zones
	for _, zone := range result.Items {
		if zone.ID != 1 && zone.ID != 2 {
			t.Errorf("unexpected zone ID %d in filtered results", zone.ID)
		}
	}
}

// TestHandleListZones_EmptyAfterFilter tests that filtering can result in empty zones.
func TestHandleListZones_EmptyAfterFilter(t *testing.T) {
	t.Parallel()
	zones := &bunny.ListZonesResponse{
		Items: []bunny.Zone{
			{ID: 1, Domain: "example.com"},
			{ID: 2, Domain: "test.com"},
		},
		TotalItems: 2,
	}

	client := clientWithZones(t, zones.Items...)

	// Key with permission for zone 999 (doesn't exist in response)
	keyInfo := &auth.KeyInfo{
		KeyID:   1,
		KeyName: "test-key",
		Permissions: []*storage.Permission{
			{ID: 1, TokenID: 1, ZoneID: 999},
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequestWithKeyInfo("/dnszone", map[string]string{}, keyInfo)

	handler.HandleListZones(w, r)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	var result bunny.ListZonesResponse
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if len(result.Items) != 0 {
		t.Errorf("expected 0 zones after filtering, got %d", len(result.Items))
	}

	if result.TotalItems != 0 {
		t.Errorf("expected TotalItems=0, got %d", result.TotalItems)
	}
}

// TestHandleGetZone_FiltersRecordTypes tests filtering records by type.
func TestHandleGetZone_FiltersRecordTypes(t *testing.T) {
	t.Parallel()
	zone := &bunny.Zone{
		ID:     123,
		Domain: "example.com",
		Records: []bunny.Record{
			{ID: 1, Type: 0, Name: new("www")},             // A
			{ID: 2, Type: 1, Name: new("www")},             // AAAA
			{ID: 3, Type: 3, Name: new("_acme-challenge")}, // TXT
			{ID: 4, Type: 2, Name: new("alias")},           // CNAME
		},
	}

	client := &mockBunnyClient{
		getZoneFunc: func(ctx context.Context, id int64) (*bunny.Zone, error) {
			return zone, nil
		},
	}

	// Key with permission for A and AAAA records only
	keyInfo := &auth.KeyInfo{
		KeyID:   1,
		KeyName: "test-key",
		Permissions: []*storage.Permission{
			{
				ID:          1,
				TokenID:     1,
				ZoneID:      123,
				RecordTypes: []string{"A", "AAAA"},
			},
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequestWithKeyInfo("/dnszone/123", map[string]string{"zoneID": "123"}, keyInfo)

	handler.HandleGetZone(w, r)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	var result bunny.Zone
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if len(result.Records) != 2 {
		t.Errorf("expected 2 records after filtering, got %d", len(result.Records))
	}

	for _, record := range result.Records {
		if record.Type != 0 && record.Type != 1 { // A and AAAA
			t.Errorf("unexpected record type %d in filtered results", record.Type)
		}
	}
}

// TestHandleGetZone_NoRecordTypes tests that empty RecordTypes allows no type.
func TestHandleGetZone_NoRecordTypes(t *testing.T) {
	t.Parallel()
	zone := &bunny.Zone{
		ID:     123,
		Domain: "example.com",
		Records: []bunny.Record{
			{ID: 1, Type: 0, Name: new("www")},             // A
			{ID: 2, Type: 3, Name: new("_acme-challenge")}, // TXT
		},
	}

	client := &mockBunnyClient{
		getZoneFunc: func(ctx context.Context, id int64) (*bunny.Zone, error) {
			return zone, nil
		},
	}

	// Key without a record type
	keyInfo := &auth.KeyInfo{
		KeyID:   1,
		KeyName: "test-key",
		Permissions: []*storage.Permission{
			{
				ID:          1,
				TokenID:     1,
				ZoneID:      123,
				RecordTypes: []string{},
			},
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequestWithKeyInfo("/dnszone/123", map[string]string{"zoneID": "123"}, keyInfo)

	handler.HandleGetZone(w, r)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	var result bunny.Zone
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if len(result.Records) != 0 {
		t.Errorf("expected 0 records (no type allowed), got %d", len(result.Records))
	}
}

// TestHandleGetZone_EmptyRecordsAfterFilter tests filtering that results in empty records.
func TestHandleGetZone_EmptyRecordsAfterFilter(t *testing.T) {
	t.Parallel()
	zone := &bunny.Zone{
		ID:     123,
		Domain: "example.com",
		Records: []bunny.Record{
			{ID: 1, Type: 0, Name: new("www")}, // A
			{ID: 2, Type: 1, Name: new("www")}, // AAAA
		},
	}

	client := &mockBunnyClient{
		getZoneFunc: func(ctx context.Context, id int64) (*bunny.Zone, error) {
			return zone, nil
		},
	}

	// Key with permission for TXT records only (none exist)
	keyInfo := &auth.KeyInfo{
		KeyID:   1,
		KeyName: "test-key",
		Permissions: []*storage.Permission{
			{
				ID:          1,
				TokenID:     1,
				ZoneID:      123,
				RecordTypes: []string{"TXT"},
			},
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequestWithKeyInfo("/dnszone/123", map[string]string{"zoneID": "123"}, keyInfo)

	handler.HandleGetZone(w, r)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	var result bunny.Zone
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if len(result.Records) != 0 {
		t.Errorf("expected 0 records after filtering, got %d", len(result.Records))
	}
}

// TestHandleListZones_InvalidPerPage tests handling of invalid perPage parameter
func TestHandleListZones_InvalidPerPage(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodGet, "/dnszone?perPage=invalid", nil, nil)

	handler.HandleListZones(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}

	var result map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if result["error"] != "invalid perPage parameter" {
		t.Errorf("expected error message 'invalid perPage parameter', got %q", result["error"])
	}
}

// TestHandleAddRecord_MissingZoneID tests handling of missing zone ID parameter
func TestHandleAddRecord_MissingZoneID(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()

	body := []byte(`{"Type":3,"Name":"test"}`)
	r := newTestRequest(http.MethodPost, "/dnszone/records", bytes.NewReader(body), map[string]string{})

	handler.HandleAddRecord(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}

	var result map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if result["error"] != "missing zone ID" {
		t.Errorf("expected error message 'missing zone ID', got %q", result["error"])
	}
}

// TestHandleDeleteRecord_MissingZoneID tests handling of missing zone ID parameter
func TestHandleDeleteRecord_MissingZoneID(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodDelete, "/dnszone/records/456", nil, map[string]string{"recordID": "456"})

	handler.HandleDeleteRecord(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}

	var result map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if result["error"] != "missing zone ID" {
		t.Errorf("expected error message 'missing zone ID', got %q", result["error"])
	}
}

// TestHandleDeleteRecord_MissingRecordID tests handling of missing record ID parameter
func TestHandleDeleteRecord_MissingRecordID(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodDelete, "/dnszone/123/records", nil, map[string]string{"zoneID": "123"})

	handler.HandleDeleteRecord(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}

	var result map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if result["error"] != "missing record ID" {
		t.Errorf("expected error message 'missing record ID', got %q", result["error"])
	}
}

// TestHandleCheckAvailability_Success tests successful availability check
func TestHandleCheckAvailability_Success(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		checkZoneAvailabilityFunc: func(ctx context.Context, name string) (*bunny.CheckAvailabilityResponse, error) {
			if name != "example.com" {
				t.Errorf("expected name example.com, got %s", name)
			}
			return &bunny.CheckAvailabilityResponse{Available: true}, nil
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	body := bytes.NewBufferString(`{"Name":"example.com"}`)
	r := httptest.NewRequest(http.MethodPost, "/dnszone/checkavailability", body)

	handler.HandleCheckAvailability(w, r)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	var result bunny.CheckAvailabilityResponse
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if !result.Available {
		t.Error("expected Available to be true")
	}
}

// TestHandleCheckAvailability_NotAvailable tests domain not available
func TestHandleCheckAvailability_NotAvailable(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		checkZoneAvailabilityFunc: func(ctx context.Context, name string) (*bunny.CheckAvailabilityResponse, error) {
			return &bunny.CheckAvailabilityResponse{Available: false}, nil
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	body := bytes.NewBufferString(`{"Name":"taken.com"}`)
	r := httptest.NewRequest(http.MethodPost, "/dnszone/checkavailability", body)

	handler.HandleCheckAvailability(w, r)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	var result bunny.CheckAvailabilityResponse
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if result.Available {
		t.Error("expected Available to be false")
	}
}

// TestHandleCheckAvailability_InvalidBody tests invalid JSON body
func TestHandleCheckAvailability_InvalidBody(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	body := bytes.NewBufferString(`invalid json`)
	r := httptest.NewRequest(http.MethodPost, "/dnszone/checkavailability", body)

	handler.HandleCheckAvailability(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleCheckAvailability_MissingName tests missing Name field
func TestHandleCheckAvailability_MissingName(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	body := bytes.NewBufferString(`{"Name":""}`)
	r := httptest.NewRequest(http.MethodPost, "/dnszone/checkavailability", body)

	handler.HandleCheckAvailability(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleCheckAvailability_ClientError tests client error handling
func TestHandleCheckAvailability_ClientError(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		checkZoneAvailabilityFunc: func(ctx context.Context, name string) (*bunny.CheckAvailabilityResponse, error) {
			return nil, fmt.Errorf("network error")
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	body := bytes.NewBufferString(`{"Name":"example.com"}`)
	r := httptest.NewRequest(http.MethodPost, "/dnszone/checkavailability", body)

	handler.HandleCheckAvailability(w, r)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

// TestHandleImportRecords_Success tests successful record import
func TestHandleImportRecords_Success(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		importRecordsFunc: func(ctx context.Context, zoneID int64, body io.Reader, contentType string) (*bunny.ImportRecordsResponse, error) {
			if zoneID != 123 {
				t.Errorf("expected zoneID 123, got %d", zoneID)
			}
			return &bunny.ImportRecordsResponse{
				RecordsSuccessful: 3,
				RecordsFailed:     1,
				RecordsSkipped:    2,
			}, nil
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	body := bytes.NewBufferString("example.com. 300 IN A 1.2.3.4\nexample.com. 300 IN TXT \"test\"")
	r := newTestRequest(http.MethodPost, "/dnszone/123/import", body, map[string]string{"zoneID": "123"})

	handler.HandleImportRecords(w, r)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	if got, want := strings.TrimSpace(w.Body.String()), `{"RecordsSuccessful":3,"RecordsFailed":1,"RecordsSkipped":2}`; got != want {
		t.Errorf("import answer = %s, want %s", got, want)
	}
}

// TestHandleImportRecords_InvalidZoneID tests invalid zone ID
func TestHandleImportRecords_InvalidZoneID(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{}
	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	r := newTestRequest(http.MethodPost, "/dnszone/abc/import", nil, map[string]string{"zoneID": "abc"})

	handler.HandleImportRecords(w, r)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

// TestHandleImportRecords_NotFound tests zone not found
func TestHandleImportRecords_NotFound(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		importRecordsFunc: func(ctx context.Context, zoneID int64, body io.Reader, contentType string) (*bunny.ImportRecordsResponse, error) {
			return nil, bunny.ErrNotFound
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	body := bytes.NewBufferString("example.com. 300 IN A 1.2.3.4")
	r := newTestRequest(http.MethodPost, "/dnszone/999/import", body, map[string]string{"zoneID": "999"})

	handler.HandleImportRecords(w, r)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d, got %d", http.StatusNotFound, w.Code)
	}
}

// TestHandleImportRecords_ClientError tests client error handling
func TestHandleImportRecords_ClientError(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		importRecordsFunc: func(ctx context.Context, zoneID int64, body io.Reader, contentType string) (*bunny.ImportRecordsResponse, error) {
			return nil, fmt.Errorf("network error")
		},
	}

	handler := NewHandler(client, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	body := bytes.NewBufferString("example.com. 300 IN A 1.2.3.4")
	r := newTestRequest(http.MethodPost, "/dnszone/123/import", body, map[string]string{"zoneID": "123"})

	handler.HandleImportRecords(w, r)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

func TestHandleExportRecords_Success(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		exportRecordsFunc: func(_ context.Context, id int64) (*bunny.ExportRecordsResponse, error) {
			return &bunny.ExportRecordsResponse{ZoneFile: []byte(";; Zone: example.com\n@ 300 IN A 192.168.1.1\n")}, nil
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Get("/dnszone/{zoneID}/export", handler.HandleExportRecords)

	req := httptest.NewRequest(http.MethodGet, "/dnszone/1/export", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	contentType := w.Header().Get("Content-Type")
	if contentType != "text/plain; charset=utf-8" {
		t.Errorf("expected Content-Type text/plain; charset=utf-8, got %s", contentType)
	}

	body := w.Body.String()
	if body != ";; Zone: example.com\n@ 300 IN A 192.168.1.1\n" {
		t.Errorf("unexpected body: %s", body)
	}
}

func TestHandleExportRecords_InvalidZoneID(t *testing.T) {
	t.Parallel()
	handler := NewHandler(&mockBunnyClient{}, slog.Default())

	r := chi.NewRouter()
	r.Get("/dnszone/{zoneID}/export", handler.HandleExportRecords)

	req := httptest.NewRequest(http.MethodGet, "/dnszone/abc/export", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestHandleExportRecords_NotFound(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		exportRecordsFunc: func(_ context.Context, _ int64) (*bunny.ExportRecordsResponse, error) {
			return nil, bunny.ErrNotFound
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Get("/dnszone/{zoneID}/export", handler.HandleExportRecords)

	req := httptest.NewRequest(http.MethodGet, "/dnszone/999/export", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d, got %d", http.StatusNotFound, w.Code)
	}
}

func TestHandleExportRecords_BunnyError(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		exportRecordsFunc: func(_ context.Context, _ int64) (*bunny.ExportRecordsResponse, error) {
			return nil, fmt.Errorf("connection failed")
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Get("/dnszone/{zoneID}/export", handler.HandleExportRecords)

	req := httptest.NewRequest(http.MethodGet, "/dnszone/1/export", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

func TestHandleEnableDNSSEC_Success(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		enableDNSSECFunc: func(_ context.Context, id int64) (*bunny.DNSSECResponse, error) {
			return &bunny.DNSSECResponse{Enabled: true, Algorithm: 13, KeyTag: 12345}, nil
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Post("/dnszone/{zoneID}/dnssec", handler.HandleEnableDNSSEC)

	req := httptest.NewRequest(http.MethodPost, "/dnszone/1/dnssec", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	var resp bunny.DNSSECResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if !resp.Enabled {
		t.Error("expected DNSSEC to be enabled")
	}
}

func TestHandleEnableDNSSEC_InvalidZoneID(t *testing.T) {
	t.Parallel()
	handler := NewHandler(&mockBunnyClient{}, slog.Default())

	r := chi.NewRouter()
	r.Post("/dnszone/{zoneID}/dnssec", handler.HandleEnableDNSSEC)

	req := httptest.NewRequest(http.MethodPost, "/dnszone/abc/dnssec", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestHandleEnableDNSSEC_NotFound(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		enableDNSSECFunc: func(_ context.Context, _ int64) (*bunny.DNSSECResponse, error) {
			return nil, bunny.ErrNotFound
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Post("/dnszone/{zoneID}/dnssec", handler.HandleEnableDNSSEC)

	req := httptest.NewRequest(http.MethodPost, "/dnszone/999/dnssec", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d, got %d", http.StatusNotFound, w.Code)
	}
}

func TestHandleEnableDNSSEC_BunnyError(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		enableDNSSECFunc: func(_ context.Context, _ int64) (*bunny.DNSSECResponse, error) {
			return nil, fmt.Errorf("connection failed")
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Post("/dnszone/{zoneID}/dnssec", handler.HandleEnableDNSSEC)

	req := httptest.NewRequest(http.MethodPost, "/dnszone/1/dnssec", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

func TestHandleDisableDNSSEC_Success(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		disableDNSSECFunc: func(_ context.Context, id int64) (*bunny.DNSSECResponse, error) {
			return &bunny.DNSSECResponse{Enabled: false}, nil
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Delete("/dnszone/{zoneID}/dnssec", handler.HandleDisableDNSSEC)

	req := httptest.NewRequest(http.MethodDelete, "/dnszone/1/dnssec", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	var resp bunny.DNSSECResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if resp.Enabled {
		t.Error("expected DNSSEC to be disabled")
	}
}

func TestHandleDisableDNSSEC_InvalidZoneID(t *testing.T) {
	t.Parallel()
	handler := NewHandler(&mockBunnyClient{}, slog.Default())

	r := chi.NewRouter()
	r.Delete("/dnszone/{zoneID}/dnssec", handler.HandleDisableDNSSEC)

	req := httptest.NewRequest(http.MethodDelete, "/dnszone/abc/dnssec", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestHandleDisableDNSSEC_NotFound(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		disableDNSSECFunc: func(_ context.Context, _ int64) (*bunny.DNSSECResponse, error) {
			return nil, bunny.ErrNotFound
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Delete("/dnszone/{zoneID}/dnssec", handler.HandleDisableDNSSEC)

	req := httptest.NewRequest(http.MethodDelete, "/dnszone/999/dnssec", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d, got %d", http.StatusNotFound, w.Code)
	}
}

func TestHandleIssueCertificate_Success(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		issueCertificateFunc: func(_ context.Context, _ int64, _ string) error {
			return nil
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Post("/dnszone/{zoneID}/certificate/issue", handler.HandleIssueCertificate)

	body := `{"Domain":"*.example.com"}`
	req := httptest.NewRequest(http.MethodPost, "/dnszone/1/certificate/issue", bytes.NewBufferString(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}
}

func TestHandleIssueCertificate_InvalidZoneID(t *testing.T) {
	t.Parallel()
	handler := NewHandler(&mockBunnyClient{}, slog.Default())

	r := chi.NewRouter()
	r.Post("/dnszone/{zoneID}/certificate/issue", handler.HandleIssueCertificate)

	req := httptest.NewRequest(http.MethodPost, "/dnszone/abc/certificate/issue", bytes.NewBufferString(`{"Domain":"test.com"}`))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestHandleIssueCertificate_InvalidBody(t *testing.T) {
	t.Parallel()
	handler := NewHandler(&mockBunnyClient{}, slog.Default())

	r := chi.NewRouter()
	r.Post("/dnszone/{zoneID}/certificate/issue", handler.HandleIssueCertificate)

	req := httptest.NewRequest(http.MethodPost, "/dnszone/1/certificate/issue", bytes.NewBufferString(`{invalid`))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestHandleIssueCertificate_NotFound(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		issueCertificateFunc: func(_ context.Context, _ int64, _ string) error {
			return bunny.ErrNotFound
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Post("/dnszone/{zoneID}/certificate/issue", handler.HandleIssueCertificate)

	req := httptest.NewRequest(http.MethodPost, "/dnszone/999/certificate/issue", bytes.NewBufferString(`{"Domain":"test.com"}`))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d, got %d", http.StatusNotFound, w.Code)
	}
}

func TestHandleIssueCertificate_BunnyError(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		issueCertificateFunc: func(_ context.Context, _ int64, _ string) error {
			return fmt.Errorf("connection failed")
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Post("/dnszone/{zoneID}/certificate/issue", handler.HandleIssueCertificate)

	req := httptest.NewRequest(http.MethodPost, "/dnszone/1/certificate/issue", bytes.NewBufferString(`{"Domain":"test.com"}`))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

func TestHandleGetStatistics_Success(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		getZoneStatisticsFunc: func(_ context.Context, id int64, dateFrom, dateTo string) (*bunny.ZoneStatisticsResponse, error) {
			return &bunny.ZoneStatisticsResponse{
				TotalQueriesServed: 1000,
				QueriesServedChart: map[string]int64{"2025-01-01": 500},
			}, nil
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Get("/dnszone/{zoneID}/statistics", handler.HandleGetStatistics)

	req := httptest.NewRequest(http.MethodGet, "/dnszone/1/statistics", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	var resp bunny.ZoneStatisticsResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if resp.TotalQueriesServed != 1000 {
		t.Errorf("expected 1000 total queries, got %d", resp.TotalQueriesServed)
	}
}

func TestHandleGetStatistics_WithQueryParams(t *testing.T) {
	t.Parallel()
	var capturedFrom, capturedTo string
	mockClient := &mockBunnyClient{
		getZoneStatisticsFunc: func(_ context.Context, _ int64, dateFrom, dateTo string) (*bunny.ZoneStatisticsResponse, error) {
			capturedFrom = dateFrom
			capturedTo = dateTo
			return &bunny.ZoneStatisticsResponse{TotalQueriesServed: 500}, nil
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Get("/dnszone/{zoneID}/statistics", handler.HandleGetStatistics)

	req := httptest.NewRequest(http.MethodGet, "/dnszone/1/statistics?dateFrom=2025-01-01&dateTo=2025-01-31", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}
	if capturedFrom != "2025-01-01" {
		t.Errorf("expected dateFrom 2025-01-01, got %s", capturedFrom)
	}
	if capturedTo != "2025-01-31" {
		t.Errorf("expected dateTo 2025-01-31, got %s", capturedTo)
	}
}

func TestHandleGetStatistics_InvalidZoneID(t *testing.T) {
	t.Parallel()
	handler := NewHandler(&mockBunnyClient{}, slog.Default())

	r := chi.NewRouter()
	r.Get("/dnszone/{zoneID}/statistics", handler.HandleGetStatistics)

	req := httptest.NewRequest(http.MethodGet, "/dnszone/abc/statistics", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestHandleGetStatistics_NotFound(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		getZoneStatisticsFunc: func(_ context.Context, _ int64, _, _ string) (*bunny.ZoneStatisticsResponse, error) {
			return nil, bunny.ErrNotFound
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Get("/dnszone/{zoneID}/statistics", handler.HandleGetStatistics)

	req := httptest.NewRequest(http.MethodGet, "/dnszone/999/statistics", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d, got %d", http.StatusNotFound, w.Code)
	}
}

func TestHandleGetStatistics_BunnyError(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		getZoneStatisticsFunc: func(_ context.Context, _ int64, _, _ string) (*bunny.ZoneStatisticsResponse, error) {
			return nil, fmt.Errorf("connection failed")
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Get("/dnszone/{zoneID}/statistics", handler.HandleGetStatistics)

	req := httptest.NewRequest(http.MethodGet, "/dnszone/1/statistics", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

func TestHandleTriggerScan_Success(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		triggerDNSScanFunc: func(_ context.Context, _ *bunny.DNSScanRequest) (*bunny.DNSScanTriggerResponse, error) {
			return &bunny.DNSScanTriggerResponse{JobID: "j1"}, nil
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Post("/dnszone/records/scan", handler.HandleTriggerScan)

	body := `{"Domain":"test.com"}`
	req := httptest.NewRequest(http.MethodPost, "/dnszone/records/scan", bytes.NewBufferString(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}
}

func TestHandleTriggerScan_EmptyDomain(t *testing.T) {
	t.Parallel()
	handler := NewHandler(&mockBunnyClient{}, slog.Default())

	r := chi.NewRouter()
	r.Post("/dnszone/records/scan", handler.HandleTriggerScan)

	body := `{"Domain":""}`
	req := httptest.NewRequest(http.MethodPost, "/dnszone/records/scan", bytes.NewBufferString(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestHandleTriggerScan_InvalidBody(t *testing.T) {
	t.Parallel()
	handler := NewHandler(&mockBunnyClient{}, slog.Default())

	r := chi.NewRouter()
	r.Post("/dnszone/records/scan", handler.HandleTriggerScan)

	req := httptest.NewRequest(http.MethodPost, "/dnszone/records/scan", bytes.NewBufferString(`{invalid`))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestHandleTriggerScan_NotFound(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		triggerDNSScanFunc: func(_ context.Context, _ *bunny.DNSScanRequest) (*bunny.DNSScanTriggerResponse, error) {
			return nil, bunny.ErrNotFound
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Post("/dnszone/records/scan", handler.HandleTriggerScan)

	body := `{"Domain":"nonexistent.com"}`
	req := httptest.NewRequest(http.MethodPost, "/dnszone/records/scan", bytes.NewBufferString(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d, got %d", http.StatusNotFound, w.Code)
	}
}

func TestHandleTriggerScan_BunnyError(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		triggerDNSScanFunc: func(_ context.Context, _ *bunny.DNSScanRequest) (*bunny.DNSScanTriggerResponse, error) {
			return nil, fmt.Errorf("connection failed")
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Post("/dnszone/records/scan", handler.HandleTriggerScan)

	body := `{"Domain":"test.com"}`
	req := httptest.NewRequest(http.MethodPost, "/dnszone/records/scan", bytes.NewBufferString(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

func TestHandleGetScanResult_Success(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		getDNSScanResultFunc: func(_ context.Context, _ int64) (*bunny.DNSScanResult, error) {
			return &bunny.DNSScanResult{
				Records: []bunny.DNSScanRecord{
					{},
				},
			}, nil
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Get("/dnszone/{zoneID}/records/scan", handler.HandleGetScanResult)

	req := httptest.NewRequest(http.MethodGet, "/dnszone/1/records/scan", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}

	var resp bunny.DNSScanResult
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if len(resp.Records) != 1 {
		t.Errorf("expected 1 record, got %d", len(resp.Records))
	}
}

func TestHandleGetScanResult_InvalidZoneID(t *testing.T) {
	t.Parallel()
	handler := NewHandler(&mockBunnyClient{}, slog.Default())

	r := chi.NewRouter()
	r.Get("/dnszone/{zoneID}/records/scan", handler.HandleGetScanResult)

	req := httptest.NewRequest(http.MethodGet, "/dnszone/abc/records/scan", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestHandleGetScanResult_NotFound(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		getDNSScanResultFunc: func(_ context.Context, _ int64) (*bunny.DNSScanResult, error) {
			return nil, bunny.ErrNotFound
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Get("/dnszone/{zoneID}/records/scan", handler.HandleGetScanResult)

	req := httptest.NewRequest(http.MethodGet, "/dnszone/999/records/scan", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d, got %d", http.StatusNotFound, w.Code)
	}
}

func TestHandleGetScanResult_BunnyError(t *testing.T) {
	t.Parallel()
	mockClient := &mockBunnyClient{
		getDNSScanResultFunc: func(_ context.Context, _ int64) (*bunny.DNSScanResult, error) {
			return nil, fmt.Errorf("connection failed")
		},
	}
	handler := NewHandler(mockClient, slog.Default())

	r := chi.NewRouter()
	r.Get("/dnszone/{zoneID}/records/scan", handler.HandleGetScanResult)

	req := httptest.NewRequest(http.MethodGet, "/dnszone/1/records/scan", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

// TestHandleBunnyError_UpstreamFailures checks how failures of bunny.net
// itself reach the client: 502 for 5xx answers and unreachable bunny.net,
// 504 for timeouts, always with the hint that a change may have been
// applied (a timed-out PUT can create its record anyway; measured against
// the real API), and never with the upstream 5xx text.
func TestHandleBunnyError_UpstreamFailures(t *testing.T) {
	t.Parallel()
	timeout := &url.Error{Op: "Put", URL: "https://api.bunny.net/dnszone/1/records", Err: context.DeadlineExceeded}
	tests := []struct {
		name       string
		err        error
		wantStatus int
	}{
		{"5xx with structured body", &bunny.APIError{StatusCode: http.StatusInternalServerError, ErrorKey: "error", Message: "internal stack trace secret"}, http.StatusBadGateway},
		{"503 with structured body", &bunny.APIError{StatusCode: http.StatusServiceUnavailable, Message: "secret maintenance note"}, http.StatusBadGateway},
		{"5xx without body", &bunny.ServerError{StatusCode: http.StatusBadGateway}, http.StatusBadGateway},
		{"wrapped 5xx", fmt.Errorf("failed to update zone: %w", &bunny.ServerError{StatusCode: http.StatusGatewayTimeout}), http.StatusBadGateway},
		{"client timeout", timeout, http.StatusGatewayTimeout},
		{"wrapped timeout", fmt.Errorf("failed to import records: %w", timeout), http.StatusGatewayTimeout},
		{"deadline exceeded", context.DeadlineExceeded, http.StatusGatewayTimeout},
		{"connection refused", &url.Error{Op: "Get", URL: "https://api.bunny.net/dnszone", Err: errors.New("dial tcp: connection refused")}, http.StatusBadGateway},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w := httptest.NewRecorder()
			handleBunnyError(w, newTestRequest(http.MethodGet, "/dnszone", nil, nil), tt.err)

			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}
			var body map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("body is not JSON: %v (%s)", err, w.Body.String())
			}
			if !strings.Contains(body["error"], "may have been applied") {
				t.Errorf("error = %q, want the hint that a change may have been applied", body["error"])
			}
			if strings.Contains(w.Body.String(), "secret") {
				t.Errorf("upstream 5xx text reached the client: %s", w.Body.String())
			}
		})
	}
}

// scopedTXTRequest returns a request for a scoped token that may change only
// TXT records in zone 1.
func scopedTXTRequest(method, path string, body io.Reader, params map[string]string) *http.Request {
	r := newTestRequest(method, path, body, params)
	ctx := auth.WithToken(r.Context(), &storage.Token{ID: 7, Name: "acme"})
	ctx = auth.WithAdmin(ctx, false)
	ctx = auth.WithPermissions(ctx, []*storage.Permission{{
		ZoneID: 1, AllowedActions: []string{"list_records", "update_record", "delete_record"}, RecordTypes: []string{"TXT"},
	}})
	return r.WithContext(ctx)
}

// zoneWithTXTAndA is zone 1 with a TXT record (Id 10) and an A record (Id 11).
func zoneWithTXTAndA() *bunny.Zone {
	return &bunny.Zone{ID: 1, Domain: "example.com", Records: []bunny.Record{
		{ID: 10, Type: 3, Name: new("_acme-challenge"), Value: new("v")},
		{ID: 11, Type: 0, Name: new("www"), Value: new("192.0.2.1")},
	}}
}

// TestRecordChanges_CheckTheExistingRecordType checks that a scoped token
// limited to TXT can neither delete nor update a record of another type:
// the request names no type (delete) or only the new one (update). The answer
// is the same 404 as for a record that is not in the zone.
func TestRecordChanges_CheckTheExistingRecordType(t *testing.T) {
	t.Parallel()
	txtBody := `{"Type":3,"Name":"www","Value":"x","Ttl":300}`
	tests := []struct {
		name     string
		method   string
		recordID string
		zoneErr  error
		want     int
		upstream bool // whether the change reaches bunny.net
	}{
		{"delete TXT record", http.MethodDelete, "10", nil, http.StatusNoContent, true},
		{"delete A record", http.MethodDelete, "11", nil, http.StatusNotFound, false},
		{"delete record not in zone", http.MethodDelete, "99", nil, http.StatusNotFound, false},
		{"delete, zone lookup fails", http.MethodDelete, "10", &bunny.ServerError{StatusCode: http.StatusBadGateway}, http.StatusBadGateway, false},
		{"update TXT record", http.MethodPost, "10", nil, http.StatusNoContent, true},
		{"update A record with a TXT body", http.MethodPost, "11", nil, http.StatusNotFound, false},
		{"update record not in zone", http.MethodPost, "99", nil, http.StatusNotFound, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			changed := false
			client := &mockBunnyClient{
				getZoneFunc: func(context.Context, int64) (*bunny.Zone, error) {
					if tt.zoneErr != nil {
						return nil, tt.zoneErr
					}
					return zoneWithTXTAndA(), nil
				},
				deleteRecordFunc: func(context.Context, int64, int64) error { changed = true; return nil },
				updateRecordFunc: func(context.Context, int64, int64, *bunny.AddRecordRequest) (*bunny.Record, error) {
					changed = true
					return nil, nil
				},
			}
			h := NewHandler(client, slog.New(slog.DiscardHandler))
			var body io.Reader
			if tt.method == http.MethodPost {
				body = strings.NewReader(txtBody)
			}
			params := map[string]string{"zoneID": "1", "recordID": tt.recordID}
			r := scopedTXTRequest(tt.method, "/dnszone/1/records/"+tt.recordID, body, params)
			w := httptest.NewRecorder()
			if tt.method == http.MethodDelete {
				h.HandleDeleteRecord(w, r)
			} else {
				h.HandleUpdateRecord(w, r)
			}
			if w.Code != tt.want {
				t.Errorf("status = %d, want %d (%s)", w.Code, tt.want, w.Body.String())
			}
			if changed != tt.upstream {
				t.Errorf("change sent to bunny.net = %v, want %v", changed, tt.upstream)
			}
		})
	}
}

// TestRecordChanges_AdminNeedsNoLookup checks that admins (no KeyInfo) are
// not limited by record type and cost no extra lookup.
func TestRecordChanges_AdminNeedsNoLookup(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		getZoneFunc: func(context.Context, int64) (*bunny.Zone, error) {
			t.Error("unexpected zone lookup for an admin")
			return zoneWithTXTAndA(), nil
		},
		deleteRecordFunc: func(context.Context, int64, int64) error { return nil },
	}
	h := NewHandler(client, slog.New(slog.DiscardHandler))
	r := newTestRequest(http.MethodDelete, "/dnszone/1/records/11", nil, map[string]string{"zoneID": "1", "recordID": "11"})
	r = r.WithContext(auth.WithAdmin(auth.WithToken(r.Context(), &storage.Token{ID: 1, IsAdmin: true}), true))
	w := httptest.NewRecorder()
	h.HandleDeleteRecord(w, r)
	if w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", w.Code)
	}
}

// TestHandleListZones_FiltersRecordsForScopedTokens checks that the records
// inside listed zones follow the token's record types, and that an admin
// sees every zone and record.
func TestHandleListZones_FiltersRecordsForScopedTokens(t *testing.T) {
	t.Parallel()
	list := func() *bunny.ListZonesResponse {
		return &bunny.ListZonesResponse{Items: []bunny.Zone{*zoneWithTXTAndA(), {ID: 2, Domain: "other.example"}}, TotalItems: 2}
	}
	client := &mockBunnyClient{listZonesFunc: func(context.Context, *bunny.ListZonesOptions) (*bunny.ListZonesResponse, error) {
		return list(), nil
	}}
	h := NewHandler(clientWithZones(t, list().Items...), slog.New(slog.DiscardHandler))

	w := httptest.NewRecorder()
	h.HandleListZones(w, scopedTXTRequest(http.MethodGet, "/dnszone", nil, nil))
	var scoped bunny.ListZonesResponse
	if err := json.Unmarshal(w.Body.Bytes(), &scoped); err != nil {
		t.Fatal(err)
	}
	if len(scoped.Items) != 1 || len(scoped.Items[0].Records) != 1 || scoped.Items[0].Records[0].Type != 3 {
		t.Errorf("scoped token sees %+v, want zone 1 with only the TXT record", scoped.Items)
	}

	h = NewHandler(client, slog.New(slog.DiscardHandler))
	r := newTestRequest(http.MethodGet, "/dnszone", nil, nil)
	r = r.WithContext(auth.WithAdmin(auth.WithToken(r.Context(), &storage.Token{ID: 1, IsAdmin: true}), true))
	w = httptest.NewRecorder()
	h.HandleListZones(w, r)
	var admin bunny.ListZonesResponse
	if err := json.Unmarshal(w.Body.Bytes(), &admin); err != nil {
		t.Fatal(err)
	}
	if len(admin.Items) != 2 || len(admin.Items[0].Records) != 2 {
		t.Errorf("admin sees %+v, want both zones with all records", admin.Items)
	}
}

// brokenWriter is the connection to a client that has disconnected.
type brokenWriter struct{ http.ResponseWriter }

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("connection reset") }

// TestWriteJSON_Failure: a failed write is logged as an error, unless the
// request has ended.
func TestWriteJSON_Failure(t *testing.T) { // not parallel: replaces the default logger
	old := slog.Default()
	defer slog.SetDefault(old)
	for _, ended := range []bool{false, true} {
		var logs bytes.Buffer
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
		ctx, cancel := context.WithCancel(t.Context())
		if ended {
			cancel()
		}
		r := newTestRequest(http.MethodGet, "/", nil, nil).WithContext(ctx)
		writeJSON(brokenWriter{httptest.NewRecorder()}, r, http.StatusOK, "data")
		cancel()
		if logged := strings.Contains(logs.String(), "failed to encode JSON response"); logged == ended {
			t.Errorf("request ended %v: log %q", ended, logs.String())
		}
	}
}

// TestEncode: the same text as json.Encoder writes, also for a large answer. An
// error of the client ends it, and does not get into the next answer.
func TestEncode(t *testing.T) {
	t.Parallel()
	name := "a<b>&\u2028\xff\"\\é"
	value := strings.Repeat("v", 100)
	records := make([]bunny.Record, 3000)
	for i := range records {
		records[i] = bunny.Record{ID: int64(i), Type: 3, Name: &name, Value: &value}
	}
	for _, data := range []any{map[string]string{"b": name, "a": ""}, []bunny.Record{}, []bunny.Record(nil), &bunny.Zone{Domain: name, Records: records}, nil} {
		var got, want bytes.Buffer
		if err := json.NewEncoder(&want).Encode(data); err != nil {
			t.Fatal(err)
		}
		if err := encode(&failingWriter{}, data); err == nil {
			t.Errorf("%T: no error of the client", data)
		}
		if err := encode(&got, data); err != nil || !bytes.Equal(got.Bytes(), want.Bytes()) {
			t.Errorf("%T: %.300s (error %v), want %.300s", data, &got, err, &want)
		}
	}
	if err := encode(io.Discard, make(chan int)); err == nil {
		t.Error("no error for a value that has no JSON")
	}
}

type failingWriter struct{}

func (*failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
