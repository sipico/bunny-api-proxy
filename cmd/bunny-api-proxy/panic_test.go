package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/sipico/bunny-api-proxy/internal/config"
)

// captureStdout sends everything written to os.Stdout, where the proxy logs,
// to a file and returns a function that reads it. Not for parallel tests.
func captureStdout(t *testing.T) func() string {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = f
	t.Cleanup(func() { os.Stdout = stdout; _ = f.Close() })
	return func() string {
		data, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
}

// crashHere is the panicking handler; its name must be in the logged stack.
func crashHere(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	panic("boom")
}

// TestPanic_ProductionChain: a panic in a handler, behind the real middleware
// chain and server, is logged once with its stack and request ID, answered
// with 500 and counted as 500. http.ErrAbortHandler is not a crash: it closes
// the connection without a log entry. A normal request keeps its own status.
func TestPanic_ProductionChain(t *testing.T) {
	logs := captureStdout(t)
	const masterKey = "panic-master-key-0123456789"
	cfg := &config.Config{
		LogLevel:     "error", // must be visible at every level
		DatabasePath: filepath.Join(t.TempDir(), "proxy.db"),
		BunnyAPIKey:  masterKey,
	}
	c, err := initializeComponents(cfg)
	if err != nil {
		t.Fatalf("initializeComponents: %v", err)
	}
	t.Cleanup(func() { _ = c.store.Close() })

	// Routes that panic, inside the production routers.
	var nilMap map[string]int
	routers := map[string]chi.Router{
		"":       c.mainRouter,
		"/admin": c.adminRouter.(chi.Router),
	}
	for _, r := range routers {
		r.Post("/panic/string", crashHere)
	}
	proxyRouter := c.proxyRouter.(chi.Router)
	proxyRouter.Post("/panic/proxy", crashHere)
	proxyRouter.Post("/panic/runtime", func(http.ResponseWriter, *http.Request) { nilMap["x"] = 1 })
	proxyRouter.Post("/panic/sent", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"half":`)
		panic("boom")
	})
	proxyRouter.Post("/panic/none", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })
	proxyRouter.Post("/panic/abort", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })

	server := httptest.NewUnstartedServer(nil)
	server.Config = createServer(cfg, c.mainRouter)
	server.Start()
	t.Cleanup(server.Close)

	const (
		wantBody  = `{"error":"internal server error"}`
		status500 = "Internal Server Error"
	)
	for _, tc := range []struct {
		path      string
		status    string // in the metrics, if it does not panic (a 404)
		answered  bool   // 500 with wantBody; otherwise the connection closes
		wantPanic string // empty: nothing is logged
		wantStack string
		wantID    bool // health, readiness and unknown routes have no request ID
	}{
		{path: "/panic/string", answered: true, wantPanic: "boom", wantStack: ".crashHere("},
		{path: "/admin/panic/string", answered: true, wantPanic: "boom", wantStack: ".crashHere(", wantID: true},
		{path: "/panic/proxy", answered: true, wantPanic: "boom", wantStack: ".crashHere(", wantID: true},
		{path: "/panic/runtime", answered: true, wantPanic: "assignment to entry in nil map", wantStack: "TestPanic_ProductionChain", wantID: true},
		{path: "/panic/sent", wantPanic: "boom", wantStack: "TestPanic_ProductionChain", wantID: true},
		{path: "/panic/abort"},
		{path: "/panic/none", status: "Not Found"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			before := len(logs())
			requestID := "req-" + strings.ReplaceAll(tc.path[1:], "/", "-")
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
				server.URL+tc.path+"?q=secret-query", strings.NewReader("secret-body"))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("AccessKey", masterKey)
			req.Header.Set("Authorization", "Bearer secret-header")
			req.Header.Set("X-Request-ID", requestID)
			resp, err := server.Client().Do(req)
			var body []byte
			if err == nil {
				body, err = io.ReadAll(resp.Body)
				_ = resp.Body.Close()
			}
			wantStatus := status500
			switch {
			case tc.status != "":
				wantStatus = tc.status
				if err != nil || resp.StatusCode != http.StatusNotFound {
					t.Errorf("normal request: %v %v, want 404", resp, err)
				}
			case !tc.answered:
				if err == nil {
					t.Errorf("client got a complete answer %d %q, want a closed connection", resp.StatusCode, body)
				}
			case err != nil:
				t.Errorf("no answer: %v", err)
			case resp.StatusCode != http.StatusInternalServerError || strings.TrimSpace(string(body)) != wantBody ||
				resp.Header.Get("Content-Type") != "application/json" || resp.Header.Get("X-Content-Type-Options") != "nosniff":
				t.Errorf("answer = %d %v %s, want 500 %s", resp.StatusCode, resp.Header, body, wantBody)
			}

			checkPanicLog(t, logs()[before:], tc.path, tc.wantPanic, tc.wantStack, map[bool]string{true: requestID}[tc.wantID])

			w := httptest.NewRecorder()
			c.metricsRouter.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			for _, name := range []string{"requests_total", "request_duration_seconds_count"} {
				series := fmt.Sprintf(`bunny_proxy_%s{method="POST",path=%q,status=`, name, tc.path)
				if n := strings.Count(w.Body.String(), series); n != 1 {
					t.Errorf("%d series %s, want 1", n, name)
				}
				if !strings.Contains(w.Body.String(), series+`"`+wantStatus+`"} `) {
					t.Errorf("%s has no request to %s with status %s", name, tc.path, wantStatus)
				}
			}
		})
	}
}

// checkPanicLog expects one panic entry in logs, or none if wantPanic is empty.
func checkPanicLog(t *testing.T, logs, path, wantPanic, wantStack, wantID string) {
	t.Helper()
	var entries []map[string]any
	for line := range strings.Lines(logs) {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) != nil || entry["stack"] == nil {
			continue // the access log of chi's Logger is plain text
		}
		entries = append(entries, entry)
		for _, secret := range []string{"secret-", "panic-master-key"} {
			if strings.Contains(line, secret) {
				t.Errorf("log entry contains %q: %s", secret, line)
			}
		}
	}
	if wantPanic == "" {
		if len(entries) != 0 {
			t.Errorf("logged %v, want nothing", entries)
		}
		return
	}
	if len(entries) != 1 {
		t.Fatalf("%d panic entries, want 1, in: %s", len(entries), logs)
	}
	e := entries[0]
	if e["level"] != "ERROR" || e["method"] != http.MethodPost || e["url"] != path || e["request_id"] != wantID {
		t.Errorf("entry = %v, want level ERROR, method POST, url %s, request_id %q", e, path, wantID)
	}
	if value, ok := e["panic"].(string); !ok || !strings.Contains(value, wantPanic) {
		t.Errorf("panic = %v, want %q", e["panic"], wantPanic)
	}
	if stack, ok := e["stack"].(string); !ok || !strings.Contains(stack, wantStack) {
		t.Errorf("stack does not name %s: %v", wantStack, e["stack"])
	}
}

// TestUpstreamStatus_NotAnError: an error body from bunny.net with a status
// that is no error status is a 502. Passing the status on would give the
// client a closed connection (099, which net/http refuses to send) or a
// success (202, and 000 ended as 200).
func TestUpstreamStatus_NotAnError(t *testing.T) {
	for _, status := range []string{"000", "099", "101", "202", "300", "600", "999"} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			const body = `{"ErrorKey":"odd","Message":"odd answer"}`
			headers := fmt.Sprintf("Connection: close\r\nContent-Length: %d", len(body))
			if status == "101" { // Go's client only returns the body of a real upgrade
				headers = "Connection: Upgrade\r\nUpgrade: odd"
			}
			_, _ = fmt.Fprintf(conn, "HTTP/1.1 %s Odd\r\n%s\r\n\r\n%s", status, headers, body)
		}))
		t.Cleanup(upstream.Close)
		c, err := initializeComponents(&config.Config{
			LogLevel:     "error",
			DatabasePath: filepath.Join(t.TempDir(), "proxy.db"),
			BunnyAPIURL:  upstream.URL,
			BunnyAPIKey:  matrixMasterKey,
		})
		if err != nil {
			t.Fatalf("initializeComponents: %v", err)
		}
		t.Cleanup(func() { _ = c.store.Close() })
		server := httptest.NewServer(c.mainRouter)
		t.Cleanup(server.Close)
		admin := (&matrixEnv{handler: c.mainRouter}).createToken(t, matrixMasterKey, `{"name":"admin","is_admin":true}`)

		// A write, so that nothing is retried.
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, server.URL+"/dnszone/1/records",
			strings.NewReader(`{"Type":3,"Name":"a","Value":"v","Ttl":300}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("AccessKey", admin.Token)
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Errorf("bunny.net status %s: no answer: %v", status, err)
			continue
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), "may have been applied") {
			t.Errorf("bunny.net status %s: %d %s %v, want 502", status, resp.StatusCode, body, err)
		}
	}
}

// TestListRecords_PageValues: extreme page numbers get a normal answer, for
// admin and scoped tokens, through the real stack. bunny.net's specification
// gives page a maximum of 2147483647 (int32); what the real API answers above
// that was not measured, and mockbunny returns an empty page.
func TestListRecords_PageValues(t *testing.T) {
	e := newMatrixEnv(t)
	for role, total := range map[string]int{roleAdmin: 2, roleScoped: 1} {
		for _, tc := range []struct {
			page   string
			status int
		}{
			{"-9223372036854775808", http.StatusBadRequest},
			{"-1", http.StatusBadRequest},
			{"0", http.StatusBadRequest},
			{"9223372036854775808", http.StatusBadRequest}, // no int64
			{"2", http.StatusOK},
			{fmt.Sprint(math.MaxInt64/1000 + 2), http.StatusOK}, // (page-1)*perPage just overflows
			{fmt.Sprint(math.MaxInt64), http.StatusOK},
		} {
			for _, perPage := range []string{"5", "1000"} {
				status, body := e.do(role, http.MethodGet,
					fmt.Sprintf("/dnszone/%d/records?page=%s&perPage=%s", e.allowedZone, tc.page, perPage), "")
				if status != tc.status {
					t.Errorf("%s, page %s, perPage %s: %d %s, want %d", role, tc.page, perPage, status, body, tc.status)
					continue
				}
				if status != http.StatusOK {
					continue
				}
				var list struct {
					Items        []any
					CurrentPage  json.Number
					TotalItems   int
					HasMoreItems bool
				}
				if err := json.Unmarshal(body, &list); err != nil || len(list.Items) != 0 || !bytes.Contains(body, []byte(`"Items":[]`)) ||
					list.CurrentPage.String() != tc.page || list.TotalItems != total || list.HasMoreItems {
					t.Errorf("%s, page %s, perPage %s: %s (%v), want an empty page and TotalItems %d", role, tc.page, perPage, body, err, total)
				}
			}
		}
		for _, page := range []string{"0", "-1", fmt.Sprint(math.MaxInt64)} {
			if status, body := e.do(role, http.MethodGet, "/dnszone?page="+page, ""); status != http.StatusOK {
				t.Errorf("%s, zones page %s: %d %s", role, page, status, body)
			}
		}
	}
}
