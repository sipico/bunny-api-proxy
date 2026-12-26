package main

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
)

// An extra safety measure: the proxy's bunny.net key is in no answer and not
// in the log, also if bunny.net, or a gateway in front of it, repeats the
// request with its AccessKey header. There is no sign that bunny.net does so.

// escaped writes every character of an ASCII text as a JSON escape.
func escaped(s string) string {
	var b strings.Builder
	for _, r := range s {
		fmt.Fprintf(&b, `\u%04x`, r)
	}
	return b.String()
}

// repeatKey answers with body, in which KEY is the AccessKey of the request
// as change writes it, and repeats the key in headers too.
func repeatKey(w http.ResponseWriter, r *http.Request, status int, body string, change func(string) string) {
	key := r.Header.Get("AccessKey")
	for _, name := range []string{"AccessKey", "X-Debug", "Retry-After", "WWW-Authenticate"} {
		w.Header().Set(name, key)
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, strings.ReplaceAll(body, "KEY", change(key)))
}

// checkNoKey fails if the upstream key is in the answer, its headers or the log.
func checkNoKey(t *testing.T, name, text string) {
	t.Helper()
	if strings.Contains(strings.ToLower(text), "timeout-master-key") {
		t.Errorf("%s: the bunny.net key is in the answer or the log: %s", name, text)
	}
}

func TestUpstreamRepeatsKeyInError(t *testing.T) {
	same := func(s string) string { return s }
	texts := []struct {
		name, body string
		change     func(string) string
		want       string // the text that is passed on; empty if there is none
	}{
		{"in the message", `{"ErrorKey":"x","Message":"Bad request. AccessKey: KEY, Accept: */*. Again:KEY"}`, same,
			`Bad request. AccessKey: [REDACTED], Accept: */*. Again:[REDACTED]`},
		{"only the key", `{"Message":"KEY"}`, same, `[REDACTED]`},
		{"in capitals", `{"Message":"ACCESS-ID=KEY!"}`, strings.ToUpper, `ACCESS-ID=[REDACTED]!`},
		{"escaped", `{"Message":"key: KEY."}`, escaped, `key: [REDACTED].`},
		{"in the error key", `{"ErrorKey":"a KEY b","Message":"Invalid value."}`, same, `Invalid value.`},
		{"in the field", `{"ErrorKey":"x","Field":"a KEY b","Message":"Invalid value."}`, same, `Invalid value.`},
		{"without a message", `{"ErrorKey":"a KEY b","Field":"KEY"}`, same, ""},
		{"not JSON", `<html>AccessKey: KEY</html>`, same, ""},
		{"normal text", `{"ErrorKey":"validation","Field":"Value","Message":"A TXT value can be a maximum of 4000 ASCII characters."}`, same,
			`A TXT value can be a maximum of 4000 ASCII characters.`},
	}
	const zone = "/dnszone/1"
	requests := []struct {
		method, path, body string
		scoped             bool // a scoped token may do it too
	}{
		{http.MethodGet, "/dnszone", "", true},
		{http.MethodGet, zone, "", true},
		{http.MethodGet, zone + "/records", "", true},
		{http.MethodPut, zone + "/records", recordBody, true},
		{http.MethodPost, zone + "/records", recordBody, true},
		{http.MethodPost, zone + "/records/10", recordBody, true},
		{http.MethodDelete, zone + "/records/10", "", true},
		{http.MethodPost, "/dnszone", `{"Domain":"a.example"}`, false},
		{http.MethodPost, "/dnszone/checkavailability", `{"Name":"a.example"}`, false},
		{http.MethodPost, zone, `{"LoggingEnabled":true}`, false},
		{http.MethodDelete, zone, "", false},
		{http.MethodPost, zone + "/import", "a 300 IN A 192.0.2.1", false},
		{http.MethodGet, zone + "/export", "", false},
		{http.MethodPost, zone + "/dnssec", "", false},
		{http.MethodDelete, zone + "/dnssec", "", false},
		{http.MethodPost, zone + "/certificate/issue", `{"Domain":"*.a.example"}`, false},
		{http.MethodGet, zone + "/statistics", "", false},
		{http.MethodPost, "/dnszone/records/scan", `{"ZoneId":1}`, false},
		{http.MethodGet, zone + "/records/scan", "", false},
	}
	someStatuses := []int{400, 401, 403, 404, 409, 422, 429, 500}
	var allStatuses []int // for one request, because all requests share the code
	for status := 400; status <= 500; status++ {
		allStatuses = append(allStatuses, status)
	}
	for _, text := range texts {
		t.Run(text.name, func(t *testing.T) {
			logs := captureStdout(t)
			synctest.Test(t, func(t *testing.T) {
				var status int
				var lookup bool
				p := newTimeoutProxy(t, "info", func(w http.ResponseWriter, r *http.Request) {
					if lookup && r.Method == http.MethodGet { // the record that a scoped token changes
						_, _ = io.WriteString(w, `{"Id":1,"Records":[{"Id":10,"Type":3,"Name":"a","Value":"v"}]}`)
						return
					}
					repeatKey(w, r, status, text.body, text.change)
				})
				for _, req := range requests {
					for role, token := range map[string]string{roleAdmin: p.admin, roleScoped: p.scoped} {
						if role == roleScoped && !req.scoped {
							continue
						}
						statuses := someStatuses
						if req.method == http.MethodGet && req.path == zone {
							statuses = allStatuses
						}
						for _, status = range statuses {
							lookup = role == roleScoped && req.method != http.MethodGet
							name := fmt.Sprintf("%s: %s %s, HTTP %d", role, req.method, req.path, status)
							got, header, answer, err := p.doWithHeader(t, token, req.method, req.path, req.body)
							if err != nil {
								t.Fatalf("%s: %v", name, err)
							}
							checkNoKey(t, name, fmt.Sprint(answer, header))
							switch status {
							case 401, 403, 404, 429, 500: // these have a text of the proxy, 404 for most requests
								continue
							}
							if want := fmt.Sprintf(`{"error":%q}`, text.want); text.want != "" && (got != status || strings.TrimSpace(answer) != want) {
								t.Errorf("%s: answer %d %s, want %d %s", name, got, answer, status, want)
							}
						}
					}
				}
			})
			checkNoKey(t, "the log", logs())
		})
	}
}

// TestUpstreamRepeatsKeyInSuccess: the texts of a successful answer that are
// passed on and are not the owner's own data: the reason why a scan failed,
// and an exported zone file, which is bunny.net's body as it is.
func TestUpstreamRepeatsKeyInSuccess(t *testing.T) {
	for _, tc := range []struct{ path, body, want string }{
		{"/dnszone/1/records/scan", `{"JobId":"a","Status":3,"Error":"failed: AccessKey KEY refused"}`, `"Error":"failed: AccessKey [REDACTED] refused"`},
		{"/dnszone/1/records/scan", `{"JobId":"a","Status":3,"Error":"timeout"}`, `"Error":"timeout"`},
		{"/dnszone/1/records/scan", `{"JobId":"a","Status":2}`, `"Error":null`},
		{"/dnszone/1/export", "<html>\nAccessKey: KEY\r\n</html>", "<html>\nAccessKey: [REDACTED]\r\n</html>"},
		{"/dnszone/1/export", "; a.example\r\na 300 IN TXT \"key\"\n\xff", "; a.example\r\na 300 IN TXT \"key\"\n\xff"},
	} {
		logs := captureStdout(t)
		synctest.Test(t, func(t *testing.T) {
			p := newTimeoutProxy(t, "info", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Disposition", `attachment; filename="`+r.Header.Get("AccessKey")+`.txt"`)
				repeatKey(w, r, http.StatusOK, tc.body, strings.ToUpper)
			})
			status, header, answer, err := p.doWithHeader(t, p.admin, http.MethodGet, tc.path, "")
			if err != nil || status != http.StatusOK || !strings.Contains(answer, tc.want) {
				t.Errorf("%s: answer %d %q (error %v), want 200 with %q", tc.path, status, answer, err, tc.want)
			}
			checkNoKey(t, tc.path, fmt.Sprint(answer, header, logs()))
		})
	}
}

// TestUpstreamRepeatsKeyInZoneCheck: the admin API reads the zone of a new
// token at bunny.net and warns about it with a text of its own.
func TestUpstreamRepeatsKeyInZoneCheck(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 422, 429} {
		logs := captureStdout(t)
		synctest.Test(t, func(t *testing.T) {
			p := newTimeoutProxy(t, "info", func(w http.ResponseWriter, r *http.Request) {
				repeatKey(w, r, status, `{"ErrorKey":"KEY","Field":"KEY","Message":"AccessKey: KEY"}`, strings.ToUpper)
			})
			got, header, answer, err := p.doWithHeader(t, p.admin, http.MethodPost, "/admin/api/tokens",
				`{"name":"a","zones":[1],"actions":["list_records"],"record_types":["TXT"]}`)
			if err != nil || got != http.StatusCreated {
				t.Errorf("HTTP %d: answer %d %s (error %v), want 201", status, got, answer, err)
			}
			checkNoKey(t, fmt.Sprintf("HTTP %d", status), fmt.Sprint(answer, header, logs()))
		})
	}
}
