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

// The expected answers in this file were measured: they are what bunny.net
// answered in the E2E tests of CI run 51854756089 (issue #500).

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

func TestMeasured_Export(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	empty := s.AddZone("empty.example.com")
	one := s.AddZoneWithRecords("example.com", []Record{{Type: 0, Name: "www", Value: "192.168.1.100", TTL: 300}})

	for _, tt := range []struct {
		zone           int64
		wantBody, file string
	}{
		{one, ";A records\r\nwww.example.com.\tIN\t5m\tA\t192.168.1.100\t\r\n\r\n", "zone_file_example_com.bind"},
		{empty, "", "zone_file_empty_example_com.bind"},
	} {
		status, h, body := call(t, s, "GET", fmt.Sprintf("/dnszone/%d/export", tt.zone), "")
		if status != http.StatusOK || body != tt.wantBody {
			t.Errorf("%s: got %d %q, want 200 %q", tt.file, status, body, tt.wantBody)
		}
		for name, want := range map[string]string{
			"Content-Type":        "text/plain",
			"Content-Disposition": "attachment; filename=" + tt.file,
			"X-Filename":          tt.file,
		} {
			if got := h.Get(name); got != want {
				t.Errorf("%s: header %s: got %q, want %q", tt.file, name, got, want)
			}
		}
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
}

func TestMeasured_RecordOrder(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	want := []string{"www0", "www1", "_acme0", "_acme1"}

	// Added one by one through the API, and all at once by a test.
	added := s.AddZone("added.example")
	for _, rec := range []string{
		`{"Type":3,"Name":"_acme0","Value":"v"}`,
		`{"Type":0,"Name":"www0","Value":"192.0.2.1"}`,
		`{"Type":3,"Name":"_acme1","Value":"v"}`,
		`{"Type":0,"Name":"www1","Value":"192.0.2.1"}`,
	} {
		if status, _, body := call(t, s, "PUT", fmt.Sprintf("/dnszone/%d/records", added), rec); status != http.StatusCreated {
			t.Fatalf("add %s: got %d %q", rec, status, body)
		}
	}
	given := []Record{{Type: 3, Name: "_acme0"}, {Type: 0, Name: "www0"}, {Type: 3, Name: "_acme1"}, {Type: 0, Name: "www1"}}
	seeded := s.AddZoneWithRecords("seeded.example", given)
	if given[0].Name != "_acme0" || given[0].ID == 0 {
		t.Errorf("the caller's records must keep their order and get their IDs, got %+v", given[0])
	}

	names := func(records []Record) []string {
		out := make([]string, 0, len(records))
		for _, r := range records {
			out = append(out, r.Name)
		}
		return out
	}
	for _, zone := range []int64{added, seeded} {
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
		if got := names(list.Items); !slices.Equal(got, want) {
			t.Errorf("record list: got %v, want %v", got, want)
		}
		if got := names(get.Records); !slices.Equal(got, want) {
			t.Errorf("zone: got %v, want %v", got, want)
		}
		for _, z := range zones.Items {
			if got := names(z.Records); z.ID == zone && !slices.Equal(got, want) {
				t.Errorf("zone list: got %v, want %v", got, want)
			}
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
		QueriesByTypeChart: map[string]int64{"A": 3},
	})
	_, _, body = call(t, s, "GET", path, "")
	want = `{"TotalQueriesServed":3,"QueriesServedChart":{},"NormalQueriesServedChart":{},"SmartQueriesServedChart":{},"QueriesByTypeChart":{"A":3}}`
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

	// The spelling of the domain does not matter (assumed for the scan itself;
	// measured for the zone a scoped key needs, see scanZoneID).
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
