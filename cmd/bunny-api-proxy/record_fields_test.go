package main

// Fields of a record in requests and answers, through the whole production
// stack with a fake bunny.net (see upstream_timeout_test.go):
//   - a scoped token cannot set a field that reaches beyond the record itself
//   - bunny.net gets the fields the client sent, and nothing more
//   - the record type that was checked is the one bunny.net gets
//   - the client gets every field of bunny.net's answer; a scoped token does
//     not get those that say something about other resources of the account

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
)

// recordFieldSamples has a value for every field of AddDnsRecordModel and
// UpdateDnsRecordModel, and whether a scoped token may set it.
// TestRecordFields_ScopedToken fails when the spec gets a field that is not
// here.
var recordFieldSamples = map[string]struct {
	value  string
	scoped bool
}{
	"Type": {`3`, true}, "Name": {`"n"`, true}, "Value": {`"v"`, true}, "Ttl": {`60`, true},
	"Weight": {`5`, true}, "Priority": {`6`, true}, "Port": {`7`, true}, "Flags": {`128`, true},
	"Tag": {`"issue"`, true}, "Disabled": {`true`, true}, "Comment": {`"c"`, true},
	// Which of the records with this name and type bunny.net answers with.
	"SmartRoutingType": {`2`, true}, "LatencyZone": {`"DE"`, true},
	"GeolocationLatitude": {`52.5`, true}, "GeolocationLongitude": {`-13.25`, true},

	"PullZoneId":            {`42`, false},                        // a pull zone of the account
	"ScriptId":              {`43`, false},                        // an edge script of the account
	"EnviromentalVariables": {`[{"Name":"K","Value":""}]`, false}, // settings of that script
	"Accelerated":           {`true`, false},                      // makes a pull zone
	"AutoSslIssuance":       {`false`, false},                     // certificates
	"MonitorType":           {`2`, false},                         // bunny.net sends requests to the address
}

// upstreamRecord has a value in every field of bunny.net's DnsRecordModel.
const upstreamRecord = `{"Id":10,"Type":3,"Ttl":300,"Value":"v","Name":"n","Weight":1,"Priority":2,"Port":3,"Flags":4,"Tag":"t",` +
	`"Accelerated":true,"AcceleratedPullZoneId":77,"LinkName":"linked-resource",` +
	`"IPGeoLocationInfo":{"CountryCode":"SE","Country":"Sweden","ASN":1,"OrganizationName":null,"City":"Malmo"},` +
	`"GeolocationInfo":{"Country":"Sweden","City":null,"Latitude":55.5,"Longitude":13.5},` +
	`"MonitorStatus":1,"MonitorType":2,"GeolocationLatitude":55.5,"GeolocationLongitude":13.5,` +
	`"EnviromentalVariables":[{"Name":"KEY","Value":"secret-setting"},{"Name":null,"Value":null}],` +
	`"LatencyZone":"DE","SmartRoutingType":1,"Disabled":true,"Comment":"c","AutoSslIssuance":true,"AccelerationStatus":3}`

// upstreamPlainRecord is a record as the real API answers it after an import
// (Type 0) or for a redirect (Tag null): most fields that can be null are.
const upstreamPlainRecord = `{"Id":11,"Type":0,"Ttl":300,"Value":null,"Name":null,"Weight":0,"Priority":0,"Port":0,"Flags":0,"Tag":null,` +
	`"Accelerated":false,"AcceleratedPullZoneId":0,"LinkName":null,"IPGeoLocationInfo":null,"GeolocationInfo":null,` +
	`"MonitorStatus":0,"MonitorType":0,"GeolocationLatitude":0,"GeolocationLongitude":0,"EnviromentalVariables":[],` +
	`"LatencyZone":null,"SmartRoutingType":0,"Disabled":false,"Comment":null,"AutoSslIssuance":true,"AccelerationStatus":0}`

// recordProxy runs f with a proxy in front of a bunny.net with zone 1, which
// has upstreamRecord (10, TXT) and upstreamPlainRecord (11, A). written
// returns the bodies of the writes that bunny.net got since the last call.
func recordProxy(t *testing.T, f func(t *testing.T, p *timeoutProxy, written func() []string)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		var writes []string
		p := newTimeoutProxy(t, "error", func(w http.ResponseWriter, r *http.Request) {
			records := "[" + upstreamRecord + "," + upstreamPlainRecord + "]"
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/records"):
				_, _ = io.WriteString(w, `{"Items":`+records+`,"HasMoreItems":false}`)
			case r.Method == http.MethodGet && r.URL.Path == "/dnszone":
				_, _ = io.WriteString(w, `{"Items":[{"Id":1,"Domain":"a.example","Records":`+records+`}],"HasMoreItems":false}`)
			case r.Method == http.MethodGet:
				_, _ = io.WriteString(w, `{"Id":1,"Domain":"a.example","Records":`+records+`}`)
			default:
				body, _ := io.ReadAll(r.Body)
				writes = append(writes, string(body))
				if r.Method == http.MethodPut {
					w.WriteHeader(http.StatusCreated)
				}
				_, _ = io.WriteString(w, upstreamRecord)
			}
		})
		// The requests run one after the other, so writes needs no lock.
		f(t, p, func() []string { got := writes; writes = nil; return got })
	})
}

func sameJSON(t *testing.T, a, b string) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal([]byte(a), &x); err != nil {
		t.Fatalf("%v: %s", err, a)
	}
	if err := json.Unmarshal([]byte(b), &y); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return reflect.DeepEqual(x, y)
}

// recordWrites are the three requests that take the fields of a record. The
// update is of a TXT record.
var recordWrites = []struct{ schema, method, path string }{
	{"AddDnsRecordModel", http.MethodPut, "/dnszone/1/records"},
	{"AddDnsRecordModel", http.MethodPost, "/dnszone/1/records"},
	{"UpdateDnsRecordModel", http.MethodPost, "/dnszone/1/records/10"},
}

func requestFields(t *testing.T, schema string) []string {
	t.Helper()
	raw, err := os.ReadFile(specFile)
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]any `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	var fields []string
	for name := range spec.Components.Schemas[schema].Properties {
		if name != "Id" { // see TestRecordFields_IDInTheBody
			fields = append(fields, name)
		}
	}
	if len(fields) == 0 {
		t.Fatalf("%s not found in the spec", schema)
	}
	return fields
}

// TestRecordFields_ScopedToken sends every field of bunny.net's spec with a
// scoped token: it reaches bunny.net, or the answer is 400 with its name.
func TestRecordFields_ScopedToken(t *testing.T) {
	recordProxy(t, func(t *testing.T, p *timeoutProxy, written func() []string) {
		for _, w := range recordWrites {
			for _, field := range requestFields(t, w.schema) {
				sample, ok := recordFieldSamples[field]
				if !ok {
					t.Errorf("%s.%s is new in the spec: decide whether a scoped token may set it", w.schema, field)
					continue
				}
				body := fmt.Sprintf(`{"Type":3,%q:%s}`, field, sample.value)
				status, answer, err := p.do(t, p.scoped, w.method, w.path, body)
				got := written()
				switch {
				case err != nil:
					t.Fatal(err)
				case sample.scoped && (status >= 300 || len(got) != 1 || !sameJSON(t, got[0], body)):
					t.Errorf("%s %s %s: %d %s, bunny.net got %q, want the same body", w.method, w.path, body, status, answer, got)
				case !sample.scoped && (status != http.StatusBadRequest || !strings.Contains(answer, field) || !strings.Contains(answer, "admin_only_field") || len(got) != 0):
					t.Errorf("%s %s %s: %d %s, bunny.net got %q, want 400 with the name of the field", w.method, w.path, body, status, answer, got)
				}
			}
		}
	})
}

// TestRecordFields_AdminToken: bunny.net gets exactly the fields the admin
// sent, all of them or a few, also values like 0 and "".
func TestRecordFields_AdminToken(t *testing.T) {
	all := make([]string, 0, len(recordFieldSamples))
	for name, sample := range recordFieldSamples {
		all = append(all, fmt.Sprintf("%q:%s", name, sample.value))
	}
	recordProxy(t, func(t *testing.T, p *timeoutProxy, written func() []string) {
		for _, body := range []string{
			"{" + strings.Join(all, ",") + "}",
			`{"Type":7,"Name":"p","PullZoneId":42,"Accelerated":true}`,
			`{"Type":3,"Value":"v"}`,
			`{"Value":"v"}`,
			`{"Type":0,"Name":"","Value":"","Ttl":0,"Weight":0,"Priority":0,"Port":0,"Flags":0,"Tag":"","Disabled":false,"Comment":"",` +
				`"PullZoneId":0,"ScriptId":0,"Accelerated":false,"MonitorType":0,"GeolocationLatitude":0,"GeolocationLongitude":0,` +
				`"LatencyZone":"","SmartRoutingType":0,"EnviromentalVariables":[],"AutoSslIssuance":false}`,
			`{}`,
		} {
			for _, w := range recordWrites {
				status, answer, err := p.do(t, p.admin, w.method, w.path, body)
				if got := written(); err != nil || status >= 300 || len(got) != 1 || !sameJSON(t, got[0], body) {
					t.Errorf("%s %s %s: %d %s (%v), bunny.net got %q, want the same body", w.method, w.path, body, status, answer, err, got)
				}
			}
		}
	})
}

// TestRecordFields_CheckedIsForwarded: bodies that two JSON readers can read
// in two ways. bunny.net gets the value that was checked, with the name in
// the spec, once. "" for forwarded means: refused, nothing is sent.
func TestRecordFields_CheckedIsForwarded(t *testing.T) {
	const add, update = "/dnszone/1/records", "/dnszone/1/records/10"
	recordProxy(t, func(t *testing.T, p *timeoutProxy, written func() []string) {
		for _, tc := range []struct {
			name, path, body string
			status           int
			forwarded        string
		}{
			{"other capitals", add, `{"TYPE":3,"value":"v"}`, 200, `{"Type":3,"Value":"v"}`},
			{"other capitals, other type", add, `{"tYpE":0,"Value":"v"}`, 403, ""},
			{"other capitals, admin only field", add, `{"Type":3,"pullzoneid":42}`, 400, ""},
			{"type twice, second refused", add, `{"Type":3,"Type":0}`, 403, ""},
			{"type twice, first refused", add, `{"Type":0,"Type":3}`, 200, `{"Type":3}`},
			{"type twice, other capitals", add, `{"type":3,"Type":0}`, 403, ""},
			// Go keeps 0 for an int and nothing for a pointer.
			{"type twice, then null", add, `{"Type":3,"Type":null}`, 400, ""},
			{"admin only field twice, then null", add, `{"Type":3,"ScriptId":1,"ScriptId":null}`, 200, `{"Type":3}`},
			{"admin only field twice, first null", add, `{"Type":3,"ScriptId":null,"ScriptId":1}`, 400, ""},
			{"null is the same as left out", add, `{"Type":3,"Name":null,"PullZoneId":null,"Accelerated":null}`, 200, `{"Type":3}`},
			{"unknown fields", add, `{"Type":3,"Surprise":1,"LinkName":"x","AcceleratedPullZoneId":5}`, 200, `{"Type":3}`},
			{"two objects", add, `{"Type":3}{"Type":0}`, 400, ""},
			{"no type", add, `{"Value":"v"}`, 400, ""},
			{"type null", add, `{"Type":null,"Value":"v"}`, 400, ""},
			{"no fields", add, `null`, 400, ""},
			{"type as text", add, `{"Type":"3"}`, 400, ""},
			{"unknown type", add, `{"Type":99}`, 403, ""},
			{"admin only field, type not permitted", add, `{"Type":7,"PullZoneId":42}`, 403, ""},

			// The type of a record cannot change, so without a type in the
			// body the type of the record (TXT) decides.
			{"update without type", update, `{"Value":"v"}`, 200, `{"Value":"v"}`},
			{"update with type null", update, `{"Type":null,"Value":"v"}`, 200, `{"Value":"v"}`},
			{"update without type, record of another type", "/dnszone/1/records/11", `{"Value":"v"}`, 404, ""},
			{"update without type, unknown record", "/dnszone/1/records/12", `{"Value":"v"}`, 404, ""},
			{"update without type, other zone", "/dnszone/2/records/10", `{"Value":"v"}`, 403, ""},
			{"update without type, admin only field", update, `{"Accelerated":true}`, 400, ""},
			{"update, type twice, then null", update, `{"Type":0,"Type":null,"Value":"v"}`, 200, `{"Value":"v"}`},
			{"update to another type", update, `{"Type":0,"Value":"v"}`, 403, ""},
		} {
			for _, method := range []string{http.MethodPut, http.MethodPost} {
				if method == http.MethodPut && tc.path != add {
					continue
				}
				want := tc.status
				if tc.path == add && want == 200 {
					want = 201
				}
				status, answer, err := p.do(t, p.scoped, method, tc.path, tc.body)
				got := written()
				if err != nil || method == http.MethodPut && status != want || status/100 != want/100 || want >= 300 && status != want {
					t.Errorf("%s (%s): %d %s (%v), want %d", tc.name, method, status, answer, err, want)
				}
				if tc.forwarded == "" && len(got) != 0 {
					t.Errorf("%s (%s): bunny.net got %q, want nothing", tc.name, method, got)
				}
				if tc.forwarded != "" && (len(got) != 1 || got[0] != tc.forwarded) {
					t.Errorf("%s (%s): bunny.net got %q, want %s", tc.name, method, got, tc.forwarded)
				}
			}
		}
	})
}

// TestRecordFields_IDInTheBody: the spec has an Id in the body of an update
// too. The ID in the path is the one that was checked, so only that one goes
// to bunny.net, for every caller.
func TestRecordFields_IDInTheBody(t *testing.T) {
	recordProxy(t, func(t *testing.T, p *timeoutProxy, written func() []string) {
		for _, key := range []string{p.scoped, p.admin} {
			for _, id := range []int{10, 11, 0} {
				status, answer, err := p.do(t, key, http.MethodPost, "/dnszone/1/records/10", fmt.Sprintf(`{"Id":%d,"Type":3}`, id))
				if got := written(); err != nil || status != http.StatusOK || len(got) != 1 || got[0] != `{"Type":3}` {
					t.Errorf("Id %d: %d %s (%v), bunny.net got %q, want it without the Id", id, status, answer, err, got)
				}
			}
		}
	})
}

// TestRecordFields_Answers: every answer with a record has all fields of
// bunny.net's answer, and null stays null.
func TestRecordFields_Answers(t *testing.T) {
	// What a scoped token gets instead: the name of the linked resource and
	// the variables of the script are not about the record itself.
	hidden := strings.NewReplacer(`"LinkName":"linked-resource"`, `"LinkName":null`,
		`"EnviromentalVariables":[{"Name":"KEY","Value":"secret-setting"},{"Name":null,"Value":null}]`, `"EnviromentalVariables":null`)
	recordProxy(t, func(t *testing.T, p *timeoutProxy, _ func() []string) {
		allTypes := p.createToken(t, p.admin, `{"name":"all","is_admin":false,"zones":[1],"actions":["list_records","add_record","update_record"],"record_types":["A","TXT"]}`)
		for _, tc := range []struct {
			name, key string
			records   []string
		}{
			{"admin", p.admin, []string{upstreamRecord, upstreamPlainRecord}},
			{"scoped", p.scoped, []string{hidden.Replace(upstreamRecord)}},
			{"scoped, both types", allTypes, []string{hidden.Replace(upstreamRecord), strings.Replace(upstreamPlainRecord, `"EnviromentalVariables":[]`, `"EnviromentalVariables":null`, 1)}},
		} {
			for _, rq := range []struct{ method, path, body string }{
				{http.MethodGet, "/dnszone", ""},
				{http.MethodGet, "/dnszone/1", ""},
				{http.MethodGet, "/dnszone/1/records", ""},
				{http.MethodPut, "/dnszone/1/records", recordBody},
				{http.MethodPost, "/dnszone/1/records", recordBody},
				{http.MethodPost, "/dnszone/1/records/10", recordBody},
			} {
				status, answer, err := p.do(t, tc.key, rq.method, rq.path, rq.body)
				if err != nil || status >= 300 {
					t.Fatalf("%s: %s %s: %d %s (%v)", tc.name, rq.method, rq.path, status, answer, err)
				}
				want := tc.records
				if rq.method != http.MethodGet {
					want = want[:1]
				}
				got := recordsIn(t, answer)
				if len(got) != len(want) {
					t.Errorf("%s: %s %s: %d records, want %d: %s", tc.name, rq.method, rq.path, len(got), len(want), answer)
					continue
				}
				for i := range want {
					if !sameJSON(t, got[i], want[i]) {
						t.Errorf("%s: %s %s:\n got %s\nwant %s", tc.name, rq.method, rq.path, got[i], want[i])
					}
				}
			}
		}
	})
}

// TestRecordFields_GeolocationInfo: the place that bunny.net adds to a record
// with geolocation routing reaches admin and scoped tokens unchanged, in every
// answer with the record.
func TestRecordFields_GeolocationInfo(t *testing.T) {
	const want = `{"Country":"DE","City":"Grunewald","Latitude":52.5,"Longitude":13.25}` // measured
	e := newMatrixEnv(t)
	e.tokens["scoped to A"] = e.createToken(t, e.tokens[roleAdmin], fmt.Sprintf(
		`{"name":"a","is_admin":false,"zones":[%d],"actions":["list_records","add_record"],"record_types":["A"]}`, e.allowedZone)).Token
	zone := fmt.Sprintf("/dnszone/%d", e.allowedZone)
	for _, role := range []string{roleAdmin, "scoped to A"} {
		body := fmt.Sprintf(`{"Type":0,"Name":"geo %s","Value":"192.0.2.1","SmartRoutingType":2,"GeolocationLatitude":52.5,"GeolocationLongitude":13.25}`, role)
		for _, rq := range []struct{ method, path, body string }{
			{http.MethodPut, zone + "/records", body},
			{http.MethodGet, zone + "/records", ""},
			{http.MethodGet, zone, ""},
			{http.MethodGet, "/dnszone", ""},
		} {
			status, answer := e.do(role, rq.method, rq.path, rq.body)
			found := false
			for _, raw := range recordsIn(t, string(answer)) {
				var rec struct {
					Name            string
					GeolocationInfo json.RawMessage
				}
				if err := json.Unmarshal([]byte(raw), &rec); err != nil {
					t.Fatal(err)
				}
				if rec.Name != "geo "+role {
					continue
				}
				found = true
				if !sameJSON(t, string(rec.GeolocationInfo), want) {
					t.Errorf("%s: %s %s: GeolocationInfo = %s, want %s", role, rq.method, rq.path, rec.GeolocationInfo, want)
				}
			}
			if !found {
				t.Errorf("%s: %s %s: %d, record not found: %s", role, rq.method, rq.path, status, answer)
			}
		}
	}
}

// TestRecordFields_AcmeSh: acme.sh (dnsapi/dns_bunny.sh) finds the record to
// remove with a text pattern on the zone, so the order of the fields matters.
// If it finds nothing, it reports no error and the record stays.
func TestRecordFields_AcmeSh(t *testing.T) {
	// The pattern of dns_bunny_rm for the value "v" and the name "n".
	find := regexp.MustCompile(`"Id"\s*:\s*"*([0-9]+)"*,\s*"Type"[^}]*"Value"\s*:\s*"v"[^}]*"Name"\s*:\s*"n"`)
	recordProxy(t, func(t *testing.T, p *timeoutProxy, _ func() []string) {
		for _, path := range []string{"/dnszone/1", "/dnszone/1/records", "/dnszone"} {
			status, answer, err := p.do(t, p.scoped, http.MethodGet, path, "")
			if found := find.FindStringSubmatch(answer); err != nil || status != http.StatusOK || found == nil || found[1] != "10" {
				t.Errorf("%s: %d %s (%v): acme.sh finds %q, want record 10", path, status, answer, err, found)
			}
		}
	})
}

// recordsIn returns the records in an answer: a record, a zone, or a list of
// one of them.
func recordsIn(t *testing.T, answer string) []string {
	t.Helper()
	var a struct {
		Items, Records []json.RawMessage
	}
	if err := json.Unmarshal([]byte(answer), &a); err != nil {
		t.Fatalf("%v: %s", err, answer)
	}
	if a.Items == nil && a.Records == nil {
		return []string{answer}
	}
	var records []string
	for _, item := range append(a.Items, a.Records...) {
		records = append(records, recordsIn(t, string(item))...)
	}
	return records
}

// TestScanTrigger: a scan is started for a zone or for a domain, not both.
func TestScanTrigger(t *testing.T) {
	recordProxy(t, func(t *testing.T, p *timeoutProxy, written func() []string) {
		for body, forwarded := range map[string]string{
			`{"ZoneId":1}`:                         `{"ZoneId":1}`,
			`{"Domain":"a.example"}`:               `{"Domain":"a.example"}`,
			`{"ZoneId":null,"Domain":"a.example"}`: `{"Domain":"a.example"}`,
			`{"ZoneId":1,"Domain":null}`:           `{"ZoneId":1}`,
			`{"ZoneId":1,"Domain":""}`:             `{"ZoneId":1}`,
			`{"ZoneId":1,"Domain":"a.example"}`:    "",
			`{"ZoneId":0,"Domain":"a.example"}`:    "",
			`{"Domain":""}`:                        "",
			`{}`:                                   "",
			`{"ZoneId":"1"}`:                       "",
		} {
			status, answer, err := p.do(t, p.admin, http.MethodPost, "/dnszone/records/scan", body)
			got := written()
			if forwarded == "" && (status != http.StatusBadRequest || len(got) != 0) || err != nil {
				t.Errorf("%s: %d %s (%v), bunny.net got %q, want 400", body, status, answer, err, got)
			}
			if forwarded != "" && (status != http.StatusOK || len(got) != 1 || got[0] != forwarded) {
				t.Errorf("%s: %d %s, bunny.net got %q, want %s", body, status, answer, got, forwarded)
			}
			if status, answer, _ := p.do(t, p.scoped, http.MethodPost, "/dnszone/records/scan", body); status != http.StatusForbidden || len(written()) != 0 {
				t.Errorf("%s with a scoped token: %d %s, want 403", body, status, answer)
			}
		}
	})
}
