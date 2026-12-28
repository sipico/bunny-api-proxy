// Package proxy implements the API proxy for bunny.net requests.
package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"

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

	// GetZoneKeeping retrieves a single zone by ID, with the records for which
	// keep returns true; nil keeps all. keep may change the record.
	// few says that it keeps almost none.
	GetZoneKeeping(ctx context.Context, id int64, keep func(*bunny.Record) bool, few bool) (*bunny.Zone, error)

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
	if err := encode(w, data); err != nil && r.Context().Err() == nil {
		// Log encoding errors but don't fail the response. If the request has
		// ended, the client is gone: not an error of the proxy.
		logging.FromContext(r.Context(), slog.Default()).Error("failed to encode JSON response", "error", err)
	}
}

// writers are the buffers of encode, for the next answers.
var writers = sync.Pool{New: func() any { return bufio.NewWriterSize(nil, 64<<10) }}

// encode writes data like json.Encoder, but not only when it has the whole text: a
// large zone then needs that memory a second time.
func encode(w io.Writer, data any) error {
	out, ok := writers.Get().(*bufio.Writer)
	if !ok { // coverage-ignore: the pool has nothing else
		return errors.New("not a writer")
	}
	defer writers.Put(out)
	defer out.Reset(nil) // does not keep w
	out.Reset(w)
	if err := jsonv2.MarshalWrite(out, data, json.DefaultOptionsV1()); err != nil {
		return err
	}
	if err := out.WriteByte('\n'); err != nil {
		return err
	}
	return out.Flush()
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

// text returns the text of an optional field, or "".
func text(field *string) string {
	if field == nil {
		return ""
	}
	return *field
}
