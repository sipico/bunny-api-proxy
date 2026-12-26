package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/config"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// These tests run the whole production stack (initializeComponents and the
// http.Server from createServer) with its real timeouts. The fake clock of
// testing/synctest makes the waits instant, and httptest.NewTestServer keeps
// all connections in memory, which the fake clock needs.

const recordBody = `{"Type":3,"Name":"_acme-challenge","Value":"v","Ttl":300}`

// timeoutProxy is a running proxy in front of a fake bunny.net.
type timeoutProxy struct {
	*serverComponents
	client        *http.Client
	admin, scoped string // tokens; scoped may change TXT records in zone 1
}

// newTimeoutProxy must be called inside a synctest bubble. It is not for
// parallel tests: it replaces http.DefaultTransport.
func newTimeoutProxy(t *testing.T, logLevel string, bunnyNet http.HandlerFunc) *timeoutProxy {
	t.Helper()
	return newTimeoutProxyHTTP(t, logLevel, false, bunnyNet)
}

// newTimeoutProxyHTTP is newTimeoutProxy with a choice between HTTP/1.1 and
// HTTP/2 for the calls to bunny.net.
func newTimeoutProxyHTTP(t *testing.T, logLevel string, http2 bool, bunnyNet http.HandlerFunc) *timeoutProxy {
	t.Helper()
	upstream := httptest.NewTestServer(t, bunnyNet)
	upstream.EnableHTTP2 = http2
	bunnyURL := "http://bunny.example"
	if http2 {
		bunnyURL = "https://bunny.example"
	}
	defaultTransport := http.DefaultTransport
	http.DefaultTransport = upstream.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = defaultTransport })

	const masterKey = "timeout-master-key"
	cfg := &config.Config{
		LogLevel:     logLevel,
		DatabasePath: filepath.Join(t.TempDir(), "proxy.db"),
		BunnyAPIURL:  bunnyURL,
		BunnyAPIKey:  masterKey,
	}
	c, err := initializeComponents(cfg)
	if err != nil {
		t.Fatalf("initializeComponents: %v", err)
	}
	t.Cleanup(func() { _ = c.store.Close() })

	server := httptest.NewTestServer(t, nil)
	server.Config = createServer(cfg, c.mainRouter)
	p := &timeoutProxy{serverComponents: c, client: server.Client()}
	p.admin = p.createToken(t, masterKey, `{"name":"admin","is_admin":true}`)
	p.scoped = p.storeToken(t, "timeout-scoped", 1)
	return p
}

// storeToken writes a token for TXT records in the given zones to the
// database. The admin API would check the zones at the fake bunny.net, which
// may be slow and counts its requests.
func (p *timeoutProxy) storeToken(t *testing.T, key string, zones ...int64) string {
	t.Helper()
	token, err := p.store.CreateToken(t.Context(), key, false, auth.HashToken(key))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range zones {
		if _, err := p.store.AddPermissionForToken(t.Context(), token.ID, &storage.Permission{ZoneID: id,
			AllowedActions: []string{"list_records", "add_record", "update_record", "delete_record"}, RecordTypes: []string{"TXT"}}); err != nil {
			t.Fatal(err)
		}
	}
	return key
}

func (p *timeoutProxy) createToken(t *testing.T, key, body string) string {
	t.Helper()
	status, answer, err := p.do(t, key, http.MethodPost, "/admin/api/tokens", body)
	var created struct {
		Token string `json:"token"`
	}
	if err != nil || status != http.StatusCreated || json.Unmarshal([]byte(answer), &created) != nil {
		t.Fatalf("create token: %d %s %v", status, answer, err)
	}
	return created.Token
}

func (p *timeoutProxy) do(t *testing.T, key, method, path, body string) (int, string, error) {
	t.Helper()
	status, _, answer, err := p.doWithHeader(t, key, method, path, body)
	return status, answer, err
}

// doWithHeader is do that also returns the headers of the answer.
func (p *timeoutProxy) doWithHeader(t *testing.T, key, method, path, body string) (int, http.Header, string, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, "http://proxy.example"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("AccessKey", key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, nil, "", err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(answer), err
}

// answerAfter answers every request with status and body after d.
func answerAfter(d time.Duration, status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(d)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// TestTimeouts_Values: the answer to a request that hits its deadline can
// only be written when the server's write timeout is longer, and a shutdown
// can only wait for that answer when its own timeout is longer still.
func TestTimeouts_Values(t *testing.T) {
	server := createServer(&config.Config{}, nil)
	if margin := server.WriteTimeout - requestDeadline; margin < 5*time.Second {
		t.Errorf("WriteTimeout %v, request deadline %v: want at least 5s between them", server.WriteTimeout, requestDeadline)
	}
	if margin := serverShutdownTimeout - server.WriteTimeout; margin < 3*time.Second {
		t.Errorf("shutdown timeout %v, WriteTimeout %v: want at least 3s between them", serverShutdownTimeout, server.WriteTimeout)
	}
}

// TestTimeouts_SlowUpstream: whatever bunny.net does, the client gets an HTTP
// answer within the deadline, never a closed connection.
func TestTimeouts_SlowUpstream(t *testing.T) {
	const page = `{"Items":[{"Id":10,"Type":3,"Name":"a","Value":"v"}],"HasMoreItems":true}`
	const zone = `{"Id":1,"Records":[{"Id":10,"Type":3,"Name":"a","Value":"v"}]}`
	const records = "/dnszone/1/records"
	for _, tc := range []struct {
		name               string
		upstream           http.HandlerFunc
		scoped             bool
		method, path, body string
		wantStatus         int
		wantAfter          time.Duration
		wantBody           string
	}{
		{name: "add answered after 17s", upstream: answerAfter(17*time.Second, http.StatusCreated, `{"Id":10,"Type":3}`),
			method: http.MethodPut, path: records, body: recordBody,
			wantStatus: http.StatusCreated, wantAfter: 17 * time.Second, wantBody: `"Id":10`},
		{name: "add not answered in time", upstream: answerAfter(time.Minute, http.StatusCreated, `{"Id":10}`),
			method: http.MethodPut, path: records, body: recordBody,
			wantStatus: http.StatusGatewayTimeout, wantAfter: requestDeadline, wantBody: "may have been applied"},
		{name: "read not answered in time", upstream: answerAfter(time.Minute, http.StatusOK, zone),
			method: http.MethodGet, path: "/dnszone/1",
			wantStatus: http.StatusGatewayTimeout, wantAfter: requestDeadline, wantBody: "did not answer in time"},
		{name: "many pages share one deadline", upstream: answerAfter(4*time.Second, http.StatusOK, page),
			method: http.MethodGet, path: records,
			wantStatus: http.StatusGatewayTimeout, wantAfter: requestDeadline, wantBody: "did not answer in time"},
		// More than 100 pages in time. A list that never ends must not give 200 with a
		// part of the records (issue #561).
		{name: "endless list, admin", upstream: answerAfter(200*time.Millisecond, http.StatusOK, page),
			method: http.MethodGet, path: records,
			wantStatus: http.StatusGatewayTimeout, wantAfter: requestDeadline, wantBody: "did not answer in time"},
		{name: "endless list, scoped", upstream: answerAfter(200*time.Millisecond, http.StatusOK, page), scoped: true,
			method: http.MethodGet, path: records,
			wantStatus: http.StatusGatewayTimeout, wantAfter: requestDeadline, wantBody: "did not answer in time"},
		{name: "lookup and delete share one deadline", upstream: answerAfter(20*time.Second, http.StatusOK, zone), scoped: true,
			method: http.MethodDelete, path: records + "/10",
			wantStatus: http.StatusGatewayTimeout, wantAfter: requestDeadline, wantBody: "may have been applied"},
		// Attempts end at 10s, 21s and 33s (waits of 1s and 2s): the third is
		// cut off by the deadline.
		{name: "slow 5xx, deadline during a retry", upstream: answerAfter(10*time.Second, http.StatusServiceUnavailable, ""),
			method: http.MethodGet, path: "/dnszone/1",
			wantStatus: http.StatusGatewayTimeout, wantAfter: requestDeadline, wantBody: "did not answer in time"},
		// Second attempt ends at 29s; the next wait (2s) would pass the
		// deadline, so the 5xx is reported at once.
		{name: "no time left for another retry", upstream: answerAfter(14*time.Second, http.StatusServiceUnavailable, ""),
			method: http.MethodGet, path: "/dnszone/1",
			wantStatus: http.StatusBadGateway, wantAfter: 29 * time.Second, wantBody: "HTTP 503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newTimeoutProxy(t, "error", tc.upstream)
				key := p.admin
				if tc.scoped {
					key = p.scoped
				}
				start := time.Now()
				status, body, err := p.do(t, key, tc.method, tc.path, tc.body)
				if err != nil {
					t.Fatalf("no HTTP answer after %v: %v", time.Since(start), err)
				}
				if status != tc.wantStatus || !strings.Contains(body, tc.wantBody) {
					t.Errorf("answer %d %s, want %d with %q", status, body, tc.wantStatus, tc.wantBody)
				}
				if after := time.Since(start); after != tc.wantAfter {
					t.Errorf("answered after %v, want %v", after, tc.wantAfter)
				}
			})
		})
	}
}

// TestTimeouts_Permanent5xx: reads and deletes that keep getting 503 are
// tried 4 times (waits of 1s, 2s, 4s), writes once. All give 502, at any log
// level.
func TestTimeouts_Permanent5xx(t *testing.T) {
	for _, level := range []string{"info", "debug"} {
		for method, want := range map[string]struct {
			path  string
			calls int32
			after time.Duration
		}{
			http.MethodGet:    {"/dnszone/1", 4, 7 * time.Second},
			http.MethodDelete: {"/dnszone/1/records/10", 4, 7 * time.Second},
			http.MethodPut:    {"/dnszone/1/records", 1, 0},
		} {
			t.Run(fmt.Sprintf("%s at %s level", method, level), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var calls atomic.Int32
					p := newTimeoutProxy(t, level, func(w http.ResponseWriter, _ *http.Request) {
						calls.Add(1)
						w.WriteHeader(http.StatusServiceUnavailable)
						_, _ = io.WriteString(w, "maintenance")
					})
					start := time.Now()
					status, body, err := p.do(t, p.admin, method, want.path, recordBody)
					if err != nil || status != http.StatusBadGateway || !strings.Contains(body, "HTTP 503") {
						t.Errorf("answer %d %s (error %v), want 502 with HTTP 503", status, body, err)
					}
					if after := time.Since(start); calls.Load() != want.calls || after != want.after {
						t.Errorf("%d calls in %v, want %d in %v", calls.Load(), after, want.calls, want.after)
					}
				})
			})
		}
	}
}

// TestTimeouts_IncompleteAnswer: bunny.net starts its answer to a write and
// then breaks the connection (HTTP/1.1), resets the stream (HTTP/2, which Go
// uses when the server offers it) or sends nothing more.
func TestTimeouts_IncompleteAnswer(t *testing.T) {
	partial := func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"Id":`)
		_ = http.NewResponseController(w).Flush()
	}
	broken := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	silent := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	for _, tc := range []struct {
		name       string
		then       http.HandlerFunc
		wantStatus int
	}{
		{"broken", broken, http.StatusBadGateway},
		{"silent", silent, http.StatusGatewayTimeout},
	} {
		for _, http2 := range []bool{false, true} {
			for _, level := range []string{"info", "debug"} {
				t.Run(fmt.Sprintf("%s, HTTP/2 %v, %s level", tc.name, http2, level), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						var proto atomic.Int32
						p := newTimeoutProxyHTTP(t, level, http2, func(w http.ResponseWriter, r *http.Request) {
							proto.Store(int32(r.ProtoMajor))
							partial(w)
							tc.then(w, r)
						})
						status, body, err := p.do(t, p.admin, http.MethodPut, "/dnszone/1/records", recordBody)
						if err != nil || status != tc.wantStatus || !strings.Contains(body, "may have been applied") {
							t.Errorf("answer %d %s (error %v), want %d with the hint", status, body, err, tc.wantStatus)
						}
						if (proto.Load() == 2) != http2 {
							t.Errorf("bunny.net was called with HTTP/%d", proto.Load())
						}
					})
				})
			}
		}
	}
}

// TestTimeouts_EveryRouter: requests to the admin API have the same deadline
// as proxied ones. The probe routes are added to the production routers.
func TestTimeouts_EveryRouter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTimeoutProxy(t, "error", answerAfter(0, http.StatusOK, ""))
		probe := func(w http.ResponseWriter, r *http.Request) {
			deadline, ok := r.Context().Deadline()
			_, _ = fmt.Fprint(w, ok, " ", time.Until(deadline))
		}
		p.adminRouter.(chi.Router).Get("/probe", probe)
		p.proxyRouter.(chi.Router).Get("/dnszone/1/probe", probe)
		for _, path := range []string{"/admin/probe", "/dnszone/1/probe"} {
			status, body, err := p.do(t, p.admin, http.MethodGet, path, "")
			if want := fmt.Sprint(true, " ", requestDeadline); err != nil || status != http.StatusOK || body != want {
				t.Errorf("GET %s = %d %q (error %v), want %q", path, status, body, err, want)
			}
		}
	})
}

// TestTimeouts_WithoutRequest: the key check at startup has no request and
// so no request deadline; the client must give up by itself.
func TestTimeouts_WithoutRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTimeoutProxy(t, "error", answerAfter(time.Minute, http.StatusOK, `{"Items":[]}`))
		start := time.Now()
		if _, err := p.bunnyClient.ListZones(context.Background(), nil); err == nil {
			t.Error("want a timeout error")
		}
		if after := time.Since(start); after != requestDeadline {
			t.Errorf("gave up after %v, want %v", after, requestDeadline)
		}
	})
}
