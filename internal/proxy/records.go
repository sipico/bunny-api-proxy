package proxy

import (
	"cmp"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/bunny"
)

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
	upstream := wanted
	search, domain := "", "" // what the proxy searches for itself, in which zone
	if keyInfo != nil {
		if wanted.Search != "" && strings.TrimSpace(wanted.Search) == "" { // like bunny.net
			writeError(w, http.StatusBadRequest, "invalid search parameter: must not be blank")
			return
		}
		upstream = scopedListOptions(wanted, keyInfo, zoneID)
		if wanted.Search != "" {
			// The search needs the domain, which is not in the list. The order of
			// the records in the zone is another one than in the list.
			zone, err := h.getZone(r.Context(), zoneID)
			if err != nil {
				handleBunnyError(w, r, err)
				return
			}
			search, domain = strings.ToLower(wanted.Search), strings.ToLower(zone.Domain)
		}
	}

	// Read every matching record from bunny.net, count the visible ones, and
	// keep those of the requested page.
	items := []bunny.Record{} // always a list in the answer, never null
	total := 0
	for upstream.Page = 1; ; upstream.Page++ {
		resp, err := h.client.ListRecords(r.Context(), zoneID, &upstream)
		if err == nil && resp.HasMoreItems && len(resp.Items) == 0 {
			err = &bunny.APIError{StatusCode: http.StatusOK, ErrorKey: "incomplete_list",
				Message: fmt.Sprintf("page %d has no records, but says that there are more", upstream.Page)}
		}
		if err != nil {
			handleBunnyError(w, r, err)
			return
		}
		// Search only in what the token may see: the time must not depend on
		// how many hidden records match.
		for _, record := range filterRecordsByPermission(resp.Items, keyInfo, zoneID) {
			if wanted.Type != nil && record.Type != *wanted.Type || search != "" && !foundBy(search, record, domain) {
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

// foundBy reports whether bunny.net finds the record with this text: it is
// part of its full name (with the domain of the zone) or of its value, in upper
// or lower case. The text and the domain must be in lower case here. This is
// measured, not documented, see TestE2E_ListRecords_Search.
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
