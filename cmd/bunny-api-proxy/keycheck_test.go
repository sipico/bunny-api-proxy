package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

const checkAccountKey = "7f3a91c4-5d2e-48b6"

// runKeyCheck runs the check and returns its only log line. The key must not
// be in the log.
func runKeyCheck(t *testing.T, baseURL, key string, httpClient *http.Client) map[string]any {
	t.Helper()
	var logs bytes.Buffer
	client := bunny.NewClient(key, bunny.WithBaseURL(baseURL), bunny.WithHTTPClient(httpClient))
	checkBunnyKey(context.Background(), client, key, slog.New(slog.NewJSONHandler(&logs, nil)))
	var line map[string]any
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
		t.Fatalf("want exactly one log line, got %q", logs.String())
	}
	secret := strings.TrimPrefix(key, scopedKeyPrefix)
	for i := 0; i+4 <= len(secret); i++ {
		if strings.Contains(logs.String(), secret[i:i+4]) {
			t.Fatalf("part of the key (%q) is in the log: %s", secret[i:i+4], logs.String())
		}
	}
	return line
}

func TestCheckBunnyKey_Outcomes(t *testing.T) {
	const scoped = scopedKeyPrefix + "9876543210"
	t.Setenv("BUNNY_API_KEY", checkAccountKey) // read by mockbunny.New
	for _, tc := range []struct {
		name, key          string
		setup              func(m *mockbunny.Server)
		level, keyType     string
		msgPart, notInLine string
	}{
		{name: "account key", key: checkAccountKey, level: "INFO", keyType: "account",
			msgPart: "a scoped key with only DnsZone permissions is enough"},
		{name: "scoped key", key: scoped, level: "INFO", keyType: "scoped",
			setup: func(m *mockbunny.Server) {
				m.AddScopedKey(mockbunny.ScopedKey{Key: scoped, Permissions: []string{mockbunny.PermissionRead}})
			},
			msgPart: "works", notInLine: "is enough"},
		{name: "unknown key", key: scoped, level: "ERROR", keyType: "scoped", msgPart: "invalid, expired or deleted"},
		{name: "expired key", key: scoped, level: "ERROR", keyType: "scoped",
			setup: func(m *mockbunny.Server) {
				m.AddScopedKey(mockbunny.ScopedKey{Key: scoped, Permissions: []string{mockbunny.PermissionRead}, ExpiresAt: time.Now().Add(-time.Hour)})
			},
			msgPart: "invalid, expired or deleted"},
		{name: "permission missing", key: scoped, level: "WARN", keyType: "scoped",
			setup: func(m *mockbunny.Server) {
				m.AddScopedKey(mockbunny.ScopedKey{Key: scoped, Permissions: []string{mockbunny.PermissionStatistics}})
			},
			msgPart: "cannot list all zones"},
		{name: "limited to one zone", key: scoped, level: "WARN", keyType: "scoped",
			setup: func(m *mockbunny.Server) {
				m.AddScopedKey(mockbunny.ScopedKey{Key: scoped, Permissions: []string{mockbunny.PermissionRead}, ZoneIDs: []int64{m.AddZone("a.example")}})
			},
			msgPart: "cannot list all zones"},
		{name: "server error", key: checkAccountKey, level: "WARN", keyType: "account",
			setup:   func(m *mockbunny.Server) { m.SetNextError(http.StatusInternalServerError, "oops", 1) },
			msgPart: "could not check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockbunny.New()
			defer mock.Close()
			if tc.setup != nil {
				tc.setup(mock)
			}
			line := runKeyCheck(t, mock.URL(), tc.key, http.DefaultClient)
			msg, _ := line["msg"].(string)
			if line["level"] != tc.level || line["key_type"] != tc.keyType || !strings.Contains(msg, tc.msgPart) {
				t.Errorf("log line %v, want %s, key type %s, %q", line, tc.level, tc.keyType, tc.msgPart)
			}
			if tc.notInLine != "" && strings.Contains(msg, tc.notInLine) {
				t.Errorf("message should not contain %q: %s", tc.notInLine, msg)
			}
		})
	}
}

// TestCheckBunnyKey_Request: one GET /dnszone with bunny.net's smallest page.
func TestCheckBunnyKey_Request(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.String())
		_, _ = io.WriteString(w, `{"Items":[]}`)
	}))
	defer srv.Close()
	runKeyCheck(t, srv.URL, checkAccountKey, http.DefaultClient)
	if len(got) != 1 || got[0] != "GET /dnszone?perPage=5" {
		t.Errorf("requests %v, want one GET /dnszone?perPage=5", got)
	}
}

// silentBunny accepts requests and never answers. seen gets a value per
// request, gone one when the client gave up.
func silentBunny(t *testing.T) (url string, seen, gone chan struct{}) {
	t.Helper()
	seen, gone = make(chan struct{}, 10), make(chan struct{}, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen <- struct{}{}
		<-r.Context().Done()
		gone <- struct{}{}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, seen, gone
}

func TestCheckBunnyKey_NoAnswer(t *testing.T) {
	silent, _, _ := silentBunny(t)
	refused := httptest.NewServer(http.NotFoundHandler())
	refused.Close()
	for name, url := range map[string]string{"timeout": silent, "connection refused": refused.URL} {
		line := runKeyCheck(t, url, checkAccountKey, &http.Client{Timeout: 50 * time.Millisecond})
		if msg, _ := line["msg"].(string); line["level"] != "WARN" || !strings.Contains(msg, "could not check") {
			t.Errorf("%s: log line %v, want WARN could not check", name, line)
		}
	}
}

// TestCheckBunnyKey_Shutdown: a check stopped by the shutdown logs nothing.
func TestCheckBunnyKey_Shutdown(t *testing.T) {
	url, seen, _ := silentBunny(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-seen; cancel() }()
	var logs bytes.Buffer
	checkBunnyKey(ctx, bunny.NewClient(checkAccountKey, bunny.WithBaseURL(url)), checkAccountKey,
		slog.New(slog.NewJSONHandler(&logs, nil)))
	if logs.Len() != 0 {
		t.Errorf("log after shutdown: %s", logs.String())
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// TestRun_SilentBunny runs the real server while bunny.net does not answer:
// it starts, is healthy and ready during the check, and SIGTERM stops both
// the server and the check (which would otherwise run for 30 seconds).
func TestRun_SilentBunny(t *testing.T) {
	url, seen, gone := silentBunny(t)
	addr := freeAddr(t)
	t.Setenv("BUNNY_API_URL", url)
	t.Setenv("BUNNY_API_KEY", checkAccountKey)
	t.Setenv("DATABASE_PATH", filepath.Join(t.TempDir(), "proxy.db"))
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("LISTEN_ADDR", addr)
	t.Setenv("METRICS_LISTEN_ADDR", freeAddr(t))

	done := make(chan error, 1)
	go func() { done <- run() }()

	deadline := time.Now().Add(10 * time.Second)
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	for _, path := range []string{"/health", "/ready"} {
		for {
			resp, err := client.Get(fmt.Sprintf("http://%s%s", addr, path))
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Errorf("GET %s = %d during the check", path, resp.StatusCode)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("server did not start: %v", err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	select {
	case <-seen:
	case <-time.After(10 * time.Second):
		t.Fatal("the key was not checked at startup")
	}
	select {
	case <-gone:
		t.Fatal("the check ended before the server was seen healthy; the test proves nothing")
	default:
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	timeout := time.After(15 * time.Second)
	select {
	case <-gone:
	case <-timeout:
		t.Fatal("the check did not stop at shutdown")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("run: %v", err)
		}
	case <-timeout:
		t.Fatal("the server did not stop")
	}
}
