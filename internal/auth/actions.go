// Package auth provides API key validation and permission checking.
package auth

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
)

// routes are the endpoints of the DNS API, with the action that a permission
// must allow. The paths are those of the router (proxy.NewRouter), which
// chooses the handler. FuzzParseRequest checks that a request that reaches a
// handler never gets the action or the zone of another one here.
var routes = []route{
	newRoute(http.MethodGet, "/dnszone", ActionListZones),
	newRoute(http.MethodPost, "/dnszone", ActionCreateZone),
	newRoute(http.MethodPost, "/dnszone/checkavailability", ActionCheckAvailability),
	newRoute(http.MethodPost, "/dnszone/records/scan", ActionTriggerDNSScan),
	newRoute(http.MethodGet, "/dnszone/{zoneID}", ActionGetZone),
	newRoute(http.MethodPost, "/dnszone/{zoneID}", ActionUpdateZone),
	newRoute(http.MethodDelete, "/dnszone/{zoneID}", ActionDeleteZone),
	newRoute(http.MethodPost, "/dnszone/{zoneID}/import", ActionImportRecords),
	newRoute(http.MethodGet, "/dnszone/{zoneID}/export", ActionExportRecords),
	newRoute(http.MethodPost, "/dnszone/{zoneID}/dnssec", ActionEnableDNSSEC),
	newRoute(http.MethodDelete, "/dnszone/{zoneID}/dnssec", ActionDisableDNSSEC),
	newRoute(http.MethodPost, "/dnszone/{zoneID}/certificate/issue", ActionIssueCertificate),
	newRoute(http.MethodGet, "/dnszone/{zoneID}/statistics", ActionGetStatistics),
	newRoute(http.MethodGet, "/dnszone/{zoneID}/records/scan", ActionGetDNSScanResult),
	newRoute(http.MethodGet, "/dnszone/{zoneID}/records", ActionListRecords),
	// bunny.net adds records with PUT; POST is for clients of older proxy versions.
	newRoute(http.MethodPut, "/dnszone/{zoneID}/records", ActionAddRecord),
	newRoute(http.MethodPost, "/dnszone/{zoneID}/records", ActionAddRecord),
	newRoute(http.MethodPost, "/dnszone/{zoneID}/records/{recordID}", ActionUpdateRecord),
	newRoute(http.MethodDelete, "/dnszone/{zoneID}/records/{recordID}", ActionDeleteRecord),
}

// route is one method and path of the DNS API.
type route struct {
	method string
	path   *regexp.Regexp // its groups are the zone ID and the record ID, if any
	action Action
}

// newRoute makes a route from a path as the router has it. An ID is digits
// only, and the path may end with a slash.
func newRoute(method, path string, action Action) route {
	pattern := strings.NewReplacer("{zoneID}", `(\d+)`, "{recordID}", `(\d+)`).Replace(path)
	return route{method: method, path: regexp.MustCompile("^" + pattern + "/?$"), action: action}
}

// ParseRequest extracts action, zone ID, record type and record name from an
// HTTP request. The ID of a record is only checked, not returned: the handler
// looks that record up in the zone. The text of an error is the answer to the
// client: it may only say something about the client's own request.
func ParseRequest(r *http.Request) (*Request, error) {
	for _, route := range routes {
		if r.Method != route.method {
			continue
		}
		groups := route.path.FindStringSubmatch(r.URL.Path)
		if groups == nil {
			continue
		}
		req := &Request{Action: route.action}
		ids := groups[1:]
		if len(ids) > 0 {
			var err error
			if req.ZoneID, err = strconv.ParseInt(ids[0], 10, 64); err != nil {
				return nil, fmt.Errorf("invalid zone ID: %w", err)
			}
		}
		if len(ids) > 1 {
			if _, err := strconv.ParseInt(ids[1], 10, 64); err != nil {
				return nil, fmt.Errorf("invalid record ID: %w", err)
			}
		}
		if route.action == ActionAddRecord || route.action == ActionUpdateRecord {
			if err := req.readRecord(r); err != nil {
				return nil, err
			}
		}
		return req, nil
	}
	return nil, fmt.Errorf("unrecognized endpoint: %s %s", r.Method, r.URL.Path)
}

// bodyReadError means that the body of a request did not arrive completely. Its
// text is for the client, without the cause: that has the addresses of both ends
// of the connection, which are internal ones behind a reverse proxy.
type bodyReadError struct{ cause error }

func (e *bodyReadError) Error() string { return "failed to read request body" }
func (e *bodyReadError) Unwrap() error { return e.cause }

// readRecord takes the type, the name and the admin-only fields from the body
// of a request to add or update a record. The handler can read the body again.
func (req *Request) readRecord(r *http.Request) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return &bodyReadError{err}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))

	record, err := bunny.ParseRecordRequest(body)
	if err != nil {
		return fmt.Errorf("failed to parse request body: %w", err)
	}
	accepted := comparedByHandler
	if req.Action == ActionAddRecord {
		if record.Type == nil {
			// The spec does not say which type bunny.net would choose, so
			// there is nothing to check.
			return errors.New(`missing "Type"`)
		}
		accepted = sameAsNewRecord(record)
	}
	if record.Type != nil {
		req.RecordType = MapRecordTypeToString(*record.Type)
	}
	req.NoRecordType = record.Type == nil
	req.RecordName = record.Name
	req.AdminOnlyFields = adminOnlyRecordFields(record, accepted)
	return nil
}

// adminOnlyRecordFields returns the names of the fields in a request to add or
// update a record that only an admin may set, without those in accepted. They
// reach beyond the record, to other resources of the bunny.net account, and a
// permission is only about records.
//
//   - PullZoneId, ScriptId, EnviromentalVariables: a pull zone or an edge
//     script of the account, and the settings the script gets
//   - Accelerated: bunny.net makes a pull zone
//   - AutoSslIssuance: certificates, which are for admins everywhere in the proxy
//   - MonitorType: bunny.net starts to send requests to the address
//
// A client may send them with the value that the record has anyway: bunny.net's
// Terraform provider always sends Accelerated and MonitorType, and its CLI sends
// the whole record back. Only the names of the refused fields are returned,
// never the value of the record.
//
// The list is of the fields that are allowed, so that a new field in the spec
// is for admins until someone decides otherwise.
func adminOnlyRecordFields(req *bunny.AddRecordRequest, accepted map[string]bool) []string {
	var fields []string
	forAdminOnlyFields(req, func(name string, _ reflect.Value) {
		if !accepted[name] {
			fields = append(fields, name)
		}
	})
	return fields
}

// forAdminOnlyFields calls f for every field in req that is not for scoped
// tokens.
func forAdminOnlyFields(req *bunny.AddRecordRequest, f func(name string, field reflect.Value)) {
	v := reflect.ValueOf(req).Elem()
	for i := range v.NumField() {
		name, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ",")
		if !v.Field(i).IsNil() && !scopedRecordFields[name] {
			f(name, v.Field(i))
		}
	}
}

// sameAsNewRecord returns the admin-only fields in req that have the value of
// a new record. That was measured for a TXT record (TestE2E_RecordFields_Answer);
// a Redirect record is accelerated from the start. It does not matter if
// bunny.net uses another value for some type: it never gets the field, see
// RemoveAdminOnlyFields, so the record is as if the client had left it out.
func sameAsNewRecord(req *bunny.AddRecordRequest) map[string]bool {
	same := sameAsRecord(req, &bunny.Record{AutoSslIssuance: true})
	same["PullZoneId"] = equals(req.PullZoneID, 0)
	same["ScriptId"] = equals(req.ScriptID, 0)
	same["EnviromentalVariables"] = req.EnviromentalVariables != nil && len(*req.EnviromentalVariables) == 0
	return same
}

// comparedByHandler are the admin-only fields that an update may have in it if
// the record has the same value. The handler knows the record, see
// ChangedAdminOnlyFields.
//
// ScriptId and EnviromentalVariables are refused in an update, whatever their
// value. bunny.net does not say to which script a record is linked, and a
// scoped token does not see the variables of the script: with an answer that
// depends on them it could find them out by guessing.
var comparedByHandler = map[string]bool{"Accelerated": true, "AutoSslIssuance": true, "MonitorType": true, "PullZoneId": true}

// sameAsRecord returns the fields of comparedByHandler in req that have the
// value of the record. A scoped token sees these values in every answer with
// the record, so it learns nothing new. PullZoneId is in no answer, but
// bunny.net's own CLI (0.25.1) sends the AcceleratedPullZoneId of an
// accelerated record in it. For other records there is nothing to compare.
func sameAsRecord(req *bunny.AddRecordRequest, record *bunny.Record) map[string]bool {
	return map[string]bool{
		"PullZoneId":      record.Accelerated && equals(req.PullZoneID, record.AcceleratedPullZoneID),
		"Accelerated":     equals(req.Accelerated, record.Accelerated),
		"AutoSslIssuance": equals(req.AutoSslIssuance, record.AutoSslIssuance),
		"MonitorType":     equals(req.MonitorType, record.MonitorType),
	}
}

func equals[T comparable](field *T, value T) bool {
	return field != nil && *field == value
}

// ChangedAdminOnlyFields returns the names of the admin-only fields in an
// update that would change the record. A scoped token may not send them.
func ChangedAdminOnlyFields(req *bunny.AddRecordRequest, record *bunny.Record) []string {
	return adminOnlyRecordFields(req, sameAsRecord(req, record))
}

// RemoveAdminOnlyFields removes the admin-only fields from a request of a
// scoped token, after the check that they would change nothing. So bunny.net
// never gets such a field from a scoped token. If an admin changes the record
// between the check and the update, the update cannot undo that, and the token
// can do nothing that it cannot do by leaving the fields out. What bunny.net
// does with these fields when an update leaves them out is not documented. It
// keeps AutoSslIssuance (measured for a TXT record, see
// TestE2E_RecordFields_UnchangedAdminOnly); the others are not measured.
func RemoveAdminOnlyFields(req *bunny.AddRecordRequest) {
	forAdminOnlyFields(req, func(_ string, field reflect.Value) { field.SetZero() })
}

// scopedRecordFields are the fields that a scoped token may set. All of them
// only say what the record contains and when bunny.net answers with it.
var scopedRecordFields = map[string]bool{
	"Type": true, "Name": true, "Value": true, "Ttl": true,
	"Priority": true, "Weight": true, "Port": true, "Flags": true, "Tag": true,
	"Disabled": true, "Comment": true,
	"SmartRoutingType": true, "LatencyZone": true,
	"GeolocationLatitude": true, "GeolocationLongitude": true,
}

// MapRecordTypeToString converts a bunny.net record type integer to its string name.
// Names follow DnsRecordTypes in bunny.net's OpenAPI spec: 0 = A, 1 = AAAA,
// 2 = CNAME, 3 = TXT, 4 = MX, 5 = Redirect, 6 = Flatten, 7 = PullZone, 8 = SRV,
// 9 = CAA, 10 = PTR, 11 = Script, 12 = NS, 13 = SVCB, 14 = HTTPS, 15 = TLSA.
// Unknown types map to "", which no permission can grant.
func MapRecordTypeToString(typeInt int) string {
	switch typeInt {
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
		return "Redirect"
	case 6:
		return "Flatten"
	case 7:
		return "PullZone"
	case 8:
		return "SRV"
	case 9:
		return "CAA"
	case 10:
		return "PTR"
	case 11:
		return "Script"
	case 12:
		return "NS"
	case 13:
		return "SVCB"
	case 14:
		return "HTTPS"
	case 15:
		return "TLSA"
	default:
		return "" // Unknown type
	}
}
