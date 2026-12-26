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

// URL patterns for DNS API endpoints (matching bunny.net API paths)
var (
	listZonesPattern         = regexp.MustCompile(`^/dnszone/?$`)
	getZonePattern           = regexp.MustCompile(`^/dnszone/(\d+)/?$`)
	updateZonePattern        = regexp.MustCompile(`^/dnszone/(\d+)/?$`)
	recordsPattern           = regexp.MustCompile(`^/dnszone/(\d+)/records/?$`)
	updateRecordPattern      = regexp.MustCompile(`^/dnszone/(\d+)/records/(\d+)/?$`)
	deleteRecordPattern      = regexp.MustCompile(`^/dnszone/(\d+)/records/(\d+)/?$`)
	checkAvailabilityPattern = regexp.MustCompile(`^/dnszone/checkavailability/?$`)
	importRecordsPattern     = regexp.MustCompile(`^/dnszone/(\d+)/import/?$`)
	exportRecordsPattern     = regexp.MustCompile(`^/dnszone/(\d+)/export/?$`)
	dnssecPattern            = regexp.MustCompile(`^/dnszone/(\d+)/dnssec/?$`)
	issueCertificatePattern  = regexp.MustCompile(`^/dnszone/(\d+)/certificate/issue/?$`)
	statisticsPattern        = regexp.MustCompile(`^/dnszone/(\d+)/statistics/?$`)
	scanTriggerPattern       = regexp.MustCompile(`^/dnszone/records/scan/?$`)
	scanResultPattern        = regexp.MustCompile(`^/dnszone/(\d+)/records/scan/?$`)
)

// ParseRequest extracts action, zone ID, record type and record name from an
// HTTP request.
func ParseRequest(r *http.Request) (*Request, error) {
	path := r.URL.Path

	// GET /dnszone - list zones
	if r.Method == http.MethodGet && listZonesPattern.MatchString(path) {
		return &Request{Action: ActionListZones}, nil
	}

	// GET /dnszone/{id} - get zone
	if r.Method == http.MethodGet {
		if matches := getZonePattern.FindStringSubmatch(path); matches != nil {
			zoneID, err := strconv.ParseInt(matches[1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid zone ID: %w", err)
			}
			return &Request{Action: ActionGetZone, ZoneID: zoneID}, nil
		}
	}

	// GET /dnszone/{id}/records/scan - get DNS scan result (admin only)
	if r.Method == http.MethodGet {
		if matches := scanResultPattern.FindStringSubmatch(path); matches != nil {
			zoneID, err := strconv.ParseInt(matches[1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid zone ID: %w", err)
			}
			return &Request{Action: ActionGetDNSScanResult, ZoneID: zoneID}, nil
		}
	}

	// GET /dnszone/{id}/records - list records
	if r.Method == http.MethodGet && recordsPattern.MatchString(path) {
		matches := recordsPattern.FindStringSubmatch(path)
		zoneID, err := strconv.ParseInt(matches[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid zone ID: %w", err)
		}
		return &Request{Action: ActionListRecords, ZoneID: zoneID}, nil
	}
	// POST /dnszone/checkavailability - check zone availability (admin only)
	// POST /dnszone/{id}/import - import records (admin only)
	if r.Method == http.MethodPost {
		if matches := importRecordsPattern.FindStringSubmatch(path); matches != nil {
			zoneID, err := strconv.ParseInt(matches[1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid zone ID: %w", err)
			}
			return &Request{Action: ActionImportRecords, ZoneID: zoneID}, nil
		}
	}
	if r.Method == http.MethodPost && checkAvailabilityPattern.MatchString(path) {
		return &Request{Action: ActionCheckAvailability}, nil
	}
	// POST /dnszone/records/scan - trigger DNS scan (admin only)
	if r.Method == http.MethodPost {
		if scanTriggerPattern.MatchString(path) {
			return &Request{Action: ActionTriggerDNSScan, ZoneID: 0}, nil
		}
	}
	// POST /dnszone - create zone
	if r.Method == http.MethodPost && listZonesPattern.MatchString(path) {
		return &Request{Action: ActionCreateZone}, nil
	}

	// POST /dnszone/{id}/dnssec - enable DNSSEC (admin only)
	if r.Method == http.MethodPost {
		if matches := dnssecPattern.FindStringSubmatch(path); matches != nil {
			zoneID, err := strconv.ParseInt(matches[1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid zone ID: %w", err)
			}
			return &Request{Action: ActionEnableDNSSEC, ZoneID: zoneID}, nil
		}
	}

	// DELETE /dnszone/{id}/dnssec - disable DNSSEC (admin only)
	if r.Method == http.MethodDelete {
		if matches := dnssecPattern.FindStringSubmatch(path); matches != nil {
			zoneID, err := strconv.ParseInt(matches[1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid zone ID: %w", err)
			}
			return &Request{Action: ActionDisableDNSSEC, ZoneID: zoneID}, nil
		}
	}

	// DELETE /dnszone/{id} - delete zone (admin only). getZonePattern is
	// anchored, so sub-resources like /records/{id} or /dnssec never match.
	if r.Method == http.MethodDelete {
		if matches := getZonePattern.FindStringSubmatch(path); matches != nil {
			zoneID, err := strconv.ParseInt(matches[1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid zone ID: %w", err)
			}
			return &Request{Action: ActionDeleteZone, ZoneID: zoneID}, nil
		}
	}
	// POST /dnszone/{id}/certificate/issue - issue wildcard certificate (admin only)
	if r.Method == http.MethodPost {
		if matches := issueCertificatePattern.FindStringSubmatch(path); matches != nil {
			zoneID, err := strconv.ParseInt(matches[1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid zone ID: %w", err)
			}
			return &Request{Action: ActionIssueCertificate, ZoneID: zoneID}, nil
		}
	}
	// POST /dnszone/{id} - update zone (admin only, no permission checking needed)
	if r.Method == http.MethodPost {
		if matches := updateZonePattern.FindStringSubmatch(path); matches != nil {
			// Check if this is the update zone pattern (not followed by /records)
			if !recordsPattern.MatchString(path) {
				zoneID, err := strconv.ParseInt(matches[1], 10, 64)
				if err != nil {
					return nil, fmt.Errorf("invalid zone ID: %w", err)
				}
				return &Request{Action: ActionUpdateZone, ZoneID: zoneID}, nil
			}
		}
	}

	// GET /dnszone/{id}/export - export records (admin only)
	if r.Method == http.MethodGet {
		if matches := exportRecordsPattern.FindStringSubmatch(path); matches != nil {
			zoneID, err := strconv.ParseInt(matches[1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid zone ID: %w", err)
			}
			return &Request{Action: ActionExportRecords, ZoneID: zoneID}, nil
		}
		// GET /dnszone/{id}/statistics - query statistics (admin only)
		if r.Method == http.MethodGet {
			if matches := statisticsPattern.FindStringSubmatch(path); matches != nil {
				zoneID, err := strconv.ParseInt(matches[1], 10, 64)
				if err != nil {
					return nil, fmt.Errorf("invalid zone ID: %w", err)
				}
				return &Request{Action: ActionGetStatistics, ZoneID: zoneID}, nil
			}
		}
	}

	// PUT /dnszone/{id}/records - add record (bunny.net's method; POST is
	// accepted too, for clients of older proxy versions)
	if (r.Method == http.MethodPut || r.Method == http.MethodPost) && recordsPattern.MatchString(path) {
		matches := recordsPattern.FindStringSubmatch(path)
		zoneID, err := strconv.ParseInt(matches[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid zone ID: %w", err)
		}

		// Read and restore body for later use
		bodyBytes, bodyErr := io.ReadAll(r.Body)
		if bodyErr != nil {
			return nil, fmt.Errorf("failed to read request body: %w", bodyErr)
		}
		r.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))

		record, err := bunny.ParseRecordRequest(bodyBytes)
		if err != nil {
			return nil, fmt.Errorf("failed to parse request body: %w", err)
		}
		if record.Type == nil {
			// The spec does not say which type bunny.net would choose, so
			// there is nothing to check.
			return nil, errors.New(`missing "Type"`)
		}
		return &Request{
			Action:          ActionAddRecord,
			ZoneID:          zoneID,
			RecordType:      MapRecordTypeToString(*record.Type),
			RecordName:      record.Name,
			AdminOnlyFields: adminOnlyRecordFields(record, sameAsNewRecord(record)),
		}, nil
	}

	// POST /dnszone/{id}/records/{rid} - update record
	if r.Method == http.MethodPost {
		if matches := updateRecordPattern.FindStringSubmatch(path); matches != nil {
			zoneID, err := strconv.ParseInt(matches[1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid zone ID: %w", err)
			}
			recordID, err := strconv.ParseInt(matches[2], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid record ID: %w", err)
			}
			_ = recordID // recordID is parsed but not currently used in Request

			// Read and restore body for later use
			bodyBytes, bodyErr := io.ReadAll(r.Body)
			if bodyErr != nil {
				return nil, fmt.Errorf("failed to read request body: %w", bodyErr)
			}
			r.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))

			record, err := bunny.ParseRecordRequest(bodyBytes)
			if err != nil {
				return nil, fmt.Errorf("failed to parse request body: %w", err)
			}
			req := &Request{
				Action:          ActionUpdateRecord,
				ZoneID:          zoneID,
				NoRecordType:    record.Type == nil,
				RecordName:      record.Name,
				AdminOnlyFields: adminOnlyRecordFields(record, comparedByHandler),
			}
			if record.Type != nil {
				req.RecordType = MapRecordTypeToString(*record.Type)
			}
			return req, nil
		}
	}

	// DELETE /dnszone/{id}/records/{rid} - delete record
	if r.Method == http.MethodDelete {
		if matches := deleteRecordPattern.FindStringSubmatch(path); matches != nil {
			zoneID, err := strconv.ParseInt(matches[1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid zone ID: %w", err)
			}
			recordID, err := strconv.ParseInt(matches[2], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid record ID: %w", err)
			}
			_ = recordID // recordID is parsed but not currently used in Request
			return &Request{Action: ActionDeleteRecord, ZoneID: zoneID}, nil
		}
	}

	return nil, fmt.Errorf("unrecognized endpoint: %s %s", r.Method, path)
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
