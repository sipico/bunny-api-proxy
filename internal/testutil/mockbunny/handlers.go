package mockbunny

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// pageBounds returns the slice bounds of a page (from 1) in a list of total
// items. A page past the end is empty. It compares before it multiplies,
// because (page-1)*perPage overflows for very large page numbers.
func pageBounds(page, perPage, total int) (from, to int) {
	if page-1 > total/perPage {
		return total, total
	}
	from = min((page-1)*perPage, total)
	return from, min(from+perPage, total)
}

// handleListZones handles GET /dnszone requests.
// It returns a paginated list of zones with optional search filtering.
func (s *Server) handleListZones(w http.ResponseWriter, r *http.Request) {
	// Parse query parameters
	page := 1
	perPage := 1000
	search := strings.ToLower(r.URL.Query().Get("search"))

	if p := r.URL.Query().Get("page"); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil && parsed > 0 {
			page = parsed
		}
	}

	if pp := r.URL.Query().Get("perPage"); pp != "" {
		if parsed, err := strconv.Atoi(pp); err == nil && parsed >= 5 && parsed <= 1000 {
			perPage = parsed
		}
	}

	s.state.mu.RLock()
	defer s.state.mu.RUnlock()

	// Collect and filter zones
	var zones []*Zone
	for _, zone := range s.state.zones {
		if search == "" || strings.Contains(strings.ToLower(zone.Domain), search) {
			zones = append(zones, zone)
		}
	}

	// Sort by ID for consistent ordering
	sort.Slice(zones, func(i, j int) bool {
		return zones[i].ID < zones[j].ID
	})

	// Paginate
	total := len(zones)
	start, end := pageBounds(page, perPage, total)
	paginatedZones := zones[start:end]

	// Convert zones to short time format for GET response
	shortZones := make([]ZoneShortTime, len(paginatedZones))
	for i, zone := range paginatedZones {
		shortZones[i] = *zone.ZoneShortTime()
	}

	resp := ListZonesResponse{
		Items:        shortZones,
		CurrentPage:  page,
		TotalItems:   total,
		HasMoreItems: end < total,
	}

	writeJSON(w, http.StatusOK, resp)
}

// handleGetZone handles GET /dnszone/{id} requests.
// It returns the zone JSON if found, or 404 if not found.
// Returns 400 for invalid (non-numeric) zone IDs.
// Timestamps are formatted without sub-second precision or Z suffix to match real API.
func (s *Server) handleGetZone(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid zone ID", http.StatusBadRequest)
		return
	}

	// Hold lock for entire operation to avoid TOCTOU race
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()

	zone, ok := s.state.zones[id]
	if !ok {
		writeZoneNotFound(w)
		return
	}

	// Convert zone to short time format for GET response (while still holding lock)
	shortZone := zone.ZoneShortTime()
	writeJSON(w, http.StatusOK, shortZone)
}

// acceptedRecordType reports whether the real API accepts a record of this
// type when it is added. The API probe showed that it rejects types outside
// 0-15 and also Flatten (6), although the spec still lists 6, with 400
// validation_error, Field "Type", "Unknown record type".
func acceptedRecordType(t int) bool {
	return t >= 0 && t <= 15 && t != 6
}

// handleListPullZones handles GET /pullzone. mockbunny has no pull zones, so
// the list is always empty; with perPage the real API returns a plain array.
func (s *Server) handleListPullZones(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, []struct{}{})
}

// handleListRecords handles GET /dnszone/{zoneId}/records like bunny.net:
// a paginated list (CurrentPage, TotalItems, HasMoreItems, Items) with the
// optional query parameters page (>= 1, default 1), perPage (5-1000,
// default 1000), type (record type 0-15) and search (part of the full name,
// with the domain, or of the value; case-insensitive). Measured with the real
// API by the API probe, and the search by TestE2E_ListRecords_Search.
func (s *Server) handleListRecords(w http.ResponseWriter, r *http.Request) {
	zoneID, err := strconv.ParseInt(chi.URLParam(r, "zoneId"), 10, 64)
	if err != nil {
		http.Error(w, "invalid zone ID", http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	page, perPage := 1, 1000
	if v := q.Get("page"); v != "" {
		if page, err = strconv.Atoi(v); err != nil || page < 1 {
			s.writeError(w, http.StatusBadRequest, "validation_error", "page", "The page must be at least 1")
			return
		}
	}
	if v := q.Get("perPage"); v != "" {
		if perPage, err = strconv.Atoi(v); err != nil || perPage < 5 || perPage > 1000 {
			s.writeError(w, http.StatusBadRequest, "validation_error", "perPage", "The perPage must be between 5 and 1000")
			return
		}
	}
	typeFilter := -1
	if v := q.Get("type"); v != "" {
		if typeFilter, err = strconv.Atoi(v); err != nil || typeFilter < 0 || typeFilter > 15 {
			s.writeError(w, http.StatusBadRequest, "validation_error", "type", "Unknown record type")
			return
		}
	}
	search := strings.ToLower(q.Get("search"))
	if search != "" && strings.TrimSpace(search) == "" {
		// The Message is measured, without a \r at the end. The other two fields
		// are not known.
		writeJSON(w, http.StatusBadRequest, ErrorResponse{ErrorKey: "validation_error", Field: "search", Message: "Model validation failed"})
		return
	}

	s.state.mu.RLock()
	defer s.state.mu.RUnlock()
	zone, ok := s.state.zones[zoneID]
	if !ok {
		writeZoneNotFound(w)
		return
	}
	matching := make([]Record, 0, len(zone.Records))
	for _, rec := range zone.Records {
		if typeFilter >= 0 && rec.Type != typeFilter {
			continue
		}
		host := strings.TrimPrefix(rec.Name+"."+zone.Domain, ".")
		if !strings.Contains(strings.ToLower(host), search) && !strings.Contains(strings.ToLower(rec.Value), search) {
			continue
		}
		matching = append(matching, rec)
	}
	from, to := pageBounds(page, perPage, len(matching))
	writeJSON(w, http.StatusOK, struct {
		Items        []Record `json:"Items"`
		CurrentPage  int      `json:"CurrentPage"`
		TotalItems   int      `json:"TotalItems"`
		HasMoreItems bool     `json:"HasMoreItems"`
	}{Items: matching[from:to], CurrentPage: page, TotalItems: len(matching), HasMoreItems: to < len(matching)})
}

// handleDeleteRecord handles DELETE /dnszone/{zoneId}/records/{id}
// Returns 204 No Content on success, 404 if zone or record not found, 400 for invalid IDs.
func (s *Server) handleDeleteRecord(w http.ResponseWriter, r *http.Request) {
	// Parse zone ID from URL
	zoneIDStr := chi.URLParam(r, "zoneId")
	zoneID, err := strconv.ParseInt(zoneIDStr, 10, 64)
	if err != nil {
		http.Error(w, fmt.Sprintf("invalid zone ID: %v", err), http.StatusBadRequest)
		return
	}

	// Parse record ID from URL
	recordIDStr := chi.URLParam(r, "id")
	recordID, err := strconv.ParseInt(recordIDStr, 10, 64)
	if err != nil {
		http.Error(w, fmt.Sprintf("invalid record ID: %v", err), http.StatusBadRequest)
		return
	}

	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	// Check if zone exists
	zone, ok := s.state.zones[zoneID]
	if !ok {
		writeZoneNotFound(w)
		return
	}

	// Find and remove record
	found := false
	for i, record := range zone.Records {
		if record.ID == recordID {
			zone.Records = append(zone.Records[:i], zone.Records[i+1:]...)
			found = true
			break
		}
	}

	if !found {
		writeRecordNotFound(w)
		return
	}

	// Update zone's DateModified
	zone.DateModified = MockBunnyTime{Time: time.Now().UTC()}

	// Return 204 No Content on success
	w.WriteHeader(http.StatusNoContent)
}

// AddRecordRequest is the body for adding or updating a record
// (AddDnsRecordModel and UpdateDnsRecordModel in bunny.net's spec). nil means
// that the client left the field out or sent null.
type AddRecordRequest struct {
	Type                  *int              `json:"Type"` // 0 = A, 1 = AAAA, 2 = CNAME, 3 = TXT, 4 = MX, 5 = Redirect, 6 = Flatten, 7 = PullZone, 8 = SRV, 9 = CAA, 10 = PTR, 11 = Script, 12 = NS, 13 = SVCB, 14 = HTTPS, 15 = TLSA
	TTL                   *int32            `json:"Ttl"`
	Value                 *string           `json:"Value"`
	Name                  *string           `json:"Name"`
	Weight                *int32            `json:"Weight"`
	Priority              *int32            `json:"Priority"`
	Flags                 *int              `json:"Flags"`
	Tag                   *string           `json:"Tag"`
	Port                  *int32            `json:"Port"`
	PullZoneID            *int64            `json:"PullZoneId"`
	ScriptID              *int64            `json:"ScriptId"`
	Accelerated           *bool             `json:"Accelerated"`
	MonitorType           *int              `json:"MonitorType"`
	GeolocationLatitude   *float64          `json:"GeolocationLatitude"`
	GeolocationLongitude  *float64          `json:"GeolocationLongitude"`
	LatencyZone           *string           `json:"LatencyZone"`
	SmartRoutingType      *int              `json:"SmartRoutingType"`
	Disabled              *bool             `json:"Disabled"`
	EnviromentalVariables *[]RecordVariable `json:"EnviromentalVariables"`
	Comment               *string           `json:"Comment"`
	AutoSslIssuance       *bool             `json:"AutoSslIssuance"`
}

// applyTo sets the fields of a record that are in the request. Not here:
//   - Type and Name, which the real API does not change in an update. It answers
//     204 for another name, also for an invalid one (CI run 51922731871)
//   - PullZoneId and ScriptId: a record in an answer has no such fields. What
//     the real API does with them is not measured.
//
// An update without a Comment erases it, and one without Value, Ttl,
// Weight, Priority, Flags, Tag, Port, Disabled or the routing fields keeps
// them (measured, CI runs 51874372360 and 51879940128), and so does one without
// AutoSslIssuance (CI run 51918530983, TXT record). Assumed, not measured:
// the rest is kept too, and null is the same as not in the request.
// cmd/apiprobe has steps to find out.
func (req *AddRecordRequest) applyTo(rec *Record) {
	set(&rec.TTL, req.TTL)
	set(&rec.Value, req.Value)
	set(&rec.Weight, req.Weight)
	set(&rec.Priority, req.Priority)
	set(&rec.Flags, req.Flags)
	set(&rec.Tag, req.Tag)
	set(&rec.Port, req.Port)
	set(&rec.Accelerated, req.Accelerated)
	set(&rec.MonitorType, req.MonitorType)
	set(&rec.GeolocationLatitude, req.GeolocationLatitude)
	set(&rec.GeolocationLongitude, req.GeolocationLongitude)
	if req.LatencyZone != nil {
		rec.LatencyZone = req.LatencyZone
	}
	set(&rec.SmartRoutingType, req.SmartRoutingType)
	rec.setGeolocationInfo()
	set(&rec.Disabled, req.Disabled)
	set(&rec.EnviromentalVariables, req.EnviromentalVariables)
	rec.Comment = req.Comment
	set(&rec.AutoSslIssuance, req.AutoSslIssuance)
}

// set copies value to field, unless it is nil.
func set[T any](field, value *T) {
	if value != nil {
		*field = *value
	}
}

// orZero returns the value, or the zero value for nil.
func orZero[T any](value *T) T {
	var v T
	set(&v, value)
	return v
}

// handleUpdateRecord handles POST /dnszone/{zoneId}/records/{id} to update an existing DNS record.
func (s *Server) handleUpdateRecord(w http.ResponseWriter, r *http.Request) {
	// Parse zone ID from URL
	zoneIDStr := chi.URLParam(r, "zoneId")
	zoneID, err := strconv.ParseInt(zoneIDStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid zone ID", http.StatusBadRequest)
		return
	}

	// Parse record ID from URL
	recordIDStr := chi.URLParam(r, "id")
	recordID, err := strconv.ParseInt(recordIDStr, 10, 64)
	if err != nil {
		http.Error(w, fmt.Sprintf("invalid record ID: %v", err), http.StatusBadRequest)
		return
	}

	var req AddRecordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	// Note: the real bunny.net API does NOT validate required fields on update.
	// It accepts an empty or invalid Name and an empty Value and returns 204.
	// We match this lenient behavior in the mock.

	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	zone, ok := s.state.zones[zoneID]
	if !ok {
		writeZoneNotFound(w)
		return
	}

	// Find record by ID
	found := false
	for i, record := range zone.Records {
		if record.ID == recordID {
			req.applyTo(&zone.Records[i])
			zone.spreadTTL(zone.Records[i])

			// Update zone's DateModified
			zone.DateModified = MockBunnyTime{Time: time.Now().UTC()}

			// Return 204 No Content on success (matching real bunny.net API behavior)
			w.WriteHeader(http.StatusNoContent)
			found = true
			break
		}
	}

	if !found {
		writeRecordNotFound(w)
		return
	}
}

// handleAddRecord handles PUT /dnszone/{zoneId}/records to add a new DNS record.
func (s *Server) handleAddRecord(w http.ResponseWriter, r *http.Request) {
	zoneIDStr := chi.URLParam(r, "zoneId")
	zoneID, err := strconv.ParseInt(zoneIDStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid zone ID", http.StatusBadRequest)
		return
	}

	var req AddRecordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	// Validate required fields. Assumed: no Type is an unknown type, and a
	// record for a pull zone or a script needs no Value.
	typ := orZero(req.Type)
	if req.Type == nil || !acceptedRecordType(typ) {
		s.writeError(w, http.StatusBadRequest, "validation_error", "Type", "Unknown record type")
		return
	}
	if orZero(req.Value) == "" && req.PullZoneID == nil && req.ScriptID == nil {
		// Measured for TXT only. What bunny.net says for the other types is not
		// known, so the text for them is made up.
		message := "Value is required"
		if typ == 3 {
			message = "A TXT value can be a maximum of 4000 characters."
		}
		s.writeError(w, http.StatusBadRequest, "validation_error", "Value", message)
		return
	}
	// The real bunny.net API allows empty Name for MX (4) and CAA (9) records
	if orZero(req.Name) == "" && typ != 4 && typ != 9 {
		s.writeError(w, http.StatusBadRequest, "validation_error", "Name", "Name is required")
		return
	}

	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	zone, ok := s.state.zones[zoneID]
	if !ok {
		writeZoneNotFound(w)
		return
	}

	// Create record with defaults using shared helper
	name, ok := recordName(orZero(req.Name), zone.Domain)
	if !ok {
		// Measured in CI runs 51922731871 and 51928068420.
		s.writeError(w, http.StatusBadRequest, "validation_error", "Name", "The domain name is not valid")
		return
	}
	if zone.cnameConflict(typ, name) {
		s.writeError(w, http.StatusBadRequest, "validation_error", "Value", "The record with the same name already exists.")
		return
	}
	record := s.newRecord(addRecordRequestInput{Type: typ, Name: name})
	req.applyTo(&record)
	record.useSharedTTL(zone.Records)
	s.state.nextRecordID++

	zone.insertRecords(record)
	zone.DateModified = MockBunnyTime{Time: time.Now().UTC()}

	writeJSON(w, http.StatusCreated, record)
}

// handleCreateZone handles POST /dnszone to create a new DNS zone.
// Returns 201 Created on success, 400 for invalid domain, 409 if zone already exists.
func (s *Server) handleCreateZone(w http.ResponseWriter, r *http.Request) {
	// Parse request body
	var req struct {
		Domain string `json:"Domain"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	// Validate domain
	if req.Domain == "" {
		s.writeError(w, http.StatusBadRequest, "validation_error", "Domain", "Domain is required")
		return
	}

	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	// Check if domain already exists
	for _, zone := range s.state.zones {
		if zone.Domain == req.Domain {
			// Like the real API (observed 2026-11-05): 400, and unlike
			// most errors no trailing \r in Message, so not writeError.
			writeJSON(w, http.StatusBadRequest, ErrorResponse{
				ErrorKey: "dnszone.name_taken",
				Field:    "Name",
				Message:  "The DNS zone domain is already taken.",
			})
			return
		}
	}

	// Create new zone
	id := s.state.nextZoneID
	s.state.nextZoneID++

	now := MockBunnyTime{Time: time.Now().UTC()}
	zone := &Zone{
		ID:                       id,
		Domain:                   req.Domain,
		Records:                  []Record{},
		DateCreated:              now,
		DateModified:             now,
		NameserversDetected:      true,
		CustomNameserversEnabled: false,
		Nameserver1:              "kiki.bunny.net",
		Nameserver2:              "coco.bunny.net",
		NameserversNextCheck:     MockBunnyTime{Time: time.Now().Add(5 * time.Minute)},
		SoaEmail:                 "hostmaster@bunny.net",
		LoggingEnabled:           false,
		LoggingIPAnonymization:   true,
		LogAnonymizationType:     0, // 0 = OneDigit (default)
		DnsSecEnabled:            false,
		CertificateKeyType:       0, // 0 = Ecdsa (default)
	}

	s.state.zones[id] = zone

	// Return 201 Created with zone JSON
	writeJSON(w, http.StatusCreated, zone)
}

// handleDeleteZone handles DELETE /dnszone/{id} to delete a DNS zone.
// Returns 204 No Content on success, 404 if zone not found, 400 for invalid zone ID.
func (s *Server) handleDeleteZone(w http.ResponseWriter, r *http.Request) {
	// Parse zone ID from URL
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid zone ID", http.StatusBadRequest)
		return
	}

	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	// Check if zone exists
	_, ok := s.state.zones[id]
	if !ok {
		writeZoneNotFound(w)
		return
	}

	// Delete zone
	delete(s.state.zones, id)
	delete(s.state.scans, id)

	// Return 204 No Content on success
	w.WriteHeader(http.StatusNoContent)
}

// handleUpdateZone handles POST /dnszone/{id} to update zone-level settings.
// Returns 200 OK with updated zone, 404 if zone not found, 400 for invalid zone ID.
func (s *Server) handleUpdateZone(w http.ResponseWriter, r *http.Request) {
	// Parse zone ID from URL
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid zone ID", http.StatusBadRequest)
		return
	}

	// Parse request body
	var req struct {
		CustomNameserversEnabled      *bool   `json:"CustomNameserversEnabled,omitempty"`
		Nameserver1                   *string `json:"Nameserver1,omitempty"`
		Nameserver2                   *string `json:"Nameserver2,omitempty"`
		SoaEmail                      *string `json:"SoaEmail,omitempty"`
		LoggingEnabled                *bool   `json:"LoggingEnabled,omitempty"`
		LogAnonymizationType          *int    `json:"LogAnonymizationType,omitempty"`
		CertificateKeyType            *int    `json:"CertificateKeyType,omitempty"`
		LoggingIPAnonymizationEnabled *bool   `json:"LoggingIPAnonymizationEnabled,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	// Find zone
	zone, ok := s.state.zones[id]
	if !ok {
		writeZoneNotFound(w)
		return
	}

	// Apply updates to non-nil fields
	if req.CustomNameserversEnabled != nil {
		zone.CustomNameserversEnabled = *req.CustomNameserversEnabled
	}
	if req.Nameserver1 != nil {
		zone.Nameserver1 = *req.Nameserver1
	}
	if req.Nameserver2 != nil {
		zone.Nameserver2 = *req.Nameserver2
	}
	if req.SoaEmail != nil {
		zone.SoaEmail = *req.SoaEmail
	}
	if req.LoggingEnabled != nil {
		zone.LoggingEnabled = *req.LoggingEnabled
	}
	if req.LogAnonymizationType != nil {
		zone.LogAnonymizationType = *req.LogAnonymizationType
	}
	if req.CertificateKeyType != nil {
		zone.CertificateKeyType = *req.CertificateKeyType
	}
	if req.LoggingIPAnonymizationEnabled != nil {
		zone.LoggingIPAnonymization = *req.LoggingIPAnonymizationEnabled
	}

	// Update modification time
	zone.DateModified = MockBunnyTime{Time: time.Now().UTC()}

	// Return updated zone, with its records in the order of GET /dnszone/{id}
	// (CI run 52025658313).
	updated := *zone
	updated.Records = zone.recordsInZone()
	writeJSON(w, http.StatusOK, updated)
}

// wellKnownUnavailableDomains contains domains that the real bunny.net API reports
// as unavailable because they are already registered globally. The mock mirrors
// this behavior so tests produce the same results against both mock and real API.
var wellKnownUnavailableDomains = map[string]bool{
	"amazon.com":    true,
	"google.com":    true,
	"siemens.com":   true,
	"shell.com":     true,
	"nestle.com":    true,
	"sap.com":       true,
	"lvmh.com":      true,
	"unilever.com":  true,
	"microsoft.com": true,
	"apple.com":     true,
}

// handleCheckAvailability handles POST /dnszone/checkavailability to check domain availability.
// Matches real bunny.net API behavior: checks both internal zone state AND well-known
// registered domains. The real API queries domain registries, so well-known domains
// like amazon.com always return Available: false regardless of account state.
func (s *Server) handleCheckAvailability(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"Name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	if req.Name == "" {
		s.writeError(w, http.StatusBadRequest, "validation_error", "Name", "Name is required")
		return
	}

	// Check well-known registered domains first (simulates registry check)
	if wellKnownUnavailableDomains[req.Name] {
		writeJSON(w, http.StatusOK, struct {
			Available bool `json:"Available"`
		}{Available: false})
		return
	}

	s.state.mu.RLock()
	defer s.state.mu.RUnlock()

	// Check if any zone already has this domain
	available := true
	for _, zone := range s.state.zones {
		if zone.Domain == req.Name {
			available = false
			break
		}
	}

	writeJSON(w, http.StatusOK, struct {
		Available bool `json:"Available"`
	}{Available: available})
}

// handleImportRecords handles POST /dnszone/{id}/import to import DNS records.
// The body is a zone file, see parseZoneFileLine.
func (s *Server) handleImportRecords(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid zone ID", http.StatusBadRequest)
		return
	}

	// Hold lock for entire operation to avoid TOCTOU race
	s.state.mu.RLock()
	zone, ok := s.state.zones[id]
	s.state.mu.RUnlock()

	if !ok {
		writeZoneNotFound(w)
		return
	}

	// Read body
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}

	// Parse BIND zone file format and create records
	created := 0
	failed := 0

	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	for line := range strings.SplitSeq(string(body), "\n") {
		line = strings.TrimSpace(line)
		// Skip empty lines and comments
		if line == "" || strings.HasPrefix(line, ";") {
			continue
		}

		input, ok := parseZoneFileLine(zone.Domain, line)
		if !ok {
			failed++
			continue
		}

		// Create record with auto-incrementing ID using shared helper
		record := s.newRecord(input)
		record.useSharedTTL(zone.Records)
		record.LatencyZone = new("DE") // measured, for imported records only
		s.state.nextRecordID++

		zone.insertRecords(record)
		created++
	}

	// Update zone modification time
	zone.DateModified = MockBunnyTime{Time: time.Now().UTC()}

	// The real API's field names (DnsZoneImportResultModel). Not measured: what
	// it counts as failed or as skipped. The mock counts an unreadable line as
	// failed and never skips one.
	writeJSON(w, http.StatusOK, struct {
		RecordsSuccessful int `json:"RecordsSuccessful"`
		RecordsFailed     int `json:"RecordsFailed"`
		RecordsSkipped    int `json:"RecordsSkipped"`
	}{
		RecordsSuccessful: created,
		RecordsFailed:     failed,
		RecordsSkipped:    0,
	})
}

// recordTypeStringToInt converts a DNS record type string to its integer value
// (bunny.net DnsRecordTypes: 5 = Redirect, 6 = Flatten; there is no SPF type).
// Returns -1 if the type is not recognized.
func recordTypeStringToInt(typeStr string) int {
	switch typeStr {
	case "A":
		return 0
	case "AAAA":
		return 1
	case "CNAME":
		return 2
	case "TXT":
		return 3
	case "MX":
		return 4
	case "REDIRECT":
		return 5
	case "FLATTEN":
		return 6
	case "PULLZONE":
		return 7
	case "SRV":
		return 8
	case "CAA":
		return 9
	case "PTR":
		return 10
	case "SCRIPT":
		return 11
	case "NS":
		return 12
	case "SVCB":
		return 13
	case "HTTPS":
		return 14
	case "TLSA":
		return 15
	default:
		return -1
	}
}

// handleExportRecords handles GET /dnszone/{id}/export to export DNS records.
func (s *Server) handleExportRecords(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid zone ID", http.StatusBadRequest)
		return
	}

	// Hold lock for entire operation to avoid TOCTOU race:
	// - Lock acquired
	// - Zone lookup performed
	// - Zone data (Records) accessed
	// - Lock released
	// This ensures no other goroutine can modify the zone between lookup and use.
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()

	zone, ok := s.state.zones[id]
	if !ok {
		writeZoneNotFound(w)
		return
	}

	filename := "zone_file_" + strings.ReplaceAll(zone.Domain, ".", "_") + ".bind"
	w.Header().Set("Content-Type", "text/plain") // exactly what the real API sends (API probe)
	w.Header().Set("Content-Disposition", "attachment; filename="+filename)
	w.Header().Set("X-Filename", filename)
	w.WriteHeader(http.StatusOK)
	//nolint:errcheck
	w.Write([]byte(exportRecords(zone)))
}

// handleEnableDNSSEC handles POST /dnszone/{id}/dnssec to enable DNSSEC.
func (s *Server) handleEnableDNSSEC(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid zone ID", http.StatusBadRequest)
		return
	}

	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	zone, ok := s.state.zones[id]
	if !ok {
		writeZoneNotFound(w)
		return
	}

	zone.DnsSecEnabled = true

	writeJSON(w, http.StatusOK, dnsSecDSRecord{
		Enabled:    true,
		DsRecord:   new(zone.Domain + ". 3600 IN DS 12345 13 2 AABBCCDD"),
		Digest:     new("AABBCCDD"),
		DigestType: new("SHA256 (2)"),
		Algorithm:  13,
		PublicKey:  new("mockpublickey123"),
		KeyTag:     12345,
		Flags:      257,
	})
}

// handleDisableDNSSEC handles DELETE /dnszone/{id}/dnssec to disable DNSSEC.
func (s *Server) handleDisableDNSSEC(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid zone ID", http.StatusBadRequest)
		return
	}

	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	zone, ok := s.state.zones[id]
	if !ok {
		writeZoneNotFound(w)
		return
	}

	zone.DnsSecEnabled = false

	writeJSON(w, http.StatusOK, dnsSecDSRecord{}) // the text fields are null, not empty
}

// handleIssueCertificate handles POST /dnszone/{id}/certificate/issue.
// Like the real API it refuses a zone whose domain is not delegated to
// bunny.net, which is every zone until SetDelegated says otherwise.
func (s *Server) handleIssueCertificate(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid zone ID", http.StatusBadRequest)
		return
	}

	// The requested domain is read but not used: the refusal names the zone's
	// own domain, and what bunny.net checks about the requested one is not known.
	var req struct {
		Domain string `json:"Domain"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	s.state.mu.RLock()
	defer s.state.mu.RUnlock()

	zone, ok := s.state.zones[id]
	if !ok {
		writeZoneNotFound(w)
		return
	}

	if !zone.delegated {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{
			ErrorKey: "dnszone.certificate_request_failed",
			Message:  "DNS Zone not pointing at Bunny Nameservers - " + zone.Domain,
		})
		return
	}

	// The spec describes no body for success, and it was never measured.
	w.WriteHeader(http.StatusOK)
}

// handleGetStatistics handles GET /dnszone/{id}/statistics. A zone has no
// queries, like a new zone at bunny.net, until SetStatistics gives it some.
// dateFrom and dateTo are ignored.
func (s *Server) handleGetStatistics(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid zone ID", http.StatusBadRequest)
		return
	}

	s.state.mu.RLock()
	defer s.state.mu.RUnlock()

	zone, ok := s.state.zones[id]
	if !ok {
		writeZoneNotFound(w)
		return
	}

	stats := zone.statistics
	// An empty chart is {}, not null.
	for _, chart := range []*map[string]int64{
		&stats.QueriesServedChart, &stats.NormalQueriesServedChart,
		&stats.SmartQueriesServedChart, &stats.QueriesByTypeChart,
	} {
		if *chart == nil {
			*chart = map[string]int64{}
		}
	}
	writeJSON(w, http.StatusOK, stats)
}

// handleTriggerScan handles POST /dnszone/records/scan, which starts a scan of
// a zone or of any domain, also one that is not in the account. It answers
// with a job that is still pending.
//
// The statuses for a refused request are from the spec; the error bodies are
// not measured. Assumed: the case of the domain does not matter.
func (s *Server) handleTriggerScan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ZoneID *int64 `json:"ZoneId"`
		Domain string `json:"Domain"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if (req.ZoneID == nil) == (req.Domain == "") {
		s.writeError(w, http.StatusBadRequest, "validation_error", "Domain", "Either ZoneId or Domain must be provided, but not both")
		return
	}

	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	var zoneID int64 // 0: the domain is not in the account
	if req.ZoneID != nil {
		if _, ok := s.state.zones[*req.ZoneID]; !ok {
			writeZoneNotFound(w)
			return
		}
		zoneID = *req.ZoneID
	} else {
		for id, zone := range s.state.zones {
			if strings.EqualFold(zone.Domain, req.Domain) {
				zoneID = id
				break
			}
		}
	}

	job := s.state.startScan(zoneID)
	writeJSON(w, http.StatusOK, struct {
		JobID  string `json:"JobId"`
		Status int    `json:"Status"`
	}{job.JobID, job.Status})
}

// handleGetScanResult handles GET /dnszone/{id}/records/scan, the latest scan
// of a zone. The first call after the trigger finds the scan running, the next
// one finds it finished.
func (s *Server) handleGetScanResult(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid zone ID", http.StatusBadRequest)
		return
	}

	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	zone, ok := s.state.zones[id]
	if !ok {
		writeZoneNotFound(w)
		return
	}

	job := s.state.scans[id]
	if job == nil {
		// The spec says 404 "No scan found". Not measured yet: cmd/apiprobe
		// has this call ("get record scan result before a scan"). The error
		// body is an assumption.
		s.writeError(w, http.StatusNotFound, "not_found", "Id", "No scan found")
		return
	}

	switch job.Status {
	case scanPending:
		job.Status = scanInProgress
	case scanInProgress:
		job.Status = scanCompleted
		job.CompletedAt = new(scanTime())
		job.Records = discoveredRecords(zone)
	}
	writeJSON(w, http.StatusOK, job)
}

// recordTypeName converts a record type integer to its DNS name.
func recordTypeName(t int) string {
	switch t {
	case 0:
		return "A"
	case 1:
		return "AAAA"
	case 2:
		return "CNAME"
	case 3:
		return "TXT"
	case 4:
		return "MX"
	case 5:
		return "REDIRECT"
	case 6:
		return "FLATTEN"
	case 7:
		return "PULLZONE"
	case 8:
		return "SRV"
	case 9:
		return "CAA"
	case 10:
		return "PTR"
	case 11:
		return "SCRIPT"
	case 12:
		return "NS"
	case 13:
		return "SVCB"
	case 14:
		return "HTTPS"
	case 15:
		return "TLSA"
	default:
		return "UNKNOWN"
	}
}

// writeJSON writes a JSON response with correct Content-Type and no trailing newline.
func writeJSON(w http.ResponseWriter, status int, v any) {
	//nolint:errcheck
	data, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	//nolint:errcheck
	w.Write(data)
}

// writeError writes an error response in the bunny.net API format.
func (s *Server) writeError(w http.ResponseWriter, status int, errorKey, field, message string) {
	writeJSON(w, status, ErrorResponse{
		ErrorKey: errorKey,
		Field:    field,
		Message:  message + "\r",
	})
}

// writeZoneNotFound writes bunny.net's answer for an unknown zone. Like its
// other "not found" errors, and unlike its validation errors, the Message has
// no trailing \r, so it does not use writeError.
func writeZoneNotFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, ErrorResponse{
		ErrorKey: "dnsZone.not_found",
		Field:    "DnsZone",
		Message:  "The requested Dns Zone was not found",
	})
}

// writeRecordNotFound writes bunny.net's answer for an unknown record in a zone
// that exists. Measured for a delete (API probe).
func writeRecordNotFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, ErrorResponse{
		ErrorKey: "dnszone.record.not_found",
		Field:    "RecordId",
		Message:  "The requested DNS zone record was not found",
	})
}
