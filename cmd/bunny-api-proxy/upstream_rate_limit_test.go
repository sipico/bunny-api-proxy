package main

// bunny.net limits the number of requests (429, issue #512), through the real
// stack. What bunny.net really sends with a 429 is not measured, so the tests
// use several bodies. Never provoke a 429 at the real API.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const rateLimitAnswer = `{"error":"bunny.net limits the number of requests. Wait before you try again."}`

// TestRateLimit_EveryRoute: every route that calls bunny.net answers 429 with
// the fixed text, for an admin and a scoped token, and logs one warning.
func TestRateLimit_EveryRoute(t *testing.T) {
	for _, c := range proxiedCases() {
		roles := []string{}
		for _, role := range []string{roleAdmin, roleScoped} {
			if want := c.expected(role); want >= 200 && want < 300 {
				roles = append(roles, role)
			}
		}
		for _, role := range roles {
			t.Run(c.route+" "+c.name+" as "+role, func(t *testing.T) {
				e := newMatrixEnv(t)
				logs := captureLog(t)
				e.mock.SetRateLimit(0)
				method, path, body := c.req(e)
				status, resp := e.do(role, method, path, body)
				if status != http.StatusTooManyRequests || strings.TrimSpace(string(resp)) != rateLimitAnswer {
					t.Errorf("answer %d %s, want 429 %s", status, resp, rateLimitAnswer)
				}
				var line map[string]any
				if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
					t.Fatalf("want one log line, got %s", logs)
				}
				if line["level"] != "WARN" || fmt.Sprint(line["method"], " ", line["route"]) != c.route {
					t.Errorf("log line %v, want a warning with the route", line)
				}
			})
		}
	}
}

// TestRateLimit_Answers: the answer does not depend on the body of
// bunny.net's 429. Retry-After is passed on only when it is valid. The proxy
// asks bunny.net once and does not wait.
func TestRateLimit_Answers(t *testing.T) {
	logs := captureStdout(t)
	synctest.Test(t, func(t *testing.T) {
		date := time.Now().Add(time.Minute).UTC().Format(http.TimeFormat)
		const secret = "text-of-bunny.net"
		var retryAfter, body string
		var calls atomic.Int32
		p := newTimeoutProxy(t, "info", func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			if retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			w.Header().Set("X-Secret", secret)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(body))
		})
		tokens := map[string]string{"admin": p.admin, "scoped": p.scoped}
		requests := []struct{ method, path string }{
			{http.MethodGet, "/dnszone"},
			{http.MethodGet, "/dnszone/1"},
			{http.MethodPut, "/dnszone/1/records"},
			{http.MethodPost, "/dnszone/1/records/10"},
			{http.MethodDelete, "/dnszone/1/records/10"},
		}
		for _, body = range []string{"", "<html>" + secret, `{"ErrorKey":"x","Message":"` + secret + `"}`} {
			for _, tc := range []struct{ sent, want string }{
				{"", ""}, {"30", "30"}, {date, date}, {"-1", ""}, {secret, ""}, {"30, " + secret, ""},
			} {
				retryAfter = tc.sent
				for role, token := range tokens {
					for _, r := range requests {
						calls.Store(0)
						before, start := len(logs()), time.Now()
						status, header, answer, err := p.doWithHeader(t, token, r.method, r.path, recordBody)
						what := fmt.Sprintf("%s %s as %s, Retry-After %q, body %q", r.method, r.path, role, tc.sent, body)
						if err != nil || status != http.StatusTooManyRequests || strings.TrimSpace(answer) != rateLimitAnswer {
							t.Errorf("%s: answer %d %s (error %v), want 429 %s", what, status, answer, err, rateLimitAnswer)
						}
						if got := strings.Join(header.Values("Retry-After"), "|"); got != tc.want {
							t.Errorf("%s: Retry-After %q in the answer, want %q", what, got, tc.want)
						}
						if strings.Contains(fmt.Sprint(header, logs()[before:]), secret) {
							t.Errorf("%s: bunny.net's text is in the headers or the log: %v %s", what, header, logs()[before:])
						}
						if n, after := calls.Load(), time.Since(start); n != 1 || after != 0 {
							t.Errorf("%s: %d calls to bunny.net in %v, want 1 at once", what, n, after)
						}
					}
				}
			}
		}
	})
}
