// Package proxy implements the API proxy for bunny.net requests.
package proxy

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/logging"
)

// BunnyClient defines the bunny.net API operations needed by the proxy.
// This interface enables testing with mock implementations.
type BunnyClient interface {
	// ListZones retrieves all DNS zones with optional filtering.
	ListZones(ctx context.Context, opts *bunny.ListZonesOptions) (*bunny.ListZonesResponse, error)

	// CreateZone creates a new DNS zone.
	CreateZone(ctx context.Context, domain string) (*bunny.Zone, error)

	// GetZone retrieves a single zone by ID, including all records.
	GetZone(ctx context.Context, id int64) (*bunny.Zone, error)

	// ListRecords retrieves one page of a zone's records (GET /dnszone/{id}/records).
	ListRecords(ctx context.Context, zoneID int64, opts *bunny.ListRecordsOptions) (*bunny.ListRecordsResponse, error)

	// DeleteZone deletes a DNS zone by ID.
	DeleteZone(ctx context.Context, id int64) error
	// UpdateZone updates zone-level settings.
	UpdateZone(ctx context.Context, id int64, req *bunny.UpdateZoneRequest) (*bunny.Zone, error)
	// CheckZoneAvailability checks if a domain name is available to be added as a zone.
	CheckZoneAvailability(ctx context.Context, name string) (*bunny.CheckAvailabilityResponse, error)

	// ImportRecords imports DNS records from BIND zone file format.
	ImportRecords(ctx context.Context, zoneID int64, body io.Reader, contentType string) (*bunny.ImportRecordsResponse, error)

	// ExportRecords exports DNS records in BIND zone file format.
	ExportRecords(ctx context.Context, zoneID int64) (*bunny.ExportRecordsResponse, error)
	// EnableDNSSEC enables DNSSEC for a DNS zone.
	EnableDNSSEC(ctx context.Context, zoneID int64) (*bunny.DNSSECResponse, error)
	// DisableDNSSEC disables DNSSEC for a DNS zone.
	DisableDNSSEC(ctx context.Context, zoneID int64) (*bunny.DNSSECResponse, error)
	// IssueCertificate triggers issuance of a wildcard SSL certificate.
	IssueCertificate(ctx context.Context, zoneID int64, domain string) error
	// GetZoneStatistics retrieves DNS query statistics for a zone.
	GetZoneStatistics(ctx context.Context, zoneID int64, dateFrom, dateTo string) (*bunny.ZoneStatisticsResponse, error)
	// TriggerDNSScan triggers a background DNS record scan of a zone or a domain.
	TriggerDNSScan(ctx context.Context, req *bunny.DNSScanRequest) (*bunny.DNSScanTriggerResponse, error)

	// GetDNSScanResult retrieves the latest DNS record scan result.
	GetDNSScanResult(ctx context.Context, zoneID int64) (*bunny.DNSScanResult, error)
	// AddRecord creates a new DNS record in the specified zone.
	AddRecord(ctx context.Context, zoneID int64, req *bunny.AddRecordRequest) (*bunny.Record, error)

	// UpdateRecord updates an existing DNS record in the specified zone.
	UpdateRecord(ctx context.Context, zoneID, recordID int64, req *bunny.AddRecordRequest) (*bunny.Record, error)

	// DeleteRecord removes a DNS record from the specified zone.
	DeleteRecord(ctx context.Context, zoneID, recordID int64) error
}

// Handler handles proxy requests to bunny.net API.
type Handler struct {
	client BunnyClient
	logger *slog.Logger
}

// NewHandler creates a new proxy handler.
// If logger is nil, slog.Default() will be used.
func NewHandler(client BunnyClient, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{
		client: client,
		logger: logger,
	}
}

// log returns the logger for a request: with its request ID, and who made it.
func (h *Handler) log(ctx context.Context) *slog.Logger {
	return logging.FromContext(ctx, h.logger)
}

// writeJSON writes a JSON response with the given status code.
func writeJSON(w http.ResponseWriter, r *http.Request, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil && r.Context().Err() == nil {
		// Log encoding errors but don't fail the response. If the request has
		// ended, the client is gone: not an error of the proxy.
		logging.FromContext(r.Context(), slog.Default()).Error("failed to encode JSON response", "error", err)
	}
}

// parseID returns the ID of a zone or record (what) in the path. If it cannot
// be read, it answers 400 and returns false.
func parseID(w http.ResponseWriter, r *http.Request, what string) (int64, bool) {
	param := chi.URLParam(r, what+"ID")
	if param == "" {
		writeError(w, http.StatusBadRequest, "missing "+what+" ID")
		return 0, false
	}
	id, err := strconv.ParseInt(param, 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid "+what+" ID")
		return 0, false
	}
	return id, true
}

// pageBounds returns the slice bounds of a page (from 1) in a list of total
// items. A page past the end is empty. It compares before it multiplies,
// because (page-1)*perPage overflows for very large page numbers.
func pageBounds(page, perPage, total int) (from, to int) {
	from = total
	if page-1 <= total/perPage {
		from = min((page-1)*perPage, total)
	}
	return from, min(from+perPage, total)
}
