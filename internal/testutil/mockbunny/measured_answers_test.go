package mockbunny

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The TestMeasured tests expect what bunny.net really answered: in the E2E tests
// of CI run 51854756089 (issue #500), or where another run is named. What was
// not measured is marked.

// call sends a request to the mock and returns the status, headers and body.
func call(t *testing.T, s *Server, method, path, body string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, s.URL()+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(b)
}

func TestMeasured_UnknownZone(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()

	const want = `{"ErrorKey":"dnsZone.not_found","Field":"DnsZone","Message":"The requested Dns Zone was not found"}`
	for _, tt := range []struct{ method, path, body string }{
		{"GET", "", ""},
		{"POST", "", `{"LoggingEnabled":true}`},
		{"DELETE", "", ""},
		{"POST", "/import", "test.com. 300 IN A 1.2.3.4"},
		{"GET", "/export", ""},
		{"POST", "/dnssec", ""},
		{"DELETE", "/dnssec", ""},
		{"POST", "/certificate/issue", `{"Domain":"*.nonexistent.com"}`},
		{"GET", "/statistics", ""},
		{"GET", "/records/scan", ""},
		// Not measured: assumed to answer like the ones above.
		{"GET", "/records", ""},
		{"PUT", "/records", `{"Type":3,"Name":"a","Value":"b"}`},
		{"POST", "/records/1", `{"Type":3,"Name":"a","Value":"b"}`},
		{"DELETE", "/records/1", ""},
	} {
		status, _, body := call(t, s, tt.method, "/dnszone/999999999"+tt.path, tt.body)
		if status != http.StatusNotFound || body != want {
			t.Errorf("%s /dnszone/{id}%s: got %d %q, want 404 %q", tt.method, tt.path, status, body, want)
		}
	}
}

func TestMeasured_AddTXTWithoutValue(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	path := fmt.Sprintf("/dnszone/%d/records", s.AddZone("example.com"))

	status, _, body := call(t, s, "PUT", path, `{"Type":3,"Name":"","Value":""}`)
	want := `{"ErrorKey":"validation_error","Field":"Value","Message":"A TXT value can be a maximum of 4000 characters.\r"}`
	if status != http.StatusBadRequest || body != want {
		t.Errorf("got %d %q, want 400 %q", status, body, want)
	}

	// Other types: refused too, but bunny.net's text for them is not known.
	if status, _, _ = call(t, s, "PUT", path, `{"Type":0,"Name":"www","Value":""}`); status != http.StatusBadRequest {
		t.Errorf("A record without a value: got %d, want 400", status)
	}
}

func TestMeasured_CertificateNeedsDelegatedZone(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	id := s.AddZone("example.com")
	path := fmt.Sprintf("/dnszone/%d/certificate/issue", id)
	admin := fmt.Sprintf("/admin/zones/%d/delegated", id)
	const want = `{"ErrorKey":"dnszone.certificate_request_failed","Field":"","Message":"DNS Zone not pointing at Bunny Nameservers - example.com"}`

	refused := func(when string) {
		t.Helper()
		status, _, body := call(t, s, "POST", path, `{"Domain":"*.example.com"}`)
		if status != http.StatusBadRequest || body != want {
			t.Errorf("%s: got %d %q, want 400 %q", when, status, body, want)
		}
	}
	refused("new zone")

	if status, _, body := call(t, s, "POST", admin, `{"delegated":true}`); status != http.StatusNoContent {
		t.Fatalf("admin switch: got %d %q, want 204", status, body)
	}
	// The spec describes no body for success.
	if status, _, body := call(t, s, "POST", path, `{"Domain":"*.example.com"}`); status != http.StatusOK || body != "" {
		t.Errorf("delegated zone: got %d %q, want 200 without a body", status, body)
	}

	if status, _, body := call(t, s, "POST", admin, `{"delegated":false}`); status != http.StatusNoContent {
		t.Fatalf("admin switch off: got %d %q, want 204", status, body)
	}
	refused("switched off again")
}

func TestAdminSetDelegated_Errors(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	id := s.AddZone("example.com")
	for _, tt := range []struct {
		zone, body string
		want       int
	}{
		{"abc", `{"delegated":true}`, http.StatusBadRequest},
		{fmt.Sprint(id), `{`, http.StatusBadRequest},
		{"999", `{"delegated":true}`, http.StatusNotFound},
	} {
		if status, _, body := call(t, s, "POST", "/admin/zones/"+tt.zone+"/delegated", tt.body); status != tt.want {
			t.Errorf("zone %s, body %s: got %d %q, want %d", tt.zone, tt.body, status, body, tt.want)
		}
	}
}

func TestMeasured_UnknownRecord(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	path := fmt.Sprintf("/dnszone/%d/records/9999", s.AddZone("example.com"))

	// Measured for the delete (API probe); the update is assumed to be the same.
	const want = `{"ErrorKey":"dnszone.record.not_found","Field":"RecordId","Message":"The requested DNS zone record was not found"}`
	for method, req := range map[string]string{"DELETE": "", "POST": `{"Type":3,"Name":"a","Value":"b"}`} {
		if status, _, body := call(t, s, method, path, req); status != http.StatusNotFound || body != want {
			t.Errorf("%s: got %d %q, want 404 %q", method, status, body, want)
		}
	}
}

// probeZone is what bunny.net exported for the zone of the API probe (run
// 51851638320), which has one record of every type the probe can add. The
// zone's name is replaced by example.com. The zone has a Redirect record too,
// which bunny.net leaves out.
const probeZone = ";A records\r\na.example.com.\tIN\t5m\tA\t192.0.2.10\t\r\n\r\n" +
	";AAAA records\r\naaaa.example.com.\tIN\t5m\tAAAA\t2001:db8::10\t\r\n\r\n" +
	";CNAME records\r\ncname.example.com.\tIN\t5m\tCNAME\ttarget.example.com.\t\r\n\r\n" +
	";TXT records\r\n_acme-challenge.example.com.\tIN\t2m\tTXT\t\"probe-txt-updated\"\t\r\n\r\n" +
	";MX records\r\nmx.example.com.\tIN\t5m\tMX\t10\tmail.example.com.\t\r\n\r\n" +
	";SRV records\r\n_sip._tcp.example.com.\tIN\t5m\tSRV\t10\t5\t5060\tsip.example.com.\t\r\n\r\n" +
	";CAA records\r\ncaa.example.com.\tIN\t5m\tCAA\t0\tissue\t\"letsencrypt.org\"\t\r\n\r\n" +
	";PTR records\r\nptr.example.com.\tIN\t5m\tPTR\thost.example.com.\t\r\n\r\n" +
	";NS records\r\nsub.example.com.\tIN\t5m\tNS\tns1.example.com.\t\r\n\r\n" +
	";TLSA records\r\n_443._tcp.example.com.\tIN\t5m\tTLSA\t3\t1\t1\tabababababababababababababababababababababababababababababababab\t\r\n\r\n"

// probeRecords are the records of that zone, with the TXT
// record as the probe updated it.
func probeRecords() []Record {
	return []Record{
		{Type: 0, Name: "a", Value: "192.0.2.10", TTL: 300},
		{Type: 1, Name: "aaaa", Value: "2001:db8::10", TTL: 300},
		{Type: 2, Name: "cname", Value: "target.example.com", TTL: 300},
		{Type: 3, Name: "_acme-challenge", Value: "probe-txt-updated", TTL: 120},
		{Type: 4, Name: "mx", Value: "mail.example.com", TTL: 300, Priority: 10},
		{Type: 5, Name: "redirect", Value: "https://example.com/", TTL: 300},
		{Type: 8, Name: "_sip._tcp", Value: "sip.example.com", TTL: 300, Priority: 10, Weight: 5, Port: 5060},
		{Type: 9, Name: "caa", Value: "letsencrypt.org", TTL: 300, Tag: "issue"},
		{Type: 10, Name: "ptr", Value: "host.example.com", TTL: 300},
		{Type: 12, Name: "sub", Value: "ns1.example.com", TTL: 300},
		{Type: 15, Name: "_443._tcp", Value: "3 1 1 " + strings.Repeat("ab", 32), TTL: 300},
	}
}

func TestMeasured_Export(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()

	for _, tt := range []struct {
		name, domain   string
		records        []Record
		wantBody, file string
	}{
		{"one A record", "example.com", []Record{{Type: 0, Name: "www", Value: "192.168.1.100", TTL: 300}},
			";A records\r\nwww.example.com.\tIN\t5m\tA\t192.168.1.100\t\r\n\r\n", "zone_file_example_com.bind"},
		{"no records", "empty.example.com", nil, "", "zone_file_empty_example_com.bind"},
		{"every type", "example.com", probeRecords(), probeZone, "zone_file_example_com.bind"},
	} {
		id := s.AddZoneWithRecords(tt.domain, tt.records)
		status, h, body := call(t, s, "GET", fmt.Sprintf("/dnszone/%d/export", id), "")
		if status != http.StatusOK || body != tt.wantBody {
			t.Errorf("%s: got %d %q, want 200 %q", tt.name, status, body, tt.wantBody)
		}
		for name, want := range map[string]string{
			"Content-Type":        "text/plain",
			"Content-Disposition": "attachment; filename=" + tt.file,
			"X-Filename":          tt.file,
		} {
			if got := h.Get(name); got != want {
				t.Errorf("%s: header %s: got %q, want %q", tt.name, name, got, want)
			}
		}
	}
}

// Not in the recordings. The first two follow the example in
// .claude/dev/E2E_TEST_COVERAGE_ANALYSIS.md, the others are assumed.
func TestExport_NotRecorded(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	for _, tt := range []struct {
		name    string
		records []Record
		want    string
	}{
		{"several records of a type share a block",
			[]Record{{Type: 0, Name: "a", Value: "192.0.2.1", TTL: 300}, {Type: 0, Name: "b", Value: "192.0.2.2", TTL: 300}},
			";A records\r\na.example.com.\tIN\t5m\tA\t192.0.2.1\t\r\nb.example.com.\tIN\t5m\tA\t192.0.2.2\t\r\n\r\n"},
		{"a record on the zone itself",
			[]Record{{Type: 0, Name: "@", Value: "192.0.2.1", TTL: 300}},
			";A records\r\nexample.com.\tIN\t5m\tA\t192.0.2.1\t\r\n\r\n"},
		{"a TTL that is not whole minutes",
			[]Record{{Type: 0, Name: "a", Value: "192.0.2.1", TTL: 90}},
			";A records\r\na.example.com.\tIN\t90\tA\t192.0.2.1\t\r\n\r\n"},
		{"SVCB: the value as it is",
			[]Record{{Type: 13, Name: "_svc", Value: "1 svc.example.com alpn=h2", TTL: 300}},
			";SVCB records\r\n_svc.example.com.\tIN\t5m\tSVCB\t1 svc.example.com alpn=h2\t\r\n\r\n"},
		{"types that DNS does not have are left out",
			[]Record{{Type: 5, Name: "r", Value: "https://example.com/", TTL: 300}, {Type: 7, Name: "p", Value: "1", TTL: 300}, {Type: 11, Name: "s", Value: "2", TTL: 300}},
			""},
	} {
		id := s.AddZoneWithRecords("example.com", tt.records)
		if _, _, body := call(t, s, "GET", fmt.Sprintf("/dnszone/%d/export", id), ""); body != tt.want {
			t.Errorf("%s: got %q, want %q", tt.name, body, tt.want)
		}
	}
}

// importInto imports a zone file into a new zone example.com and returns the
// records without their IDs and defaults.
func importInto(t *testing.T, s *Server, file string, wantFailed int) (int64, []addRecordRequestInput) {
	t.Helper()
	id := s.AddZone("example.com")
	status, _, body := call(t, s, "POST", fmt.Sprintf("/dnszone/%d/import", id), file)
	records := s.GetZone(id).Records
	got := make([]addRecordRequestInput, 0, len(records))
	for _, r := range records {
		got = append(got, addRecordRequestInput{Type: r.Type, Name: r.Name, Value: r.Value, TTL: r.TTL,
			Priority: r.Priority, Weight: r.Weight, Port: r.Port, Flags: r.Flags, Tag: r.Tag})
	}
	want := fmt.Sprintf(`{"RecordsSuccessful":%d,"RecordsFailed":%d,"RecordsSkipped":0}`, len(got), wantFailed)
	if status != http.StatusOK || body != want {
		t.Errorf("import of %q: got %d %s, want 200 %s", file, status, body, want)
	}
	return id, got
}

// Measured in CI run 51858283828 (issue #505).
func TestMeasured_ImportOnTheZoneItself(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	_, got := importInto(t, s, "example.com. 300 IN A 1.2.3.4\nexample.com. 300 IN TXT \"hello world\"", 0)
	want := []addRecordRequestInput{{Type: 0, Value: "1.2.3.4", TTL: 300}, {Type: 3, Value: "hello world", TTL: 300}}
	if !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestImport_OwnExport(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	id, got := importInto(t, s, probeZone, 0)
	var want []addRecordRequestInput
	for _, r := range probeRecords() {
		if r.Type != 5 { // not in the export
			want = append(want, addRecordRequestInput{Type: r.Type, Name: r.Name, Value: r.Value, TTL: r.TTL,
				Priority: r.Priority, Weight: r.Weight, Port: r.Port, Flags: r.Flags, Tag: r.Tag})
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if _, _, body := call(t, s, "GET", fmt.Sprintf("/dnszone/%d/export", id), ""); body != probeZone {
		t.Errorf("exported again: got %q, want %q", body, probeZone)
	}
}

// How bunny.net reads these lines is not measured: it is what the mock assumes.
func TestImport_NotMeasured(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	for _, tt := range []struct {
		line string
		want addRecordRequestInput
	}{
		{"www.example.com. 300 IN A 192.0.2.1", addRecordRequestInput{Name: "www", Value: "192.0.2.1", TTL: 300}},
		{"www 300 IN A 192.0.2.1", addRecordRequestInput{Name: "www", Value: "192.0.2.1", TTL: 300}},
		{"www IN 300 A 192.0.2.1", addRecordRequestInput{Name: "www", Value: "192.0.2.1", TTL: 300}},
		{"example.com 300 IN A 192.0.2.1", addRecordRequestInput{Value: "192.0.2.1", TTL: 300}},
		{"@ 300 IN A 192.0.2.1", addRecordRequestInput{Value: "192.0.2.1", TTL: 300}},
		{"www.other.org. 300 IN A 192.0.2.1", addRecordRequestInput{Name: "www.other.org", Value: "192.0.2.1", TTL: 300}},
		{"notexample.com. 300 IN A 192.0.2.1", addRecordRequestInput{Name: "notexample.com", Value: "192.0.2.1", TTL: 300}},
		{`t 300 IN TXT "two  spaces; and more"`, addRecordRequestInput{Type: 3, Name: "t", Value: "two  spaces; and more", TTL: 300}},
		{`t 300 IN TXT "one" "two"`, addRecordRequestInput{Type: 3, Name: "t", Value: "onetwo", TTL: 300}},
		{`t 300 IN TXT plain`, addRecordRequestInput{Type: 3, Name: "t", Value: "plain", TTL: 300}},
		{"s 300 IN SVCB 1 svc.example.com alpn=h2", addRecordRequestInput{Type: 13, Name: "s", Value: "1 svc.example.com alpn=h2", TTL: 300}},
	} {
		if _, got := importInto(t, s, tt.line, 0); !slices.Equal(got, []addRecordRequestInput{tt.want}) {
			t.Errorf("%s: got %+v, want %+v", tt.line, got, tt.want)
		}
	}
	for _, line := range []string{
		"www 300 IN A",
		"www soon IN A 192.0.2.1",
		"www -1 IN A 192.0.2.1",
		"www 99999999m IN A 192.0.2.1",
		"www 300 CH A 192.0.2.1",
		"www 300 IN NOSUCHTYPE x",
		"www 300 IN MX mail.example.com.",
		"www 300 IN MX first mail.example.com.",
		"www 300 IN SRV 10 5 sip.example.com.",
		"www 300 IN SRV 10 5 port sip.example.com.",
		`www 300 IN CAA issue "letsencrypt.org"`,
		`www 300 IN CAA none issue "letsencrypt.org"`,
	} {
		importInto(t, s, line, 1)
	}
}

func TestMeasured_ApexNameIsEmpty(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	id := s.AddZone("example.com")
	records := fmt.Sprintf("/dnszone/%d/records", id)
	const caa = `{"Type":9,"Name":"@","Value":"letsencrypt.org","Tag":"issue"}`

	status, _, body := call(t, s, "PUT", records, caa)
	var rec Record
	if err := json.Unmarshal([]byte(body), &rec); err != nil || status != http.StatusCreated {
		t.Fatalf("add: got %d %q (%v)", status, body, err)
	}
	if rec.Name != "" {
		t.Errorf("answer to the add: got name %q, want an empty name", rec.Name)
	}
	if got := s.GetZone(id).Records[0].Name; got != "" {
		t.Errorf("stored: got name %q, want an empty name", got)
	}

	if status, _, body = call(t, s, "POST", fmt.Sprintf("%s/%d", records, rec.ID), caa); status != http.StatusNoContent {
		t.Fatalf("update: got %d %q", status, body)
	}
	if got := s.GetZone(id).Records[0].Name; got != "" {
		t.Errorf("after an update: got name %q, want an empty name", got)
	}

	// Seeded by a test: a zone never has a record named "@".
	seeded := s.AddZoneWithRecords("seeded.example", []Record{{Type: 0, Name: "@", Value: "192.0.2.1"}})
	if got := s.GetZone(seeded).Records[0].Name; got != "" {
		t.Errorf("AddZoneWithRecords: got name %q, want an empty name", got)
	}
}

// recordNames returns the names of the records in their order.
func recordNames(records []Record) []string {
	out := make([]string, 0, len(records))
	for _, r := range records {
		out = append(out, r.Name)
	}
	return out
}

// checkRecordOrder checks the names in every answer that lists the records of a zone.
func checkRecordOrder(t *testing.T, s *Server, zone int64, want ...string) {
	t.Helper()
	var list struct{ Items []Record }
	var get struct{ Records []Record }
	var zones struct {
		Items []struct {
			ID      int64 `json:"Id"`
			Records []Record
		}
	}
	for path, v := range map[string]any{
		fmt.Sprintf("/dnszone/%d/records", zone): &list,
		fmt.Sprintf("/dnszone/%d", zone):         &get,
		"/dnszone":                               &zones,
	} {
		if _, _, body := call(t, s, "GET", path, ""); json.Unmarshal([]byte(body), v) != nil {
			t.Fatalf("GET %s: no JSON: %q", path, body)
		}
	}
	if got := recordNames(list.Items); !slices.Equal(got, want) {
		t.Errorf("record list: got %q, want %q", got, want)
	}
	if got := recordNames(get.Records); !slices.Equal(got, want) {
		t.Errorf("zone: got %q, want %q", got, want)
	}
	for _, z := range zones.Items {
		if got := recordNames(z.Records); z.ID == zone && !slices.Equal(got, want) {
			t.Errorf("zone list: got %q, want %q", got, want)
		}
	}
}

// Measured: sorted by type, and by name within a type (CI runs 51879940128 and
// 51881562339: an A record "geolocation" comes before "latency", which was
// added first). The records here are created in the opposite order.
func TestMeasured_RecordOrder(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()

	// Added one by one through the API and the admin route, all at once by a
	// test, and by an import.
	added := s.AddZone("added.example")
	for _, rec := range []string{
		`{"Type":3,"Name":"_acme1","Value":"v"}`,
		`{"Type":0,"Name":"www1","Value":"192.0.2.1"}`,
		`{"Type":3,"Name":"_acme0","Value":"v"}`,
		`{"Type":0,"Name":"www0","Value":"192.0.2.1"}`,
	} {
		if status, _, body := call(t, s, "PUT", fmt.Sprintf("/dnszone/%d/records", added), rec); status != http.StatusCreated {
			t.Fatalf("add %s: got %d %q", rec, status, body)
		}
	}
	given := []Record{{Type: 3, Name: "_acme1"}, {Type: 0, Name: "www1"}, {Type: 3, Name: "_acme0"}, {Type: 0, Name: "www0"}}
	seeded := s.AddZoneWithRecords("seeded.example", given)
	if given[0].Name != "_acme1" || given[0].ID == 0 {
		t.Errorf("the caller's records must keep their order and get their IDs, got %+v", given[0])
	}
	byAdmin := s.AddZone("admin.example")
	for _, rec := range given {
		body := fmt.Sprintf(`{"Type":%d,"Name":%q,"Value":"v"}`, rec.Type, rec.Name)
		if status, _, answer := call(t, s, "POST", fmt.Sprintf("/admin/zones/%d/records", byAdmin), body); status != http.StatusCreated {
			t.Fatalf("admin add %s: got %d %q", body, status, answer)
		}
	}
	imported, _ := importInto(t, s, "_acme1 300 IN TXT v\nwww1 300 IN A 192.0.2.1\n_acme0 300 IN TXT v\nwww0 300 IN A 192.0.2.1", 0)

	for _, zone := range []int64{added, seeded, byAdmin, imported} {
		checkRecordOrder(t, s, zone, "www0", "www1", "_acme0", "_acme1")
	}
}

// TestMeasured_UpdateKeepsName: an update cannot change the name of a record.
// It is answered with 204 also for an invalid name, and changes the rest (CI
// run 51922731871).
func TestMeasured_UpdateKeepsName(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	records := []Record{{Type: 3, Name: "a", Value: "a"}, {Type: 3, Name: "b", Value: "b"}}
	zone := s.AddZoneWithRecords("example.com", records)
	for _, name := range []string{"z", "@", "", "a..b", "a.example.com"} {
		body := fmt.Sprintf(`{"Name":%q,"Value":%q}`, name, "for "+name)
		if status, _, answer := call(t, s, "POST", fmt.Sprintf("/dnszone/%d/records/%d", zone, records[0].ID), body); status != http.StatusNoContent {
			t.Errorf("%s: got %d %q", body, status, answer)
		}
		if got := s.GetZone(zone).Records[0]; got.ID != records[0].ID || got.Name != "a" || got.Value != "for "+name {
			t.Errorf("after %s: %+v, want the old name and the new value", body, got)
		}
	}
}

// CI runs 51922731871 and 51928068420.
func TestMeasured_InvalidName(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	path := fmt.Sprintf("/dnszone/%d/records", s.AddZone("example.com"))
	if status, _, body := call(t, s, "PUT", path, `{"Type":3,"Name":"a..b","Value":"v"}`); status != http.StatusBadRequest ||
		body != `{"ErrorKey":"validation_error","Field":"Name","Message":"The domain name is not valid\r"}` {
		t.Errorf("got %d %q, want 400", status, body)
	}
}

const cnameRefused = `{"ErrorKey":"validation_error","Field":"Value","Message":"The record with the same name already exists.\r"}`

// A CNAME and another record with the same name (CI run 51936440710, issue
// #553). The refused record is not stored.
func TestMeasured_CNAMEConflict(t *testing.T) {
	t.Parallel()
	const a, cname, txt, ns = 0, 2, 3, 12
	type row struct {
		new, existing int
		newName, name string
		conflict      bool
	}
	rows := []row{
		{cname, 4, "@", "", false}, // MX for the zone itself
	}
	for _, existing := range []int{a, 1, txt, 4, 8, 9, ns} {
		rows = append(rows, row{cname, existing, "n", "n", true})
	}
	for _, added := range []int{a, txt, ns} {
		rows = append(rows, row{added, cname, "n", "n", true}, row{added, cname, "below.n", "n", false})
		for _, existing := range []int{a, 1, txt, 4, 8, 9, ns} {
			if existing != added {
				rows = append(rows, row{added, existing, "n", "n", false})
			}
		}
	}
	for _, r := range rows {
		s := New()
		zone := s.AddZoneWithRecords("example.com", []Record{{Type: r.existing, Name: r.name, Value: "old"}})
		status, _, body := call(t, s, "PUT", fmt.Sprintf("/dnszone/%d/records", zone), fmt.Sprintf(`{"Type":%d,"Name":%q,"Value":"new"}`, r.new, r.newName))
		stored := len(s.GetZone(zone).Records)
		s.Close()
		if r.conflict && (status != http.StatusBadRequest || body != cnameRefused || stored != 1) {
			t.Errorf("%+v: got %d %q and %d records, want 400 %q and only the old one", r, status, body, stored, cnameRefused)
		}
		if !r.conflict && (status != http.StatusCreated || stored != 2) {
			t.Errorf("%+v: got %d %q and %d records, want 201 and both", r, status, body, stored)
		}
	}
}

// The same with a second CNAME, capitals, disabled records and the zone itself
// (CI run 51938192277). Both records are added through the API.
func TestMeasured_CNAMEConflictMore(t *testing.T) {
	t.Parallel()
	const (
		txt, txtOff              = `{"Type":3,"Name":"n","Value":"v"}`, `{"Type":3,"Name":"n","Value":"v","Disabled":true}`
		cname, cnameUp, cnameOff = `{"Type":2,"Name":"n","Value":"v"}`, `{"Type":2,"Name":"N","Value":"v"}`, `{"Type":2,"Name":"n","Value":"v","Disabled":true}`
		cname2                   = `{"Type":2,"Name":"n","Value":"w"}`
		zoneA, zoneTXT           = `{"Type":0,"Name":"@","Value":"v"}`, `{"Type":3,"Name":"@","Value":"v"}`
		zoneCNAME, zoneCNAME2    = `{"Type":2,"Name":"@","Value":"v"}`, `{"Type":2,"Name":"@","Value":"w"}`
	)
	for _, tc := range []struct {
		existing, added string
		conflict        bool
	}{
		{cname, cname, false}, {cname, cname2, false},
		{txt, cnameUp, true}, {cnameUp, txt, true},
		{txtOff, cname, true}, {txt, cnameOff, true}, {cnameOff, txt, true}, {cname, txtOff, true},
		{zoneA, zoneCNAME, false}, {zoneTXT, zoneCNAME, false}, {zoneCNAME, zoneA, false}, {zoneCNAME, zoneTXT, false}, {zoneCNAME, zoneCNAME2, false},
	} {
		s := New()
		zone := s.AddZone("example.com")
		path := fmt.Sprintf("/dnszone/%d/records", zone)
		first, _, _ := call(t, s, "PUT", path, tc.existing)
		status, _, body := call(t, s, "PUT", path, tc.added)
		wantStatus, wantStored := http.StatusCreated, 2
		if tc.conflict {
			wantStatus, wantStored = http.StatusBadRequest, 1
		}
		stored := len(s.GetZone(zone).Records)
		s.Close()
		if first != http.StatusCreated || status != wantStatus || stored != wantStored || tc.conflict && body != cnameRefused {
			t.Errorf("%s after %s: got %d (first %d) %q and %d records, want %d and %d", tc.added, tc.existing, status, first, body, stored, wantStatus, wantStored)
		}
	}
}

// The order of names within a type (CI run 51928068420, a zone that begins with
// a digit). For a zone that begins with a letter, it follows from the rule that
// fits that list, see sortRecords.
func TestMeasured_NameOrder(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	names := []string{"_under.score", "xn--bcher-kva", "upper-case", "update-me", "space", "plain", "mid.*.star", "inside", "full", "full-upper", "full-dot",
		"dot", "b\u00fccher", "a.b.c", "", "", "*.wild", "*"}
	for domain, want := range map[string][]string{
		"1.example": {"*", "*.wild", "", "", "a.b.c", "b\u00fccher", "dot", "full-dot", "full-upper", "full", "inside", "mid.*.star", "plain", "space",
			"update-me", "upper-case", "xn--bcher-kva", "_under.score"},
		"example.com": {"*", "*.wild", "a.b.c", "b\u00fccher", "dot", "", "", "full-dot", "full-upper", "full", "inside", "mid.*.star", "plain", "space",
			"update-me", "upper-case", "xn--bcher-kva", "_under.score"},
	} {
		records := make([]Record, len(names))
		for i, name := range names {
			records[i] = Record{Type: 3, Name: name}
		}
		checkRecordOrder(t, s, s.AddZoneWithRecords(domain, records), want...)
	}
}

// Equal names keep the order of creation (CI run 51928068420, two records for
// the zone itself).
func TestMeasured_EqualNames(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	seeded := s.AddZoneWithRecords("seeded.example", []Record{
		{Name: "a", Value: "192.0.2.2"}, {Name: "a", Value: "192.0.2.1"}, {Name: "@", Value: "192.0.2.3"}, {Name: "", Value: "192.0.2.0"},
	})
	checkRecordOrder(t, s, seeded, "a", "a", "", "")
	for i, want := range []string{"192.0.2.2", "192.0.2.1", "192.0.2.3", "192.0.2.0"} {
		if got := s.GetZone(seeded).Records[i].Value; got != want {
			t.Errorf("equal names, record %d: got %s, want %s: the order of creation", i, got, want)
		}
	}
}

func TestMeasured_StatisticsOfNewZone(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	id := s.AddZone("example.com")
	path := fmt.Sprintf("/dnszone/%d/statistics", id)

	status, _, body := call(t, s, "GET", path, "")
	want := `{"TotalQueriesServed":0,"QueriesServedChart":{},"NormalQueriesServedChart":{},"SmartQueriesServedChart":{},"QueriesByTypeChart":{}}`
	if status != http.StatusOK || body != want {
		t.Errorf("new zone: got %d %q, want 200 %q", status, body, want)
	}

	// A test that needs numbers sets them. What it leaves out stays empty.
	s.SetStatistics(id, ZoneStatistics{
		TotalQueriesServed: 3,
		QueriesByTypeChart: map[string]int64{"1": 2, "16": 1},
	})
	_, _, body = call(t, s, "GET", path, "")
	want = `{"TotalQueriesServed":3,"QueriesServedChart":{},"NormalQueriesServedChart":{},"SmartQueriesServedChart":{},"QueriesByTypeChart":{"1":2,"16":1}}`
	if body != want {
		t.Errorf("set by the test: got %q, want %q", body, want)
	}
	if s.SetStatistics(999, ZoneStatistics{}) {
		t.Error("setting statistics of an unknown zone must report that it does not exist")
	}
}

func TestMeasured_DNSSECSwitchedOff(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	path := fmt.Sprintf("/dnszone/%d/dnssec", s.AddZone("example.com"))

	const want = `{"Enabled":false,"DsRecord":null,"Digest":null,"DigestType":null,"Algorithm":0,"PublicKey":null,"KeyTag":0,"Flags":0,"DsConfigured":false}`
	call(t, s, "POST", path, "")
	if status, _, body := call(t, s, "DELETE", path, ""); status != http.StatusOK || body != want {
		t.Errorf("got %d %s, want 200 %s", status, body, want)
	}
}

// A scan answers with a job; its result is null until the scan is finished.
func TestMeasured_Scan(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	id := s.AddZone("example.com")
	result := fmt.Sprintf("/dnszone/%d/records/scan", id)
	const guid = `[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}`
	const moment = `\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,7})?\+00:00`
	trigger := func(body string) (jobID string) {
		t.Helper()
		status, _, answer := call(t, s, "POST", "/dnszone/records/scan", body)
		m := regexp.MustCompile(`^\{"JobId":"(` + guid + `)","Status":0\}$`).FindStringSubmatch(answer)
		if status != http.StatusOK || m == nil {
			t.Fatalf("trigger %s: got %d %s", body, status, answer)
		}
		return m[1]
	}
	poll := func(jobID, rest string) string {
		t.Helper()
		status, _, answer := call(t, s, "GET", result, "")
		want := fmt.Sprintf(`^\{"JobId":"%s","ZoneId":%d,"Domain":null,"AccountId":null,%s,"Error":null\}$`, jobID, id, rest)
		if status != http.StatusOK || !regexp.MustCompile(want).MatchString(answer) {
			t.Errorf("result: got %d %s, want %s", status, answer, want)
		}
		return answer
	}
	running := `"Status":1,"CreatedAt":"` + moment + `","CompletedAt":null,"Records":null`
	finished := `"Status":2,"CreatedAt":"` + moment + `","CompletedAt":"` + moment + `","Records":\[\]`

	// Capitals in the domain do not matter (assumed, not measured).
	first := trigger(`{"Domain":"Example.COM"}`)
	poll(first, running)
	done := poll(first, finished)
	if again := poll(first, finished); again != done {
		t.Errorf("a finished scan changed: %s, before %s", again, done)
	}

	// A new scan replaces the old one; one for a domain that is not in the
	// account also gets a job, but has no zone to show it.
	second := trigger(fmt.Sprintf(`{"ZoneId":%d}`, id))
	if other := trigger(`{"Domain":"unknown.example"}`); first == second || second == other {
		t.Errorf("job IDs are not unique: %s, %s, %s", first, second, other)
	}
	poll(second, running)
}

// These statuses come from the spec, the error bodies are assumptions.
func TestScan_Refused(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	id := s.AddZone("example.com")
	for _, tt := range []struct {
		name, method, path, body string
		want                     int
	}{
		{"zone and domain", "POST", "/dnszone/records/scan", fmt.Sprintf(`{"ZoneId":%d,"Domain":"example.com"}`, id), http.StatusBadRequest},
		{"no zone or domain", "POST", "/dnszone/records/scan", `{}`, http.StatusBadRequest},
		{"unknown zone", "POST", "/dnszone/records/scan", `{"ZoneId":999}`, http.StatusNotFound},
		// Last: also none of the refused requests above started a scan.
		{"result without a scan", "GET", fmt.Sprintf("/dnszone/%d/records/scan", id), "", http.StatusNotFound},
	} {
		if status, _, body := call(t, s, tt.method, tt.path, tt.body); status != tt.want {
			t.Errorf("%s: got %d %s, want %d", tt.name, status, body, tt.want)
		}
	}
}

// What a scan finds has the fields and the record types of the spec's
// DnsZoneDiscoveredRecordModel.
func TestScan_DiscoveredRecords(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	id := s.AddZoneWithRecords("example.com", []Record{
		{Type: 0, Value: "192.0.2.1", TTL: 300},
		{Type: 4, Name: "www", Value: "mail.example.com", TTL: 300, Priority: 10},
		{Type: 5, Name: "old", Value: "https://example.com/", TTL: 300}, // Redirect: not a DNS record
		{Type: 8, Name: "_sip._tcp", Value: "sip.example.com", TTL: 300, Weight: 5, Port: 5060},
	})
	call(t, s, "POST", "/dnszone/records/scan", `{"Domain":"example.com"}`)
	path := fmt.Sprintf("/dnszone/%d/records/scan", id)
	call(t, s, "GET", path, "")
	_, _, body := call(t, s, "GET", path, "")
	const want = `"Records":[` +
		`{"Name":"@","Type":0,"Ttl":300,"Value":"192.0.2.1","Priority":null,"Weight":null,"Port":null,"IsProxied":false},` +
		`{"Name":"www","Type":4,"Ttl":300,"Value":"mail.example.com","Priority":10,"Weight":null,"Port":null,"IsProxied":false},` +
		`{"Name":"_sip._tcp","Type":8,"Ttl":300,"Value":"sip.example.com","Priority":0,"Weight":5,"Port":5060,"IsProxied":false}]`
	if !strings.Contains(body, want) {
		t.Errorf("got %s\nwant %s", body, want)
	}
}
