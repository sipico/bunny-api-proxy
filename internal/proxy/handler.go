// Package proxy implements the API proxy for bunny.net requests.
package proxy

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/go-chi/chi/v5"
	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/logging"
	"github.com/sipico/bunny-api-proxy/internal/middleware"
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

// writeError writes a JSON error response.
func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	//nolint:errcheck
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// writeBodyError answers a request whose body is too large or not usable.
func writeBodyError(w http.ResponseWriter, err error) {
	if text, tooLarge := middleware.BodyTooLarge(err); tooLarge {
		writeError(w, http.StatusRequestEntityTooLarge, text)
		return
	}
	writeError(w, http.StatusBadRequest, "invalid request body")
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

// handleBunnyError maps bunny.net client errors to appropriate HTTP responses.
// It logs errors to help with debugging upstream issues.
func handleBunnyError(w http.ResponseWriter, r *http.Request, err error) {
	writeBunnyError(w, r, err, mayHaveBeenApplied)
}

// writeBunnyError is handleBunnyError with the text about the result of the
// request, for the errors that do not say it: mayHaveBeenApplied or
// nothingChanged.
func writeBunnyError(w http.ResponseWriter, r *http.Request, err error, result string) {
	logger := logging.FromContext(r.Context(), slog.Default())
	var unusable *bunny.UnusableStatusError
	var tooLarge *bunny.TooLargeError
	var rateLimit *bunny.RateLimitError
	var unexpected *bunny.UnexpectedStatusError
	var unreadable *bunny.UnreadableAnswerError
	var refused *auth.RefusedError
	switch {
	case middleware.ClientGone(w, r, slog.Default(), err):
	case errors.As(err, &refused):
		auth.LogRefusal(r.Context(), slog.Default(), r, refused.Reason, refused.Log, refused.Attrs...)
		writeError(w, refused.Status, refused.Message)
	case errors.Is(err, auth.ErrRecheck):
		logger.Error("could not check the token again before a change", "error", err)
		if r.Method != http.MethodDelete { // only a delete is repeated, and may have been sent before
			result = nothingChanged
		}
		if isUpstreamTimeout(err) {
			writeError(w, http.StatusGatewayTimeout, "the request took too long. "+result)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal error. "+result)
	case errors.Is(err, bunny.ErrNotFound):
		writeError(w, http.StatusNotFound, "resource not found")
	case errors.Is(err, bunny.ErrUnauthorized):
		// Master key issue - proxy's bunny.net credentials are invalid
		logger.Error("upstream authentication failed", "error", err)
		writeError(w, http.StatusBadGateway, "upstream authentication failed")
	case errors.Is(err, bunny.ErrForbidden):
		handleRefusedKey(w, r, err)
	case errors.As(err, &rateLimit):
		// Not carried out, so without mayHaveBeenApplied. bunny.net's text is
		// left out: it may be about the account of the proxy's key.
		logger.Warn("bunny.net limits the number of requests", "method", r.Method,
			"route", chi.RouteContext(r.Context()).RoutePattern(), "retry_after", rateLimit.RetryAfter)
		if rateLimit.RetryAfter != "" {
			w.Header().Set("Retry-After", rateLimit.RetryAfter)
		}
		writeError(w, http.StatusTooManyRequests,
			"bunny.net limits the number of requests. Wait before you try again.")
	case isUpstreamTimeout(err):
		// The request may have reached bunny.net and been applied: measured
		// against the real API, PUTs whose client timed out had created
		// their record. Writes are not retried (see bunny.RetryTransport).
		logger.Error("bunny.net did not answer in time", "error", err)
		writeError(w, http.StatusGatewayTimeout,
			"bunny.net did not answer in time. "+result)
	case isUpstreamServerError(err):
		// bunny.net's own text can repeat the request. Only the debug log of
		// bunny.LoggingTransport has it.
		logger.Error("bunny.net server error", "status", upstreamStatus(err), "error", err)
		writeError(w, http.StatusBadGateway,
			fmt.Sprintf("bunny.net returned an error (HTTP %d). %s", upstreamStatus(err), result))
	case isUpstreamUnreachable(err):
		logger.Error("bunny.net unreachable", "error", err)
		writeError(w, http.StatusBadGateway,
			"could not reach bunny.net or the connection broke. "+result)
	case errors.As(err, &unusable):
		msg := "unexpected status from bunny.net"
		if unusable.StatusCode >= 300 {
			msg = "bunny.net answered with a redirect, which the proxy does not follow"
		}
		logger.Error(msg, "status", unusable.StatusCode)
		writeError(w, http.StatusBadGateway,
			fmt.Sprintf("bunny.net returned an unexpected answer (HTTP %d). %s", unusable.StatusCode, result))
	case errors.As(err, &tooLarge):
		logger.Error("answer from bunny.net is too large",
			"status", tooLarge.StatusCode, "limit_bytes", bunny.MaxResponseSize)
		writeError(w, http.StatusBadGateway,
			fmt.Sprintf("the answer from bunny.net is larger than %d MiB. %s", bunny.MaxResponseSize>>20, result))
	case errors.As(err, &unreadable):
		logger.Error("the answer from bunny.net is not readable", "method", r.Method,
			"route", chi.RouteContext(r.Context()).RoutePattern(), "status", unreadable.StatusCode, "error", unreadable.Err)
		writeError(w, http.StatusBadGateway,
			fmt.Sprintf("the answer from bunny.net (HTTP %d) is not readable. %s", unreadable.StatusCode, result))
	case errors.As(err, &unexpected) && isRefusal(unexpected.StatusCode):
		logger.Warn("bunny.net refused the request without a message", "method", r.Method,
			"route", chi.RouteContext(r.Context()).RoutePattern(), "status", unexpected.StatusCode, "error_key", unexpected.ErrorKey)
		writeError(w, unexpected.StatusCode, fmt.Sprintf("bunny.net refused the request (HTTP %d).", unexpected.StatusCode))
	case errors.As(err, &unexpected):
		logger.Error("unexpected status from bunny.net", "status", unexpected.StatusCode, "error_key", unexpected.ErrorKey)
		writeError(w, http.StatusBadGateway,
			fmt.Sprintf("bunny.net returned an unexpected answer (HTTP %d). %s", unexpected.StatusCode, result))
	default:
		// Check if it's a structured APIError with a specific status code
		if apiErr, ok := errors.AsType[*bunny.APIError](err); ok {
			if apiErr.StatusCode < 400 { // 5xx and higher are handled above
				// Not an error status. Passed on, it would look like a
				// success, or panic in WriteHeader (below 100).
				logger.Error("unexpected status from bunny.net", "status", apiErr.StatusCode, "error", err)
				writeError(w, http.StatusBadGateway,
					fmt.Sprintf("bunny.net returned an unexpected answer (HTTP %d). %s", apiErr.StatusCode, result))
				return
			}
			// Forward the APIError status code (e.g., 400 for validation errors)
			writeError(w, apiErr.StatusCode, apiErr.Message)
			return
		}
		// Generic errors - log for debugging
		logger.Error("bunny.net API error", "error", err)
		writeError(w, http.StatusInternalServerError, "internal server error")
	}
}

// mayHaveBeenApplied is added when the proxy does not know the result: bunny.net
// may have applied a change although it did not confirm it.
const mayHaveBeenApplied = "If this request changes data, it may have been applied: check before retrying."

// nothingChanged is added instead when the change was not sent to bunny.net,
// see zoneBeforeChange.
const nothingChanged = "Nothing was changed."

// isRefusal reports a 4xx status that is about the client's own request, so
// that the client can use it. Any other one (such as 407, 408 or 499) is about
// the connection between the proxy and bunny.net.
func isRefusal(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusConflict, http.StatusRequestEntityTooLarge,
		http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// isUpstreamTimeout reports a timeout while waiting for bunny.net,
// including the deadline of the request itself.
func isUpstreamTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// isUpstreamServerError reports a 5xx answer from bunny.net, with or without
// a structured body.
func isUpstreamServerError(err error) bool {
	return upstreamStatus(err) >= 500
}

// upstreamStatus returns bunny.net's status code for a 5xx error, or 0.
func upstreamStatus(err error) int {
	if serverErr, ok := errors.AsType[*bunny.ServerError](err); ok {
		return serverErr.StatusCode
	}
	var apiErr *bunny.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode >= 500 {
		return apiErr.StatusCode
	}
	return 0
}

// isUpstreamUnreachable reports a transport failure talking to bunny.net
// (connection refused, DNS, connection reset), or a connection that broke in
// the middle of the answer.
func isUpstreamUnreachable(err error) bool {
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}

// getZone reads a zone, and makes sure that the answer is that zone: a scoped
// token must never see, or be checked with, a zone that it was not granted, and
// an admin must not work on the wrong one.
func (h *Handler) getZone(ctx context.Context, id int64) (*bunny.Zone, error) {
	zone, err := h.client.GetZone(ctx, id)
	if err == nil && (zone == nil || zone.ID != id) {
		return nil, &bunny.APIError{StatusCode: http.StatusOK, ErrorKey: "wrong_zone",
			Message: fmt.Sprintf("the answer for zone %d is not that zone", id)}
	}
	return zone, err
}

// zoneBeforeChange reads the zone that a scoped token wants to change, for the
// checks before the change. If it cannot, it writes the response and returns
// nil: nothing was sent to bunny.net that changes anything.
func (h *Handler) zoneBeforeChange(w http.ResponseWriter, r *http.Request, zoneID int64) *bunny.Zone {
	zone, err := h.getZone(r.Context(), zoneID)
	if err != nil {
		writeBunnyError(w, r, err, nothingChanged)
		return nil
	}
	return zone
}

// authorizeExistingRecord checks, for a scoped token, that the record it wants
// to change or delete has a type and a name that its permission for the zone
// allows. Without this a TXT-only token could delete or rewrite A or MX records
// (the request itself names no type, or only the new one). It looks the record
// up in the zone. A record that is not allowed gets the same 404 as one that is
// not in the zone, and as bunny.net's own 404 in handleBunnyError, so that the
// token cannot find out which IDs exist; only the log has the reason. Admins
// need no lookup. For an update, update is the request: its new name must be
// allowed in this zone, and its admin-only fields must have the values of that
// same record, and are removed from it, see auth.RemoveAdminOnlyFields. For a
// delete it is nil. On refusal it writes the response and returns false. It
// also returns the record as it was in the zone, or nil for an admin.
func (h *Handler) authorizeExistingRecord(w http.ResponseWriter, r *http.Request, zoneID, recordID int64, update *bunny.AddRecordRequest) (existing *bunny.Record, ok bool) {
	keyInfo := auth.GetKeyInfo(r.Context())
	if keyInfo == nil {
		return nil, true
	}
	zone := h.zoneBeforeChange(w, r, zoneID)
	if zone == nil {
		return nil, false
	}
	// Before the search for the record: the answer is the same for every ID.
	if update != nil && update.Name != nil && !h.authorizeNewName(w, r, auth.ActionUpdateRecord, zoneID, update.Name, zone) {
		return nil, false
	}
	refused := func(rec *bunny.Record, msg string, attrs ...any) {
		action := auth.ActionUpdateRecord
		if update == nil {
			action = auth.ActionDeleteRecord
		}
		auth.LogRefusal(r.Context(), h.logger, r, auth.ReasonDenied, msg, append(attrs, "action", string(action),
			"zone_id", zoneID, "record_id", recordID, "record_type", auth.MapRecordTypeToString(rec.Type), "name", text(rec.Name))...)
	}
	// It does not stop at the first one: if two records had the same ID, the
	// change could be for either of them.
	for i := range zone.Records {
		rec := &zone.Records[i]
		if rec.ID != recordID {
			continue
		}
		if why := auth.RecordRefusal(keyInfo, zoneID, rec); why != "" {
			refused(rec, why)
			existing = nil
			break
		}
		existing = rec
	}
	if existing == nil {
		writeError(w, http.StatusNotFound, "resource not found")
		return nil, false
	}
	if update != nil {
		if changed := auth.ChangedAdminOnlyFields(update, existing); len(changed) > 0 {
			refused(existing, "permission denied", "fields", strings.Join(changed, ", "))
			auth.WriteAdminOnlyFields(w, changed)
			return nil, false
		}
		auth.RemoveAdminOnlyFields(update)
	}
	return existing, true
}

// authorizeNewName checks the name that a scoped token gives a record in this
// zone, see auth.NewNameAllowed; the middleware does not know the domain of the
// zone. On refusal it writes the response and returns false.
func (h *Handler) authorizeNewName(w http.ResponseWriter, r *http.Request, action auth.Action, zoneID int64, name *string, zone *bunny.Zone) bool {
	if auth.NewNameAllowed(auth.GetKeyInfo(r.Context()), zoneID, name, zone.Domain) {
		return true
	}
	auth.LogRefusal(r.Context(), h.logger, r, auth.ReasonDenied, "permission denied",
		"action", string(action), "zone_id", zoneID, "name", text(name))
	writeError(w, http.StatusForbidden, "permission denied")
	return false
}

// filterRecordsByPermission returns the records that a token may see: for an
// admin (keyInfo nil) all of them, for a scoped token those with an allowed
// type and name, see scopedRecord.
func filterRecordsByPermission(records []bunny.Record, keyInfo *auth.KeyInfo, zoneID int64) []bunny.Record {
	if keyInfo == nil || records == nil {
		return records
	}
	filtered := make([]bunny.Record, 0, len(records))
	for _, record := range records {
		if auth.RecordRefusal(keyInfo, zoneID, &record) == "" {
			filtered = append(filtered, scopedRecord(record))
		}
	}
	return filtered
}

// scopedRecord returns a record as a scoped token sees it. Two fields are
// null, because they are not about the record but about another resource of
// the account: the settings of an edge script, which may be secrets, and the
// name of the resource the record is linked to. AcceleratedPullZoneId stays on
// purpose: it is only a number that says how this record is served, and scoped
// tokens have always seen it.
func scopedRecord(record bunny.Record) bunny.Record {
	record.EnviromentalVariables = nil
	record.LinkName = nil
	return record
}

// answerRecord returns bunny.net's answer to an added or updated record, nil if
// it has none, as the token of the request may see it. A record that a scoped
// token may not see is not the one that it added or updated: that is an error,
// as in getZone. status is the status of the answer.
func answerRecord(r *http.Request, zoneID int64, record *bunny.Record, status int) (*bunny.Record, error) {
	keyInfo := auth.GetKeyInfo(r.Context())
	if keyInfo == nil || record == nil {
		return record, nil
	}
	checked := *record
	if checked.Name == nil {
		checked.Name = new("") // the zone itself, as in the request
	}
	if auth.RecordRefusal(keyInfo, zoneID, &checked) != "" {
		return nil, &bunny.APIError{StatusCode: status, ErrorKey: "wrong_record",
			Message: "the answer is not the record that was added or updated"}
	}
	return new(scopedRecord(*record)), nil
}

// readRecordRequest reads the body of a request to add or update a record. If
// it cannot, it answers 400 or 413 and returns nil.
func readRecordRequest(w http.ResponseWriter, r *http.Request) *bunny.AddRecordRequest {
	body, err := io.ReadAll(r.Body)
	if err == nil {
		var req *bunny.AddRecordRequest
		if req, err = bunny.ParseRecordRequest(body); err == nil {
			return req
		}
	}
	writeBodyError(w, err)
	return nil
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

const (
	// zonesMaxPerPage is bunny.net's default and maximum for GET /dnszone.
	zonesMaxPerPage = 1000
	// zonesAtOnce is how many zones one request reads at the same time.
	zonesAtOnce = 5
)

// listNamedZones answers GET /dnszone for a scoped token. It reads the zones
// of its permissions by ID, because bunny.net's list has pages, and a
// bunny.net key limited to selected zones may not list at all. Search, order
// and paging work like at bunny.net, but only over the zones and records the
// token may see.
func (h *Handler) listNamedZones(ctx context.Context, keyInfo *auth.KeyInfo, opts *bunny.ListZonesOptions) (*bunny.ListZonesResponse, error) {
	ids := auth.GetPermittedZoneIDs(keyInfo)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	fetched, err := h.fetchZones(ctx, ids)
	if err != nil {
		return nil, err
	}

	search := strings.ToLower(opts.Search)
	zones := []bunny.Zone{} // Items is always a list, never null
	for i, zone := range fetched {
		if zone != nil && strings.Contains(strings.ToLower(zone.Domain), search) {
			zone.Records = filterRecordsByPermission(zone.Records, keyInfo, ids[i])
			zones = append(zones, *zone)
		}
	}

	// Values below 1 count as not given, as for the other tokens.
	page, perPage := max(opts.Page, 1), zonesMaxPerPage
	if opts.PerPage > 0 {
		perPage = min(opts.PerPage, zonesMaxPerPage)
	}
	from, to := pageBounds(page, perPage, len(zones))
	return &bunny.ListZonesResponse{
		CurrentPage:  page,
		TotalItems:   len(zones),
		HasMoreItems: to < len(zones),
		Items:        zones[from:to],
	}, nil
}

// fetchZones reads zones by ID, a few at a time. The result has one entry per
// ID: nil for a zone that is deleted at bunny.net, or that the proxy's
// bunny.net key may not use. If no zone could be read and the key was refused
// for at least one, or if a zone cannot be read for any other reason, it
// returns an error, so that an incomplete list never looks complete. A
// failure of the second kind also stops the remaining reads.
// All its goroutines have ended when it returns.
func (h *Handler) fetchZones(ctx context.Context, ids []int64) ([]*bunny.Zone, error) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	var (
		wg      sync.WaitGroup
		next    atomic.Int64
		read    atomic.Bool // at least one zone
		zones   = make([]*bunny.Zone, len(ids))
		refused = make([]error, len(ids))

		failOnce, panicOnce sync.Once
		failure             error // the first; later ones may come from stop
		panicked            any
	)
	for range min(zonesAtOnce, len(ids)) {
		wg.Go(func() {
			// A panic in a goroutine would end the whole proxy: hand it to
			// the goroutine of the request, where the middleware handles it.
			defer func() {
				if value := recover(); value != nil {
					h.log(ctx).Error("Panic while reading a zone", "stack", string(debug.Stack()))
					panicOnce.Do(func() { panicked = value })
					stop()
				}
			}()
			for ctx.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= len(ids) {
					return
				}
				zone, err := h.getZone(ctx, ids[i])
				switch {
				case err == nil:
					zones[i] = zone
					read.Store(true)
				case errors.Is(err, bunny.ErrNotFound):
				case bunny.IsKeyRefusal(err):
					refused[i] = err
				default:
					failOnce.Do(func() { failure = err })
					stop()
				}
			}
		})
	}
	wg.Wait()
	if panicked != nil {
		panic(panicked)
	}
	if failure != nil {
		return nil, failure
	}
	if err := ctx.Err(); err != nil { // the request ended between two zones
		return nil, err
	}

	var refusedIDs []int64
	var firstRefusal error
	for i, err := range refused {
		if err != nil {
			if firstRefusal == nil {
				firstRefusal = err
			}
			refusedIDs = append(refusedIDs, ids[i])
		}
	}
	if !read.Load() && firstRefusal != nil {
		return nil, &zonesRefusedError{firstRefusal, refusedIDs}
	}
	for _, id := range refusedIDs {
		h.log(ctx).Warn("zone left out of the zone list: the proxy's bunny.net key has no access to it", "zone_id", id)
	}
	return zones, nil
}

// HandleListZones lists the DNS zones the token may see, with optional
// filtering. Admins get bunny.net's own list.
func (h *Handler) HandleListZones(w http.ResponseWriter, r *http.Request) {
	opts := &bunny.ListZonesOptions{}

	// Parse optional query parameters
	if pageStr := r.URL.Query().Get("page"); pageStr != "" {
		page, err := strconv.Atoi(pageStr)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid page parameter")
			return
		}
		opts.Page = page
	}

	if perPageStr := r.URL.Query().Get("perPage"); perPageStr != "" {
		perPage, err := strconv.Atoi(perPageStr)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid perPage parameter")
			return
		}
		opts.PerPage = perPage
	}

	if search := r.URL.Query().Get("search"); search != "" {
		opts.Search = search
	}

	keyInfo := auth.GetKeyInfo(r.Context())
	var result *bunny.ListZonesResponse
	var err error
	if keyInfo != nil {
		result, err = h.listNamedZones(r.Context(), keyInfo, opts)
	} else {
		result, err = h.client.ListZones(r.Context(), opts)
	}
	if err != nil {
		handleBunnyError(w, r, err)
		return
	}

	// Log the request
	h.log(r.Context()).Info("list zones", "page", opts.Page, "per_page", opts.PerPage)

	// Return successful response
	writeJSON(w, r, http.StatusOK, result)
}

// HandleCreateZone creates a new DNS zone.
// POST /dnszone
// Body: {"Domain": "example.com"}
func (h *Handler) HandleCreateZone(w http.ResponseWriter, r *http.Request) {
	// Parse request body
	var req struct {
		Domain string `json:"Domain"`
	}
	if err := middleware.DecodeJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}

	if req.Domain == "" {
		writeError(w, http.StatusBadRequest, "missing domain")
		return
	}

	// Create zone via bunny client
	zone, err := h.client.CreateZone(r.Context(), req.Domain)
	if err != nil {
		handleBunnyError(w, r, err)
		return
	}

	// Log the request
	h.log(r.Context()).Info("create zone", "domain", req.Domain, "zone_id", zone.ID)

	// Return successful response
	writeJSON(w, r, http.StatusCreated, zone)
}

// HandleGetZone retrieves a single DNS zone by ID.
func (h *Handler) HandleGetZone(w http.ResponseWriter, r *http.Request) {
	zoneID, ok := parseID(w, r, "zone")
	if !ok {
		return
	}

	zone, err := h.getZone(r.Context(), zoneID)
	if err != nil {
		handleBunnyError(w, r, err)
		return
	}

	// Filter records if scoped key
	keyInfo := auth.GetKeyInfo(r.Context())
	zone.Records = filterRecordsByPermission(zone.Records, keyInfo, zoneID)

	// Log the request
	h.log(r.Context()).Info("get zone", "zone_id", zoneID)

	// Return successful response
	writeJSON(w, r, http.StatusOK, zone)
}

// HandleDeleteZone deletes a DNS zone by ID.
// DELETE /dnszone/{zoneID}
func (h *Handler) HandleDeleteZone(w http.ResponseWriter, r *http.Request) {
	zoneID, ok := parseID(w, r, "zone")
	if !ok {
		return
	}

	// Delete zone via bunny client
	if err := h.client.DeleteZone(r.Context(), zoneID); err != nil {
		handleBunnyError(w, r, err)
		return
	}

	// Log the request
	h.log(r.Context()).Info("delete zone", "zone_id", zoneID)

	// Return successful response (204 No Content)
	w.WriteHeader(http.StatusNoContent)
}

// HandleUpdateZone updates zone-level settings.
// POST /dnszone/{zoneID}
// Admin only — zone settings are sensitive operations.
func (h *Handler) HandleUpdateZone(w http.ResponseWriter, r *http.Request) {
	zoneID, ok := parseID(w, r, "zone")
	if !ok {
		return
	}

	var req bunny.UpdateZoneRequest
	if err := middleware.DecodeJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}

	zone, err := h.client.UpdateZone(r.Context(), zoneID, &req)
	if err != nil {
		handleBunnyError(w, r, err)
		return
	}

	h.log(r.Context()).Info("update zone", "zone_id", zoneID)
	writeJSON(w, r, http.StatusOK, zone)
}

// HandleCheckAvailability checks if a domain name is available to be added as a DNS zone.
// POST /dnszone/checkavailability
// Admin only — zone-less operation for zone creation workflows.
func (h *Handler) HandleCheckAvailability(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"Name"`
	}
	if err := middleware.DecodeJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}

	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "missing domain name")
		return
	}

	result, err := h.client.CheckZoneAvailability(r.Context(), req.Name)
	if err != nil {
		handleBunnyError(w, r, err)
		return
	}

	h.log(r.Context()).Info("check zone availability", "name", req.Name, "available", result.Available)

	writeJSON(w, r, http.StatusOK, result)
}

// HandleImportRecords imports DNS records from BIND zone file format.
// POST /dnszone/{zoneID}/import
// Admin only — bulk import operation.
func (h *Handler) HandleImportRecords(w http.ResponseWriter, r *http.Request) {
	zoneID, ok := parseID(w, r, "zone")
	if !ok {
		return
	}

	// Read it first, so that bunny.net gets nothing of a body that is too large
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeBodyError(w, err)
		return
	}

	result, err := h.client.ImportRecords(r.Context(), zoneID, bytes.NewReader(body), r.Header.Get("Content-Type"))
	if err != nil {
		handleBunnyError(w, r, err)
		return
	}

	h.log(r.Context()).Info("import records", "zone_id", zoneID, "created", result.RecordsSuccessful, "failed", result.RecordsFailed, "skipped", result.RecordsSkipped)

	writeJSON(w, r, http.StatusOK, result)
}

// HandleExportRecords exports DNS records in BIND zone file format.
// GET /dnszone/{zoneID}/export
// Admin only — exports all records as raw text.
func (h *Handler) HandleExportRecords(w http.ResponseWriter, r *http.Request) {
	zoneID, ok := parseID(w, r, "zone")
	if !ok {
		return
	}

	result, err := h.client.ExportRecords(r.Context(), zoneID)
	if err != nil {
		handleBunnyError(w, r, err)
		return
	}

	h.log(r.Context()).Info("export records", "zone_id", zoneID)

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if header := attachmentHeader(result.ContentDisposition); header != "" {
		w.Header().Set("Content-Disposition", header)
	}
	w.WriteHeader(http.StatusOK)
	//nolint:errcheck,gosec // bunny.net's zone file is sent as plain text, not HTML
	w.Write(result.ZoneFile)
}

// attachmentHeader returns the Content-Disposition header to send for the one
// received from bunny.net: only the disposition and the file name that were
// checked here, so nothing else in the received header reaches the client. It
// returns "" if that is not an attachment with a plain file name.
func attachmentHeader(received string) string {
	disposition, params, err := mime.ParseMediaType(received)
	name := params["filename"]
	if err != nil || disposition != "attachment" || name == "" || name == "." || name == ".." ||
		strings.ContainsFunc(name, func(r rune) bool { return r == '/' || r == '\\' || unicode.IsControl(r) }) {
		return ""
	}
	return mime.FormatMediaType(disposition, map[string]string{"filename": name})
}

// HandleEnableDNSSEC enables DNSSEC for a DNS zone.
// POST /dnszone/{zoneID}/dnssec
// Admin only — sensitive zone-level configuration.
func (h *Handler) HandleEnableDNSSEC(w http.ResponseWriter, r *http.Request) {
	zoneID, ok := parseID(w, r, "zone")
	if !ok {
		return
	}

	result, err := h.client.EnableDNSSEC(r.Context(), zoneID)
	if err != nil {
		handleBunnyError(w, r, err)
		return
	}

	h.log(r.Context()).Info("enable DNSSEC", "zone_id", zoneID)

	writeJSON(w, r, http.StatusOK, result)
}

// HandleDisableDNSSEC disables DNSSEC for a DNS zone.
// DELETE /dnszone/{zoneID}/dnssec
// Admin only — sensitive zone-level configuration.
func (h *Handler) HandleDisableDNSSEC(w http.ResponseWriter, r *http.Request) {
	zoneID, ok := parseID(w, r, "zone")
	if !ok {
		return
	}

	result, err := h.client.DisableDNSSEC(r.Context(), zoneID)
	if err != nil {
		handleBunnyError(w, r, err)
		return
	}

	h.log(r.Context()).Info("disable DNSSEC", "zone_id", zoneID)

	writeJSON(w, r, http.StatusOK, result)
}

// HandleIssueCertificate triggers issuance of a wildcard SSL certificate.
// POST /dnszone/{zoneID}/certificate/issue
// Admin only — certificate issuance is security-sensitive.
func (h *Handler) HandleIssueCertificate(w http.ResponseWriter, r *http.Request) {
	zoneID, ok := parseID(w, r, "zone")
	if !ok {
		return
	}

	var req struct {
		Domain string `json:"Domain"`
	}
	if err := middleware.DecodeJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}

	if err := h.client.IssueCertificate(r.Context(), zoneID, req.Domain); err != nil {
		handleBunnyError(w, r, err)
		return
	}

	h.log(r.Context()).Info("issue certificate", "zone_id", zoneID, "domain", req.Domain)

	w.WriteHeader(http.StatusOK)
}

// HandleGetStatistics retrieves DNS query statistics for a zone.
// GET /dnszone/{zoneID}/statistics
// Admin only — statistics are outside the record-level permission model.
func (h *Handler) HandleGetStatistics(w http.ResponseWriter, r *http.Request) {
	zoneID, ok := parseID(w, r, "zone")
	if !ok {
		return
	}

	dateFrom := r.URL.Query().Get("dateFrom")
	dateTo := r.URL.Query().Get("dateTo")

	result, err := h.client.GetZoneStatistics(r.Context(), zoneID, dateFrom, dateTo)
	if err != nil {
		handleBunnyError(w, r, err)
		return
	}

	h.log(r.Context()).Info("get statistics", "zone_id", zoneID)

	writeJSON(w, r, http.StatusOK, result)
}

// HandleTriggerScan starts a DNS record scan of a zone or a domain.
// POST /dnszone/records/scan
// Admin only — operational/maintenance action.
func (h *Handler) HandleTriggerScan(w http.ResponseWriter, r *http.Request) {
	var req bunny.DNSScanRequest
	if err := middleware.DecodeJSON(r, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	if req.Domain != nil && *req.Domain == "" {
		req.Domain = nil // counts as left out
	}
	if (req.ZoneID == nil) == (req.Domain == nil) {
		writeError(w, http.StatusBadRequest, "either ZoneId or Domain must be given, but not both")
		return
	}

	result, err := h.client.TriggerDNSScan(r.Context(), &req)
	if err != nil {
		handleBunnyError(w, r, err)
		return
	}

	if req.ZoneID != nil {
		h.log(r.Context()).Info("trigger DNS scan", "zone_id", *req.ZoneID)
	} else {
		h.log(r.Context()).Info("trigger DNS scan", "domain", *req.Domain)
	}

	writeJSON(w, r, http.StatusOK, result)
}

// HandleGetScanResult retrieves the latest DNS record scan result.
// GET /dnszone/{zoneID}/records/scan
// Admin only — operational/maintenance action.
func (h *Handler) HandleGetScanResult(w http.ResponseWriter, r *http.Request) {
	zoneID, ok := parseID(w, r, "zone")
	if !ok {
		return
	}

	result, err := h.client.GetDNSScanResult(r.Context(), zoneID)
	if err != nil {
		handleBunnyError(w, r, err)
		return
	}

	h.log(r.Context()).Info("get DNS scan result", "zone_id", zoneID)

	writeJSON(w, r, http.StatusOK, result)
}

// Paging limits of bunny.net's GET /dnszone/{zoneId}/records.
const (
	recordsDefaultPerPage = 1000
	recordsMinPerPage     = 5
	recordsMaxPerPage     = 1000
)

// HandleListRecords implements bunny.net's GET /dnszone/{zoneId}/records:
// a paginated list (CurrentPage, TotalItems, HasMoreItems, Items) with the
// optional query parameters page, perPage, type and search.
//
// Scoped tokens only see the records they may access. Filtering one
// bunny.net page would give short pages and a TotalItems that counts hidden
// records, so the proxy reads every matching record from bunny.net, filters
// them, and pages the result itself: TotalItems and HasMoreItems describe
// only what the token may see. It keeps only the records of the requested page.
//
// For a scoped token the proxy applies type and search itself, see
// scopedListOptions.
//
// There is no limit on the number of bunny.net pages: a part of the list would
// look like all of it. The deadline of the request ends a list that is too
// long, or a HasMoreItems that stays true, with an error.
func (h *Handler) HandleListRecords(w http.ResponseWriter, r *http.Request) {
	// Not parseID: here an empty ID has always been "invalid", not "missing".
	zoneID, err := strconv.ParseInt(chi.URLParam(r, "zoneID"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid zone ID")
		return
	}

	q := r.URL.Query()
	page, perPage := 1, recordsDefaultPerPage
	if v := q.Get("page"); v != "" {
		if page, err = strconv.Atoi(v); err != nil || page < 1 {
			writeError(w, http.StatusBadRequest, "invalid page parameter: must be a number of at least 1")
			return
		}
	}
	if v := q.Get("perPage"); v != "" {
		if perPage, err = strconv.Atoi(v); err != nil || perPage < recordsMinPerPage || perPage > recordsMaxPerPage {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid perPage parameter: must be between %d and %d", recordsMinPerPage, recordsMaxPerPage))
			return
		}
	}
	wanted := bunny.ListRecordsOptions{PerPage: recordsMaxPerPage, Search: q.Get("search")}
	if v := q.Get("type"); v != "" {
		t, err := strconv.Atoi(v)
		if err != nil || auth.MapRecordTypeToString(t) == "" {
			writeError(w, http.StatusBadRequest, "invalid type parameter: must be a bunny.net record type (0-15)")
			return
		}
		wanted.Type = &t
	}
	keyInfo := auth.GetKeyInfo(r.Context())
	upstream, list := wanted, h.client.ListRecords
	if keyInfo != nil {
		if wanted.Search != "" && strings.TrimSpace(wanted.Search) == "" { // like bunny.net
			writeError(w, http.StatusBadRequest, "invalid search parameter: must not be blank")
			return
		}
		upstream = scopedListOptions(wanted, keyInfo, zoneID)
		if wanted.Search != "" {
			list = h.searchZone
		}
	}

	// Read every matching record from bunny.net, count the visible ones, and
	// keep those of the requested page.
	items := []bunny.Record{} // always a list in the answer, never null
	total := 0
	for upstream.Page = 1; ; upstream.Page++ {
		resp, err := list(r.Context(), zoneID, &upstream)
		if err == nil && resp.HasMoreItems && len(resp.Items) == 0 {
			err = &bunny.APIError{StatusCode: http.StatusOK, ErrorKey: "incomplete_list",
				Message: fmt.Sprintf("page %d has no records, but says that there are more", upstream.Page)}
		}
		if err != nil {
			handleBunnyError(w, r, err)
			return
		}
		for _, record := range filterRecordsByPermission(resp.Items, keyInfo, zoneID) {
			if wanted.Type != nil && record.Type != *wanted.Type {
				continue
			}
			if total/perPage == page-1 { // page*perPage could overflow
				items = append(items, record)
			}
			total++
		}
		if !resp.HasMoreItems {
			break
		}
	}

	h.log(r.Context()).Info("list records", "zone_id", zoneID, "visible", total, "page", page)
	writeJSON(w, r, http.StatusOK, bunny.ListRecordsResponse{
		CurrentPage:  page,
		TotalItems:   total,
		HasMoreItems: (total-1)/perPage >= page, // the last record is on a later page
		Items:        items,
	})
}

// scopedListOptions returns what to ask bunny.net for a scoped token that wants
// a list of records. How long the answer takes depends on the number of records
// in it, also of those that the token may not see. With a type that it may not
// use, the token could find out how many of them there are. So a type is sent
// only if the token may see all records of it: not if its permission is limited
// to names. A token with only one type always gets the same list, whatever it
// asks for. For a search text, see searchZone.
func scopedListOptions(wanted bunny.ListRecordsOptions, keyInfo *auth.KeyInfo, zoneID int64) bunny.ListRecordsOptions {
	permitted := auth.PermittedRecordTypes(keyInfo, zoneID)
	switch {
	case len(permitted) == 1:
		wanted.Type = &permitted[0]
	case auth.LimitsRecordNames(keyInfo, zoneID), wanted.Type != nil && !slices.Contains(permitted, *wanted.Type):
		wanted.Type = nil
	}
	return wanted
}

// searchZone is ListRecords for a scoped token with a search text. By trying
// texts and measuring how long bunny.net's search takes, the token could find
// out the names and values of hidden records. So bunny.net gets no search text:
// the proxy reads the whole zone, always in the same way, and searches itself,
// only in the records that the token may see. The answer has all of those that
// match, whatever their type.
func (h *Handler) searchZone(ctx context.Context, zoneID int64, opts *bunny.ListRecordsOptions) (*bunny.ListRecordsResponse, error) {
	zone, err := h.getZone(ctx, zoneID)
	if err != nil {
		return nil, err
	}
	resp := &bunny.ListRecordsResponse{}
	search := strings.ToLower(opts.Search)
	for _, record := range filterRecordsByPermission(zone.Records, auth.GetKeyInfo(ctx), zoneID) {
		if foundBy(search, record, zone.Domain) {
			resp.Items = append(resp.Items, record)
		}
	}
	return resp, nil
}

// foundBy reports whether bunny.net finds the record with this text, which must
// be in lower case: the text is part of its full name (with the domain of the
// zone) or of its value, in upper or lower case. This is measured, not
// documented, see TestE2E_ListRecords_Search.
func foundBy(search string, record bunny.Record, domain string) bool {
	host := domain
	if name := text(record.Name); name != "" {
		host = name + "." + domain
	}
	return strings.Contains(strings.ToLower(host), search) ||
		strings.Contains(strings.ToLower(text(record.Value)), search)
}

// logRecordChange logs which token changed a record, without its value. An
// admin can change a record without naming its type; the line then has none.
func (h *Handler) logRecordChange(r *http.Request, level slog.Level, msg string, zoneID, recordID int64, recordType string, attrs ...any) {
	attrs = append(attrs, "zone_id", zoneID)
	if recordID != 0 {
		attrs = append(attrs, "record_id", recordID)
	}
	if recordType != "" {
		attrs = append(attrs, "record_type", recordType)
	}
	h.log(r.Context()).Log(r.Context(), level, msg, attrs...)
}

// recordTypeName returns the name of a record type for the log, or its number
// if the proxy does not know it.
func recordTypeName(recordType int) string {
	return cmp.Or(auth.MapRecordTypeToString(recordType), strconv.Itoa(recordType))
}

// typeOf returns the name of the type of the record that
// authorizeExistingRecord found, or "" if it is not known.
func typeOf(existing *bunny.Record) string {
	if existing == nil {
		return ""
	}
	return auth.MapRecordTypeToString(existing.Type)
}

// updatedName returns the log attribute with the name of an updated record.
// bunny.net never changes the name in an update, so it is the name of the
// record that authorizeExistingRecord found. For an admin, the proxy only knows
// the name in the request. If there is none, there is no attribute: an empty
// name would be the zone itself.
func updatedName(existing *bunny.Record, requested *string) []any {
	if existing != nil {
		requested = new(text(existing.Name))
	}
	if requested == nil {
		return nil
	}
	return []any{"name", *requested}
}

// text returns the text of an optional field, or "".
func text(field *string) string {
	if field == nil {
		return ""
	}
	return *field
}

// HandleAddRecord creates a new DNS record in the specified zone.
func (h *Handler) HandleAddRecord(w http.ResponseWriter, r *http.Request) {
	zoneID, ok := parseID(w, r, "zone")
	if !ok {
		return
	}

	// Decode request body
	req := readRecordRequest(w, r)
	if req == nil {
		return
	}

	// The middleware checked that these fields change nothing.
	keyInfo := auth.GetKeyInfo(r.Context())
	if keyInfo != nil {
		auth.RemoveAdminOnlyFields(req)
	}
	if auth.LimitsRecordNames(keyInfo, zoneID) {
		zone := h.zoneBeforeChange(w, r, zoneID)
		if zone == nil || !h.authorizeNewName(w, r, auth.ActionAddRecord, zoneID, req.Name, zone) {
			return
		}
	}

	// Call client to add record
	ctx, sent := countSent(r.Context())
	record, err := h.client.AddRecord(ctx, zoneID, req)
	if err == nil {
		record, err = answerRecord(r, zoneID, record, http.StatusCreated)
	}
	if err != nil {
		var recordType string
		if req.Type != nil {
			recordType = recordTypeName(*req.Type)
		}
		h.recordChangeFailed(w, r, err, sent, auth.ActionAddRecord, zoneID, 0, recordType, "name", text(req.Name))
		return
	}

	// Log the request
	h.logRecordChange(r, slog.LevelInfo, "add record", zoneID, record.ID, recordTypeName(record.Type), "name", text(req.Name))

	// Return 201 Created with the record
	writeJSON(w, r, http.StatusCreated, record)
}

// HandleUpdateRecord updates an existing DNS record in the specified zone.
func (h *Handler) HandleUpdateRecord(w http.ResponseWriter, r *http.Request) {
	zoneID, ok := parseID(w, r, "zone")
	if !ok {
		return
	}

	recordID, ok := parseID(w, r, "record")
	if !ok {
		return
	}

	// Decode request body
	req := readRecordRequest(w, r)
	if req == nil {
		return
	}

	// The middleware checked the record type and name in the body, if there
	// are any; the record being changed must be a permitted one too, and keep
	// the values that only an admin may set.
	existing, ok := h.authorizeExistingRecord(w, r, zoneID, recordID, req)
	if !ok {
		return
	}

	// Call client to update record — validation is delegated to the backend
	// (bunny.net API has nuanced validation rules per record type)
	recordType := typeOf(existing) // an update does not change it, whatever the request says
	if existing == nil && req.Type != nil {
		recordType = recordTypeName(*req.Type)
	}
	name := updatedName(existing, req.Name)
	ctx, sent := countSent(r.Context())
	record, err := h.client.UpdateRecord(ctx, zoneID, recordID, req)
	if err == nil {
		record, err = answerRecord(r, zoneID, record, http.StatusOK)
	}
	if err != nil {
		h.recordChangeFailed(w, r, err, sent, auth.ActionUpdateRecord, zoneID, recordID, recordType, name...)
		return
	}

	// Log the request
	h.logRecordChange(r, slog.LevelInfo, "update record", zoneID, recordID, recordType, name...)

	// If record is nil (204 No Content from backend), return 204
	if record == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// Return 200 OK with the record
	writeJSON(w, r, http.StatusOK, record)
}

// HandleDeleteRecord removes a DNS record from the specified zone.
func (h *Handler) HandleDeleteRecord(w http.ResponseWriter, r *http.Request) {
	zoneID, ok := parseID(w, r, "zone")
	if !ok {
		return
	}

	recordID, ok := parseID(w, r, "record")
	if !ok {
		return
	}

	// A delete request names no record type or name: check the existing record's.
	existing, ok := h.authorizeExistingRecord(w, r, zoneID, recordID, nil)
	if !ok {
		return
	}
	recordType := typeOf(existing)

	// Call client to delete record
	ctx, sent := countSent(r.Context())
	if err := h.client.DeleteRecord(ctx, zoneID, recordID); err != nil {
		h.recordChangeFailed(w, r, err, sent, auth.ActionDeleteRecord, zoneID, recordID, recordType)
		return
	}

	// Log the request
	h.logRecordChange(r, slog.LevelInfo, "delete record", zoneID, recordID, recordType)

	// Return 204 No Content
	w.WriteHeader(http.StatusNoContent)
}
