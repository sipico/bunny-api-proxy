package main

import (
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
)

// Answers that the proxy must not use: redirects and very large ones. The
// tests run the whole production stack, see upstream_timeout_test.go.

// TestUpstreamRedirect: the proxy sends its bunny.net key nowhere else, also
// when bunny.net (or a wrong BUNNY_API_URL) redirects. The client gets 502.
// The target of the redirect is not in the answer and not in the log.
func TestUpstreamRedirect(t *testing.T) {
	const record = "/dnszone/1/records/10"
	for name, tc := range map[string]struct {
		status   int
		location string
		body     string
	}{
		"other host": {status: http.StatusFound, location: "http://other.example/redirect-target"},
		"same host":  {status: http.StatusMovedPermanently, location: "/redirect-target"},
		// 307 and 308 repeat a change with its body.
		"temporary, other host": {status: http.StatusTemporaryRedirect, location: "http://other.example/redirect-target"},
		"permanent, same host":  {status: http.StatusPermanentRedirect, location: "http://bunny.example/redirect-target"},
		"see other":             {status: http.StatusSeeOther, location: "http://other.example/redirect-target"},
		"no target":             {status: http.StatusFound},
		// http.Client puts a target that it cannot read into its error.
		"broken target":     {status: http.StatusFound, location: "http://[redirect-target"},
		"multiple choices":  {status: http.StatusMultipleChoices, location: "/redirect-target"},
		"not modified":      {status: http.StatusNotModified},
		"with an error":     {status: http.StatusFound, body: `{"ErrorKey":"x","Message":"redirect-target"}`},
		"with a valid body": {status: http.StatusFound, body: `{"Id":1,"Domain":"redirect-target"}`},
	} {
		for _, level := range []string{"info", "debug"} {
			t.Run(name+" at "+level+" level", func(t *testing.T) {
				logs := captureStdout(t)
				synctest.Test(t, func(t *testing.T) {
					var mu sync.Mutex
					var requests []string
					p := newTimeoutProxy(t, level, func(w http.ResponseWriter, r *http.Request) {
						mu.Lock()
						defer mu.Unlock()
						requests = append(requests, fmt.Sprintf("%s %s%s key=%t", r.Method, r.Host, r.URL.Path, r.Header.Get("AccessKey") != ""))
						if strings.Contains(r.URL.Path, "redirect-target") || r.Host != "bunny.example" {
							_, _ = io.WriteString(w, `{"Id":1}`)
							return
						}
						if tc.location != "" {
							w.Header().Set("Location", tc.location)
						}
						w.WriteHeader(tc.status)
						if tc.body != "" {
							_, _ = io.WriteString(w, tc.body)
						}
					})
					for method, path := range map[string]string{
						http.MethodGet:    "/dnszone/1",
						http.MethodPut:    "/dnszone/1/records",
						http.MethodPost:   record,
						http.MethodDelete: record,
					} {
						mu.Lock()
						requests = nil
						mu.Unlock()
						before := len(logs())
						status, body, err := p.do(t, p.admin, method, path, recordBody)
						want := fmt.Sprintf("HTTP %d", tc.status)
						if err != nil || status != http.StatusBadGateway || !strings.Contains(body, want) || !strings.Contains(body, "may have been applied") {
							t.Errorf("%s: answer %d %s (error %v), want 502 with %q and the hint", method, status, body, err, want)
						}
						mu.Lock()
						if len(requests) != 1 {
							t.Errorf("%s: requests %q, want only the first", method, requests)
						}
						mu.Unlock()
						log := logs()[before:]
						if want := fmt.Sprintf(`"msg":"bunny.net answered with a redirect, which the proxy does not follow","status":%d`, tc.status); !strings.Contains(log, want) {
							t.Errorf("%s: log %s, want %s", method, log, want)
						}
						if strings.Contains(body, "redirect-target") || tc.body == "" && strings.Contains(log, "redirect-target") {
							t.Errorf("%s: the redirect's target is in the answer or the log: %s %s", method, body, log)
						}
					}
				})
			})
		}
	}
}

// TestUpstreamRefusedWithoutMessage: a 4xx about the request keeps its status
// when bunny.net gives no message (Message is nullable in the spec). The
// answer has a fixed text without the hint, because a refused request was not
// applied. bunny.net's error key goes to the log only.
func TestUpstreamRefusedWithoutMessage(t *testing.T) {
	const key = "text-of-bunny.net"
	for _, status := range []int{http.StatusBadRequest, http.StatusConflict, http.StatusRequestEntityTooLarge,
		http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity} {
		for body, wantKey := range map[string]string{
			"": "", "<html>" + key: "", `{"ErrorKey":"` + key + `","Message":null}`: key, `{"errorKey":"` + key + `"}`: key,
		} {
			logs := captureStdout(t)
			synctest.Test(t, func(t *testing.T) {
				p := newTimeoutProxy(t, "info", answerAfter(0, status, body))
				for method, path := range map[string]string{http.MethodGet: "/dnszone/1", http.MethodPut: "/dnszone/1/records", http.MethodDelete: "/dnszone/1"} {
					before := len(logs())
					got, answer, err := p.do(t, p.admin, method, path, recordBody)
					want := fmt.Sprintf(`{"error":"bunny.net refused the request (HTTP %d)."}`, status)
					if err != nil || got != status || strings.TrimSpace(answer) != want {
						t.Errorf("%s, body %q: answer %d %s (error %v), want %d %s", method, body, got, answer, err, status, want)
					}
					route := strings.Replace(path, "1", "{zoneID}", 1)
					want = fmt.Sprintf(`"level":"WARN","msg":"bunny.net refused the request without a message","method":%q,"route":%q,"status":%d,"error_key":%q}`,
						method, route, status, wantKey)
					if log := logs()[before:]; !strings.Contains(log, want) {
						t.Errorf("%s, body %q: log %s, want %s", method, body, log, want)
					}
				}
			})
		}
	}
}

// TestUpstreamUnexpectedStatus: a status without an error message that is
// neither a success of the endpoint nor a refusal of the client's request
// gives 502 with that status and the hint. A 407 or 499, for example, comes
// from something between the proxy and bunny.net, and would mislead a client.
func TestUpstreamUnexpectedStatus(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{http.StatusAccepted, ""},
		{http.StatusNonAuthoritativeInfo, `{"Id":1,"Domain":"text of bunny.net"}`},
		{http.StatusProxyAuthRequired, ""},
		{http.StatusRequestTimeout, "<html>text of bunny.net"},
		{499, `{"ErrorKey":"text of bunny.net","Message":null}`},
	} {
		logs := captureStdout(t)
		synctest.Test(t, func(t *testing.T) {
			p := newTimeoutProxy(t, "info", answerAfter(0, tc.status, tc.body))
			for method, path := range map[string]string{http.MethodGet: "/dnszone/1", http.MethodPut: "/dnszone/1/records", http.MethodDelete: "/dnszone/1"} {
				before := len(logs())
				status, body, err := p.do(t, p.admin, method, path, recordBody)
				want := fmt.Sprintf("bunny.net returned an unexpected answer (HTTP %d). ", tc.status)
				if err != nil || status != http.StatusBadGateway || !strings.Contains(body, want) ||
					!strings.Contains(body, "may have been applied") || strings.Contains(body, "text of bunny.net") {
					t.Errorf("%s: answer %d %s (error %v), want 502 with %q and the hint", method, status, body, err, want)
				}
				if log, want := logs()[before:], fmt.Sprintf(`"msg":"unexpected status from bunny.net","status":%d`, tc.status); !strings.Contains(log, want) {
					t.Errorf("%s: log %s, want %s", method, log, want)
				}
			}
		})
	}
}

// TestUpstreamUnreadableAnswer: a success status with a body that the proxy
// cannot read gives 502 with the hint, for every endpoint whose answer it
// reads. bunny.net is asked once: a second try could add a second record.
func TestUpstreamUnreadableAnswer(t *testing.T) {
	const zone = "/dnszone/1"
	bodies := map[string]string{
		"not JSON":   "<html>text of bunny.net",
		"empty":      "",
		"broken off": `{"Id":1,"Domain":"text of bunny.net`,
		"a list":     `["text of bunny.net"]`,
		"a text":     `"text of bunny.net"`,
		"null":       " null\n", // Go reads it into any type without an error
	}
	for _, tc := range []struct {
		method, path, body string
		status             int
		route              string
		wrongField         string
	}{
		{http.MethodGet, "/dnszone", "", http.StatusOK, "/dnszone", "Items"},
		{http.MethodPost, "/dnszone", `{"Domain":"a.example"}`, http.StatusCreated, "/dnszone", "Id"},
		{http.MethodPost, "/dnszone/checkavailability", `{"Name":"a.example"}`, http.StatusOK, "/dnszone/checkavailability", "Available"},
		{http.MethodGet, zone, "", http.StatusOK, "/dnszone/{zoneID}", "Id"},
		{http.MethodPost, zone, `{"LoggingEnabled":true}`, http.StatusOK, "/dnszone/{zoneID}", "Id"},
		{http.MethodPost, zone + "/import", "a 300 IN A 192.0.2.1", http.StatusOK, "/dnszone/{zoneID}/import", "RecordsSuccessful"},
		{http.MethodPost, zone + "/dnssec", "", http.StatusOK, "/dnszone/{zoneID}/dnssec", "Enabled"},
		{http.MethodDelete, zone + "/dnssec", "", http.StatusOK, "/dnszone/{zoneID}/dnssec", "Enabled"},
		{http.MethodGet, zone + "/statistics", "", http.StatusOK, "/dnszone/{zoneID}/statistics", "TotalQueriesServed"},
		{http.MethodPost, "/dnszone/records/scan", `{"ZoneId":1}`, http.StatusOK, "/dnszone/records/scan", "Status"},
		{http.MethodGet, zone + "/records/scan", "", http.StatusOK, "/dnszone/{zoneID}/records/scan", "Status"},
		{http.MethodGet, zone + "/records", "", http.StatusOK, "/dnszone/{zoneID}/records", "Items"},
		{http.MethodPut, zone + "/records", recordBody, http.StatusCreated, "/dnszone/{zoneID}/records", "Id"},
		{http.MethodPost, zone + "/records/10", recordBody, http.StatusOK, "/dnszone/{zoneID}/records/{recordID}", "Id"},
	} {
		t.Run(tc.method+" "+tc.route, func(t *testing.T) {
			logs := captureStdout(t)
			synctest.Test(t, func(t *testing.T) {
				var answer atomic.Value
				var calls atomic.Int32
				p := newTimeoutProxy(t, "info", func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, answer.Load().(string))
				})
				all := maps.Clone(bodies)
				all["wrong type"] = fmt.Sprintf(`{%q:{"text of bunny.net":[]}}`, tc.wrongField)
				for name, body := range all {
					answer.Store(body)
					calls.Store(0)
					before := len(logs())
					status, got, err := p.do(t, p.admin, tc.method, tc.path, tc.body)
					want := fmt.Sprintf(`{"error":"the answer from bunny.net (HTTP %d) is not readable. %s"}`, tc.status,
						"If this request changes data, it may have been applied: check before retrying.")
					if err != nil || status != http.StatusBadGateway || strings.TrimSpace(got) != want {
						t.Errorf("%s: answer %d %s (error %v), want 502 %s", name, status, got, err, want)
					}
					if n := calls.Load(); n != 1 {
						t.Errorf("%s: %d calls to bunny.net, want 1", name, n)
					}
					log := logs()[before:]
					want = fmt.Sprintf(`"level":"ERROR","msg":"the answer from bunny.net is not readable","method":%q,"route":%q,"status":%d,"error":`, tc.method, tc.route, tc.status)
					if !strings.Contains(log, want) || strings.Contains(log, "text of bunny.net") {
						t.Errorf("%s: log %s, want %s without the body", name, log, want)
					}
				}
			})
		})
	}
}

// zoneOfSize is a zone as JSON with exactly size bytes.
func zoneOfSize(size int) string {
	const start, end = `{"Id":1,"Records":[],"Domain":"`, `"}`
	return start + strings.Repeat("a", size-len(start)-len(end)) + end
}

// TestUpstreamAnswerSize: an answer up to the limit reaches the client
// complete. A larger one gives 502, never a part of it, whatever its status
// and at any log level.
func TestUpstreamAnswerSize(t *testing.T) {
	for _, tc := range []struct {
		name, method, path string
		status, size       int
		wantStatus, calls  int
	}{
		{"at the limit", http.MethodGet, "/dnszone/1/export", http.StatusOK, bunny.MaxResponseSize, http.StatusOK, 1},
		{"just over the limit", http.MethodGet, "/dnszone/1", http.StatusOK, bunny.MaxResponseSize + 1, http.StatusBadGateway, 1},
		{"change", http.MethodPut, "/dnszone/1/records", http.StatusCreated, bunny.MaxResponseSize + 1, http.StatusBadGateway, 1},
		{"not found", http.MethodGet, "/dnszone/1", http.StatusNotFound, bunny.MaxResponseSize + 1, http.StatusBadGateway, 1},
		{"server error is retried", http.MethodGet, "/dnszone/1", http.StatusServiceUnavailable, bunny.MaxResponseSize + 1, http.StatusBadGateway, 4},
	} {
		for _, level := range []string{"info", "debug"} {
			t.Run(tc.name+" at "+level+" level", func(t *testing.T) {
				logs := captureStdout(t)
				synctest.Test(t, func(t *testing.T) {
					var mu sync.Mutex
					calls := 0
					answer := zoneOfSize(tc.size)
					p := newTimeoutProxy(t, level, func(w http.ResponseWriter, _ *http.Request) {
						mu.Lock()
						calls++
						mu.Unlock()
						w.WriteHeader(tc.status)
						_, _ = io.WriteString(w, answer)
					})
					status, body, err := p.do(t, p.admin, tc.method, tc.path, recordBody)
					if err != nil || status != tc.wantStatus {
						t.Fatalf("status %d (error %v), want %d: %.300s", status, err, tc.wantStatus, body)
					}
					mu.Lock()
					if calls != tc.calls {
						t.Errorf("%d calls, want %d", calls, tc.calls)
					}
					mu.Unlock()
					log := logs()
					if status == http.StatusOK {
						if body != answer {
							t.Errorf("the answer has %d bytes, or other ones, want %d", len(body), len(answer))
						}
						return
					}
					if !strings.Contains(body, "larger than 32 MiB") || !strings.Contains(body, "may have been applied") || strings.Contains(body, "aaaa") {
						t.Errorf("answer %.300s, want the reason, the hint, and nothing of the large answer", body)
					}
					if !strings.Contains(log, `"msg":"answer from bunny.net is too large"`) || !strings.Contains(log, fmt.Sprintf(`"status":%d,"limit_bytes":33554432`, tc.status)) {
						t.Errorf("no log line with the status and the limit: %.2000s", log)
					}
					if strings.Contains(log, "aaaa") {
						t.Error("a part of the large answer is in the log")
					}
				})
			})
		}
	}
}
