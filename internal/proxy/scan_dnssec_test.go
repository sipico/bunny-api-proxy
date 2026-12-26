package proxy

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
)

// throughProxy sends a request through the handlers to an upstream that
// answers 200 with the given headers and body.
func throughProxy(t *testing.T, method, path, reqBody string, upstreamHeader map[string]string, upstreamBody string) *httptest.ResponseRecorder {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for k, v := range upstreamHeader {
			w.Header().Set(k, v)
		}
		_, _ = io.WriteString(w, upstreamBody)
	}))
	defer upstream.Close()

	h := NewHandler(bunny.NewClient("test-key", bunny.WithBaseURL(upstream.URL)), slog.New(slog.DiscardHandler))
	r := chi.NewRouter()
	r.Post("/dnszone/records/scan", h.HandleTriggerScan)
	r.Get("/dnszone/{zoneID}/records/scan", h.HandleGetScanResult)
	r.Post("/dnszone/{zoneID}/dnssec", h.HandleEnableDNSSEC)
	r.Delete("/dnszone/{zoneID}/dnssec", h.HandleDisableDNSSEC)
	r.Get("/dnszone/{zoneID}/export", h.HandleExportRecords)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(reqBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("got %d %s, want 200", w.Code, w.Body)
	}
	return w
}

// The answers for scans and DNSSEC reach the client with every field and with
// null as null. Unless a case says otherwise, bunny.net sent these answers in
// the E2E tests of CI run 51854756089 (issue #499).
func TestScanAndDNSSECAnswersPassUnchanged(t *testing.T) {
	t.Parallel()
	const scan = "/dnszone/1134660/records/scan"
	for _, tt := range []struct{ name, method, path, reqBody, answer string }{
		{"scan triggered", "POST", "/dnszone/records/scan", `{"Domain":"example.com"}`,
			`{"JobId":"4576d62d-7370-4c02-9981-d30d87be818a","Status":0}`},
		{"scan running", "GET", scan, "",
			`{"JobId":"bd95473a-f893-4350-8576-70ec86669295","ZoneId":1134660,"Domain":null,"AccountId":null,"Status":1,"CreatedAt":"2026-12-25T22:10:46.2927635+00:00","CompletedAt":null,"Records":null,"Error":null}`},
		{"scan finished, nothing found", "GET", scan, "",
			`{"JobId":"bd95473a-f893-4350-8576-70ec86669295","ZoneId":1134660,"Domain":null,"AccountId":null,"Status":2,"CreatedAt":"2026-12-25T22:10:46.2927635+00:00","CompletedAt":"2026-12-25T22:10:47.7509234+00:00","Records":[],"Error":null}`},
		// Not measured, made from the spec.
		{"scan finished, records found", "GET", scan, "",
			`{"JobId":"bd95473a-f893-4350-8576-70ec86669295","ZoneId":null,"Domain":"example.com","AccountId":"a1","Status":2,"CreatedAt":"2026-12-25T22:10:46.2927635+00:00","CompletedAt":"2026-12-25T22:10:47.7509234+00:00","Records":[` +
				`{"Name":"_sip._tcp","Type":8,"Ttl":300,"Value":"sip.example.com","Priority":0,"Weight":5,"Port":5060,"IsProxied":true},` +
				`{"Name":null,"Type":null,"Ttl":null,"Value":null,"Priority":null,"Weight":null,"Port":null,"IsProxied":false}],"Error":null}`},
		// Not measured, made from the spec.
		{"scan failed", "GET", scan, "",
			`{"JobId":"bd95473a-f893-4350-8576-70ec86669295","ZoneId":1134660,"Domain":null,"AccountId":null,"Status":3,"CreatedAt":"2026-12-25T22:10:46.2927635+00:00","CompletedAt":"2026-12-25T22:10:47.7509234+00:00","Records":null,"Error":"the name servers did not answer"}`},
		{"DNSSEC on", "POST", "/dnszone/1/dnssec", "",
			`{"Enabled":true,"DsRecord":"example.com. 3600 IN DS 49511 13 2 109AE523","Digest":"109AE523","DigestType":"SHA256 (2)","Algorithm":13,"PublicKey":"KnhZ3yPO+g==","KeyTag":49511,"Flags":257,"DsConfigured":false}`},
		{"DNSSEC off", "DELETE", "/dnszone/1/dnssec", "",
			`{"Enabled":false,"DsRecord":null,"Digest":null,"DigestType":null,"Algorithm":0,"PublicKey":null,"KeyTag":0,"Flags":0,"DsConfigured":false}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w := throughProxy(t, tt.method, tt.path, tt.reqBody, map[string]string{"Content-Type": "application/json"}, tt.answer)
			var got, want any
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tt.answer), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("client got  %s\nbunny.net sent %s", w.Body, tt.answer)
			}
		})
	}
}

// An export has a file name for the client, but only when bunny.net's header
// is a plain attachment header. No other header of bunny.net is passed on.
func TestExportFileName(t *testing.T) {
	t.Parallel()
	const measured = "attachment; filename=zone_file_example_com.bind"
	for _, tt := range []struct{ name, sent, want string }{
		{"as measured", measured, measured},
		{"none", "", ""},
		{"not an attachment", "inline; filename=a.bind", ""},
		{"no file name", "attachment", ""},
		{"path in the name", `attachment; filename="../a.bind"`, ""},
		{"Windows path in the name", `attachment; filename="..\\a.bind"`, ""},
		{"malformed", "attachment; filename=a b; =", ""},
		{"parent directory", `attachment; filename=".."`, ""},
		{"line break in the name", "attachment; filename*=UTF-8''a%0D%0Ab.bind", ""},
		{"second name that Go cannot decode", "attachment; filename=ok.bind; filename*=ISO-8859-1''..%2Fevil", "attachment; filename=ok.bind"},
		{"other parameters", "attachment; filename=ok.bind; size=3", "attachment; filename=ok.bind"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w := throughProxy(t, "GET", "/dnszone/1/export", "",
				map[string]string{"Content-Disposition": tt.sent, "Set-Cookie": "a=b"}, ";A records\r\n")
			if got := w.Header().Get("Content-Disposition"); got != tt.want {
				t.Errorf("Content-Disposition = %q, want %q", got, tt.want)
			}
			if got := w.Header().Get("Set-Cookie"); got != "" {
				t.Errorf("Set-Cookie = %q was passed on", got)
			}
			if got := w.Body.String(); got != ";A records\r\n" {
				t.Errorf("body = %q", got)
			}
		})
	}
}
