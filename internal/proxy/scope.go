package proxy

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/bunny"
)

// getZone reads a zone, and makes sure that the answer is that zone: a scoped
// token must never see, or be checked with, a zone that it was not granted, and
// an admin must not work on the wrong one.
//
// It keeps only the records for which keep returns true; nil keeps all. The other
// ones are never in memory together, which matters for large zones. few says that
// it keeps almost none, so that it does not wait for others with large zones.
func (h *Handler) getZone(ctx context.Context, id int64, keep func(*bunny.Record) bool, few bool) (*bunny.Zone, error) {
	zone, err := h.client.GetZoneKeeping(ctx, id, keep, few)
	if err == nil && (zone == nil || zone.ID != id) {
		return nil, &bunny.APIError{StatusCode: http.StatusOK, ErrorKey: "wrong_zone",
			Message: fmt.Sprintf("the answer for zone %d is not that zone", id)}
	}
	return zone, err
}

// zoneBeforeChange reads the zone that a scoped token wants to change, for the
// checks before the change. keep is that of getZone, and must keep almost none. If
// it cannot read the zone, it writes the response and returns nil: nothing was sent
// to bunny.net that changes anything.
func (h *Handler) zoneBeforeChange(w http.ResponseWriter, r *http.Request, zoneID int64, keep func(*bunny.Record) bool) *bunny.Zone {
	zone, err := h.getZone(r.Context(), zoneID, keep, true)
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
	zone := h.zoneBeforeChange(w, r, zoneID, func(rec *bunny.Record) bool { return rec.ID == recordID })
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
	keep := visible(keyInfo, zoneID)
	for _, record := range records {
		if keep(&record) {
			filtered = append(filtered, record)
		}
	}
	return filtered
}

// visible returns which records getZone keeps for a token: those that
// filterRecordsByPermission returns, in the same form. nil keeps all.
func visible(keyInfo *auth.KeyInfo, zoneID int64) func(*bunny.Record) bool {
	if keyInfo == nil {
		return nil
	}
	return func(record *bunny.Record) bool {
		if auth.RecordRefusal(keyInfo, zoneID, record) != "" {
			return false
		}
		*record = scopedRecord(*record)
		return true
	}
}

// noRecords is for getZone, if only the zone itself is needed.
func noRecords(*bunny.Record) bool { return false }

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

// scopedListOptions returns what to ask bunny.net for a scoped token that wants
// a list of records. How long the answer takes depends on the number of records
// in it, also of those that the token may not see. With a search text in it,
// the token could find out the names and values of hidden records by trying
// texts, and with a type that it may not use, how many of them there are. So
// the search text is never sent, and a type only if the token may see all
// records of it: not if its permission is limited to names. A token with only
// one type always gets the same list, whatever it asks for.
func scopedListOptions(wanted bunny.ListRecordsOptions, keyInfo *auth.KeyInfo, zoneID int64) bunny.ListRecordsOptions {
	permitted := auth.PermittedRecordTypes(keyInfo, zoneID)
	wanted.Search = ""
	switch {
	case len(permitted) == 1:
		wanted.Type = &permitted[0]
	case auth.LimitsRecordNames(keyInfo, zoneID), wanted.Type != nil && !slices.Contains(permitted, *wanted.Type):
		wanted.Type = nil
	}
	return wanted
}
