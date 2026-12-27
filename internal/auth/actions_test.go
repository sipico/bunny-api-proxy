package auth

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/sipico/bunny-api-proxy/internal/storage"
)

func TestParseRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		method     string
		path       string
		body       string
		wantAction Action
		wantZoneID int64
		wantType   string
		wantErr    bool
	}{
		{
			name:       "list zones",
			method:     "GET",
			path:       "/dnszone",
			wantAction: ActionListZones,
		},
		{
			name:       "list zones with trailing slash",
			method:     "GET",
			path:       "/dnszone/",
			wantAction: ActionListZones,
		},
		{
			name:       "get zone",
			method:     "GET",
			path:       "/dnszone/123",
			wantAction: ActionGetZone,
			wantZoneID: 123,
		},
		{
			name:       "list records",
			method:     "GET",
			path:       "/dnszone/456/records",
			wantAction: ActionListRecords,
			wantZoneID: 456,
		},
		{
			name:       "add record",
			method:     "POST",
			path:       "/dnszone/789/records",
			body:       `{"Type":3,"Name":"test","Value":"hello"}`,
			wantAction: ActionAddRecord,
			wantZoneID: 789,
			wantType:   "TXT",
		},
		{
			name:       "delete record",
			method:     "DELETE",
			path:       "/dnszone/123/records/456",
			wantAction: ActionDeleteRecord,
			wantZoneID: 123,
		},
		{
			name:       "update record",
			method:     "POST",
			path:       "/dnszone/789/records/456",
			body:       `{"Type":0,"Name":"www","Value":"1.2.3.4"}`,
			wantAction: ActionUpdateRecord,
			wantZoneID: 789,
			wantType:   "A",
		},
		{
			name:       "create zone",
			method:     "POST",
			path:       "/dnszone",
			body:       `{"Domain":"example.com"}`,
			wantAction: ActionCreateZone,
		},
		{
			name:       "update zone",
			method:     "POST",
			path:       "/dnszone/123",
			body:       `{"SoaEmail":"test@example.com"}`,
			wantAction: ActionUpdateZone,
			wantZoneID: 123,
		},
		{
			name:       "check availability",
			method:     "POST",
			path:       "/dnszone/checkavailability",
			body:       `{"Name":"example.com"}`,
			wantAction: ActionCheckAvailability,
		},
		{
			name:       "import records",
			method:     "POST",
			path:       "/dnszone/123/import",
			body:       "@ 300 IN A 192.168.1.1",
			wantAction: ActionImportRecords,
			wantZoneID: 123,
		},
		{
			name:       "export records",
			method:     "GET",
			path:       "/dnszone/123/export",
			wantAction: ActionExportRecords,
			wantZoneID: 123,
		},
		{
			name:       "export records with trailing slash",
			method:     "GET",
			path:       "/dnszone/456/export/",
			wantAction: ActionExportRecords,
			wantZoneID: 456,
		},
		{
			name:       "enable DNSSEC",
			method:     "POST",
			path:       "/dnszone/123/dnssec",
			wantAction: ActionEnableDNSSEC,
			wantZoneID: 123,
		},
		{
			name:       "disable DNSSEC",
			method:     "DELETE",
			path:       "/dnszone/123/dnssec",
			wantAction: ActionDisableDNSSEC,
			wantZoneID: 123,
		},
		{
			name:       "issue certificate",
			method:     "POST",
			path:       "/dnszone/123/certificate/issue",
			body:       `{"Domain":"*.example.com"}`,
			wantAction: ActionIssueCertificate,
			wantZoneID: 123,
		},
		{
			name:       "get statistics",
			method:     "GET",
			path:       "/dnszone/123/statistics",
			wantAction: ActionGetStatistics,
			wantZoneID: 123,
		},
		{
			name:       "trigger DNS scan",
			method:     "POST",
			path:       "/dnszone/records/scan",
			wantAction: ActionTriggerDNSScan,
			wantZoneID: 0,
		},
		{
			name:       "get DNS scan result",
			method:     "GET",
			path:       "/dnszone/123/records/scan",
			wantAction: ActionGetDNSScanResult,
			wantZoneID: 123,
		},
		{
			name:    "invalid path",
			method:  "GET",
			path:    "/invalid",
			wantErr: true,
		},
		{
			name:    "invalid method for path",
			method:  "PUT",
			path:    "/dnszone/123",
			wantErr: true,
		},
		// Boundary and malformed input tests
		{
			name:    "integer overflow zone ID",
			method:  "GET",
			path:    "/dnszone/99999999999999999999",
			wantErr: true,
		},
		{
			name:    "negative zone ID",
			method:  "GET",
			path:    "/dnszone/-1",
			wantErr: true,
		},
		{
			name:       "leading zeros zone ID",
			method:     "GET",
			path:       "/dnszone/007",
			wantAction: ActionGetZone,
			wantZoneID: 7,
		},
		{
			name:    "floating point zone ID",
			method:  "GET",
			path:    "/dnszone/12.5",
			wantErr: true,
		},
		{
			name:    "empty segment between zone and records",
			method:  "GET",
			path:    "/dnszone//records",
			wantErr: true,
		},
		{
			name:       "int64 max valid zone ID",
			method:     "GET",
			path:       "/dnszone/9223372036854775807",
			wantAction: ActionGetZone,
			wantZoneID: 9223372036854775807,
		},
		{
			name:    "integer overflow in record ID",
			method:  "DELETE",
			path:    "/dnszone/123/records/99999999999999999999",
			wantErr: true,
		},
		{
			name:    "negative record ID",
			method:  "DELETE",
			path:    "/dnszone/123/records/-1",
			wantErr: true,
		},
		{
			name:       "leading zeros in record ID",
			method:     "DELETE",
			path:       "/dnszone/456/records/0042",
			wantAction: ActionDeleteRecord,
			wantZoneID: 456,
		},
		{
			name:       "delete zone",
			method:     "DELETE",
			path:       "/dnszone/123",
			wantAction: ActionDeleteZone,
			wantZoneID: 123,
		},
		{
			name:       "delete zone with trailing slash",
			method:     "DELETE",
			path:       "/dnszone/123/",
			wantAction: ActionDeleteZone,
			wantZoneID: 123,
		},
		{
			name:    "delete zone with overflowing zone ID",
			method:  "DELETE",
			path:    "/dnszone/99999999999999999999",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var body io.Reader
			if tt.body != "" {
				body = strings.NewReader(tt.body)
			}
			req := httptest.NewRequest(tt.method, tt.path, body)

			got, err := ParseRequest(req)

			if tt.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if got.Action != tt.wantAction {
				t.Errorf("Action = %v, want %v", got.Action, tt.wantAction)
			}
			if got.ZoneID != tt.wantZoneID {
				t.Errorf("ZoneID = %v, want %v", got.ZoneID, tt.wantZoneID)
			}
			if got.RecordType != tt.wantType {
				t.Errorf("RecordType = %v, want %v", got.RecordType, tt.wantType)
			}
		})
	}
}

func TestParseRequest_BodyPreserved(t *testing.T) {
	t.Parallel()
	body := `{"Type":0,"Name":"www","Value":"1.2.3.4"}`
	req := httptest.NewRequest("POST", "/dnszone/123/records", strings.NewReader(body))

	_, err := ParseRequest(req)
	if err != nil {
		t.Fatalf("ParseRequest failed: %v", err)
	}

	// Body should still be readable
	restored, _ := io.ReadAll(req.Body)
	if string(restored) != body {
		t.Errorf("Body not preserved: got %q, want %q", restored, body)
	}
}

func TestParseRequest_InvalidJSON(t *testing.T) {
	t.Parallel()
	// Test with malformed JSON body
	req := httptest.NewRequest("POST", "/dnszone/123/records", strings.NewReader(`{invalid json`))

	_, err := ParseRequest(req)
	if err == nil {
		t.Error("expected error for invalid JSON, got nil")
		return
	}

	if !strings.Contains(err.Error(), "failed to parse request body") {
		t.Errorf("expected parse error, got: %v", err)
	}
}

func TestMapRecordTypeToString(t *testing.T) {
	t.Parallel()
	tests := []struct {
		typeInt int
		want    string
	}{
		{0, "A"},
		{1, "AAAA"},
		{2, "CNAME"},
		{3, "TXT"},
		{4, "MX"},
		{5, "Redirect"}, // was "SPF" before the spec renamed it

		{6, "Flatten"},
		{7, "PullZone"},
		{8, "SRV"},
		{9, "CAA"},
		{10, "PTR"},
		{11, "Script"},
		{12, "NS"},
		{13, "SVCB"},
		{14, "HTTPS"},
		{15, "TLSA"},
		{16, ""},  // Unknown type
		{-1, ""},  // Invalid type
		{999, ""}, // Out of range
	}

	for _, tt := range tests {
		t.Run(fmt.Sprint(tt.typeInt), func(t *testing.T) {
			t.Parallel()
			got := MapRecordTypeToString(tt.typeInt)
			if got != tt.want {
				t.Errorf("MapRecordTypeToString(%d) = %q, want %q", tt.typeInt, got, tt.want)
			}
		})
	}
}

// The authorization matrix and TestRecordFields_* in cmd/bunny-api-proxy test
// these rules through the whole proxy.
func TestParseRequest_RecordFields(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path, body, wantType string
		wantNoType           bool
		wantAdminOnly        []string
	}{
		{"/dnszone/1/records", `{"Type":3,"Ttl":0}`, "TXT", false, nil},
		{"/dnszone/1/records", `{"Type":3,"scriptid":2,"PullZoneId":1}`, "TXT", false, []string{"PullZoneId", "ScriptId"}},
		{"/dnszone/1/records", `{"Type":3,"scriptid":0,"PullZoneId":1}`, "TXT", false, []string{"PullZoneId"}},
		{"/dnszone/1/records/2", `{"Type":0}`, "A", false, nil},
		// The handler compares MonitorType with the record. It cannot do that for ScriptId.
		{"/dnszone/1/records/2", `{"MonitorType":1,"ScriptId":0}`, "", true, []string{"ScriptId"}},
		{"/dnszone/1/records/2", `{"Type":99}`, "", false, nil},
	} {
		req, err := ParseRequest(httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)))
		if err != nil {
			t.Errorf("%s %s: %v", tc.path, tc.body, err)
			continue
		}
		if req.RecordType != tc.wantType || req.NoRecordType != tc.wantNoType || !slices.Equal(req.AdminOnlyFields, tc.wantAdminOnly) {
			t.Errorf("%s %s: got %+v", tc.path, tc.body, req)
		}
	}
	if _, err := ParseRequest(httptest.NewRequest(http.MethodPut, "/dnszone/1/records", strings.NewReader(`{"Value":"v"}`))); err == nil {
		t.Error("add without a type: want an error")
	}
}

// An update without a type needs a permission with record types, because the
// handler compares the existing record with them.
func TestCheckPermission_UpdateWithoutType(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		types   []string
		request Request
		allowed bool
	}{
		{[]string{"TXT"}, Request{NoRecordType: true}, true},
		{[]string{"TXT"}, Request{RecordType: ""}, false}, // unknown type
		{nil, Request{NoRecordType: true}, false},
	} {
		tc.request.Action, tc.request.ZoneID = ActionUpdateRecord, 1
		key := &KeyInfo{Permissions: []*storage.Permission{{ZoneID: 1, AllowedActions: []string{"update_record"}, RecordTypes: tc.types}}}
		if err := CheckPermission(key, &tc.request); (err == nil) != tc.allowed {
			t.Errorf("types %v, request %+v: %v, want allowed = %v", tc.types, tc.request, err, tc.allowed)
		}
	}
}

// TestParseRequest_ErrorTexts checks why a request is refused, and that the IDs
// are checked before the body is read.
func TestParseRequest_ErrorTexts(t *testing.T) {
	t.Parallel()
	const tooLarge = "9223372036854775808" // one more than an int64 can hold
	tests := []struct {
		name, method, path, body, want string
	}{
		{"zone ID too large", http.MethodPut, "/dnszone/" + tooLarge + "/records", "not JSON",
			`invalid zone ID: strconv.ParseInt: parsing "` + tooLarge + `": value out of range`},
		{"record ID too large", http.MethodPost, "/dnszone/1/records/" + tooLarge, "not JSON",
			`invalid record ID: strconv.ParseInt: parsing "` + tooLarge + `": value out of range`},
		{"text before the path", http.MethodGet, "/x/dnszone/1", "",
			"unrecognized endpoint: GET /x/dnszone/1"},
		{"text after the path", http.MethodGet, "/dnszone/1/x", "",
			"unrecognized endpoint: GET /dnszone/1/x"},
		{"new record without a type", http.MethodPut, "/dnszone/1/records", `{"Name":"a"}`,
			`missing "Type"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			body := strings.NewReader(tt.body)
			_, err := ParseRequest(httptest.NewRequest(tt.method, tt.path, body))
			if err == nil || err.Error() != tt.want {
				t.Errorf("error = %v, want %s", err, tt.want)
			}
			if strings.Contains(tt.want, "ID") && body.Len() != len(tt.body) {
				t.Error("the body was read before the IDs were checked")
			}
		})
	}
}
