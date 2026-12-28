package proxy

import (
	"bytes"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/middleware"
)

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
		writeBodyError(w, r, err)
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
		writeBodyError(w, r, err)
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
		writeBodyError(w, r, err)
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
