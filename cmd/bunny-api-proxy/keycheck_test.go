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
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/storage"
	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

// The test keys have a letter in every 4 characters, so that no part of them
// can be in the log by chance, for example in a timestamp or a port number.
const (
	checkAccountKey = "7f3a91c4-5d2e-48b6"
	checkScopedKey  = scopedKeyPrefix + "qx7wzk9jvq"
)

// storeWithTokens is a database with one scoped token per list of zones, and
// an admin token.
func storeWithTokens(t *testing.T, tokens ...[]int64) *storage.SQLiteStorage {
	t.Helper()
	store, err := storage.New(filepath.Join(t.TempDir(), "proxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.CreateToken(t.Context(), "admin", true, "hash-admin"); err != nil {
		t.Fatal(err)
	}
	for i, zones := range tokens {
		token, err := store.CreateToken(t.Context(), "scoped", false, fmt.Sprintf("hash-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range zones {
			if _, err := store.AddPermissionForToken(t.Context(), token.ID, &storage.Permission{
				ZoneID: id, AllowedActions: []string{"add_record"}, RecordTypes: []string{"TXT"}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	return store
}

// runKeyCheck runs the check without tokens and returns its only log line.
func runKeyCheck(t *testing.T, baseURL, key string, httpClient *http.Client) map[string]any {
	t.Helper()
	return runKeyCheckWithStore(t, baseURL, key, httpClient, storeWithTokens(t))
}

// runKeyCheckWithStore runs the check and returns its only log line. The key
// must not be in the log.
func runKeyCheckWithStore(t *testing.T, baseURL, key string, httpClient *http.Client, store tokenLister) map[string]any {
	t.Helper()
	var logs bytes.Buffer
	client := bunny.NewClient(key, bunny.WithBaseURL(baseURL), bunny.WithHTTPClient(httpClient))
	checkBunnyKey(context.Background(), client, store, key, slog.New(slog.NewJSONHandler(&logs, nil)))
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
	const scoped = checkScopedKey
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
		{name: "too many requests", key: scoped, level: "WARN", keyType: "scoped",
			setup:   func(m *mockbunny.Server) { m.SetRateLimit(0) },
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
	checkBunnyKey(ctx, bunny.NewClient(checkAccountKey, bunny.WithBaseURL(url)), storeWithTokens(t), checkAccountKey,
		slog.New(slog.NewJSONHandler(&logs, nil)))
	if logs.Len() != 0 {
		t.Errorf("log after shutdown: %s", logs.String())
	}
}

// TestCheckBunnyKey_TokenZones: a key that may not list zones is tried on the
// zones of the tokens. The log says in one line which zones it can read, and
// does not promise that changes work.
func TestCheckBunnyKey_TokenZones(t *testing.T) {
	const deleted = 999
	const notPromised = "change them was not checked"
	t.Setenv("BUNNY_API_KEY", checkAccountKey) // read by mockbunny.New
	for _, tc := range []struct {
		name                  string
		permission            string
		covered               []int64
		tokens                [][]int64
		ok, refused, notFound []any
		msgParts, notInMsg    []string
	}{
		{"all token zones", mockbunny.PermissionRead, []int64{1, 2}, [][]int64{{2, 1}, {1}}, []any{1., 2.}, []any{}, []any{},
			[]string{notPromised}, []string{"do not work", "It lacks"}},
		{"one of two token zones", mockbunny.PermissionUpdate, []int64{1}, [][]int64{{1}, {2}}, []any{1.}, []any{2.}, []any{},
			[]string{notPromised, "Tokens for zones_refused do not work with this key"}, []string{"It lacks", "zones_not_found"}},
		{"no token zone", mockbunny.PermissionRead, []int64{3}, [][]int64{{1, 2}}, []any{}, []any{1., 2.}, []any{},
			[]string{"DnsZone.Read or DnsZone.Update", "Tokens for zones_refused do not work"}, []string{"It can read"}},
		{"no permission", mockbunny.PermissionStatistics, nil, [][]int64{{1}}, []any{}, []any{1.}, []any{},
			[]string{"DnsZone.Read or DnsZone.Update", "IP address"}, []string{"It can read"}},
		{"no tokens yet", mockbunny.PermissionRead, []int64{1}, nil, []any{}, []any{}, []any{},
			[]string{"DnsZone.Read or DnsZone.Update", "limited to selected zones", "IP address"}, []string{"It can read", "Tokens for"}},
		{"only a deleted zone", mockbunny.PermissionRead, []int64{1, deleted}, [][]int64{{deleted}}, []any{}, []any{}, []any{float64(deleted)},
			[]string{"Tokens for zones_not_found do not work"}, []string{"It lacks", "It can read", "zones_refused"}},
		{"deleted zone", mockbunny.PermissionRead, []int64{1, deleted}, [][]int64{{1, deleted}}, []any{1.}, []any{}, []any{float64(deleted)},
			[]string{"Tokens for zones_not_found do not work"}, []string{"zones_refused"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockbunny.New()
			defer mock.Close()
			for i := range 3 {
				mock.AddZone(fmt.Sprintf("zone%d.example", i+1)) // IDs 1, 2 and 3
			}
			mock.AddScopedKey(mockbunny.ScopedKey{Key: checkScopedKey, Permissions: []string{tc.permission}, ZoneIDs: tc.covered})
			line := runKeyCheckWithStore(t, mock.URL(), checkScopedKey, http.DefaultClient, storeWithTokens(t, tc.tokens...))
			if line["level"] != "WARN" {
				t.Errorf("level %v, want WARN", line["level"])
			}
			for field, want := range map[string][]any{"zones_ok": tc.ok, "zones_refused": tc.refused, "zones_not_found": tc.notFound} {
				if !reflect.DeepEqual(line[field], any(want)) {
					t.Errorf("%s = %v, want %v", field, line[field], want)
				}
			}
			for _, field := range []string{"zones_not_checked", "error"} {
				if v, found := line[field]; found {
					t.Errorf("unexpected %s = %v", field, v)
				}
			}
			msg, _ := line["msg"].(string)
			for _, part := range append(tc.msgParts, "cannot list all zones") {
				if !strings.Contains(msg, part) {
					t.Errorf("message does not contain %q: %s", part, msg)
				}
			}
			for _, part := range tc.notInMsg {
				if strings.Contains(msg, part) {
					t.Errorf("message contains %q: %s", part, msg)
				}
			}
		})
	}
}

// limitedBunny refuses the zone list and answers zones by ID with zone. It
// fails the test for a request that is not a GET, or while another one is
// still open.
func limitedBunny(t *testing.T, zone http.HandlerFunc) (url string, asked *[]string) {
	t.Helper()
	asked = &[]string{}
	var open atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || open.Add(1) != 1 {
			t.Errorf("%s %s: want only reads, one at a time", r.Method, r.URL)
		}
		defer open.Add(-1)
		if r.URL.Path == "/dnszone" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		*asked = append(*asked, r.URL.Path)
		zone(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, asked
}

// TestCheckBunnyKey_ManyZones: at most 20 zones are read, one at a time.
func TestCheckBunnyKey_ManyZones(t *testing.T) {
	url, asked := limitedBunny(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) })
	zones := make([]int64, 25)
	for i := range zones {
		zones[i] = int64(i + 1)
	}
	line := runKeyCheckWithStore(t, url, checkScopedKey, http.DefaultClient, storeWithTokens(t, zones))
	ok, _ := line["zones_ok"].([]any)
	if len(*asked) != 20 || len(ok) != 20 || line["zones_not_checked"] != 5. {
		t.Errorf("asked for %d zones, log %v; want 20 checked and 5 not", len(*asked), line)
	}
}

// TestCheckBunnyKey_ZoneFails: when bunny.net does not answer normally, the
// check stops and says how many zones it did not check.
func TestCheckBunnyKey_ZoneFails(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusTooManyRequests} {
		url, asked := limitedBunny(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/dnszone/2" {
				w.WriteHeader(status)
				return
			}
			_, _ = io.WriteString(w, `{}`)
		})
		line := runKeyCheckWithStore(t, url, checkScopedKey, http.DefaultClient, storeWithTokens(t, []int64{1, 2, 3}))
		if len(*asked) != 2 || !reflect.DeepEqual(line["zones_ok"], any([]any{1.})) || !reflect.DeepEqual(line["zones_refused"], any([]any{})) ||
			line["zones_not_checked"] != 2. || line["error"] == nil {
			t.Errorf("%d: asked %v, log %v; want zone 1 ok, 2 zones not checked and the error", status, *asked, line)
		}
	}
}

// TestCheckBunnyKey_RefusalText: the line has bunny.net's text of a 403. One
// that does not name the key goes first, whether the list or a zone got it.
// The text cannot add a line or a field to the log.
func TestCheckBunnyKey_RefusalText(t *testing.T) {
	const byKey = `{"ErrorKey":"scopedApiKey.forbidden","Message":"No permission."}`
	const other = `{"ErrorKey":"gateway","Message":"x\n{\"level\":\"INFO\"}\",\"zones_ok\":[7]"}`
	const otherMessage = "x\n{\"level\":\"INFO\"}\",\"zones_ok\":[7]"
	for _, tc := range []struct {
		name, list, zone1, zone2 string
		wantKey, wantMessage     string
	}{
		{"all name the key", byKey, byKey, byKey, "scopedApiKey.forbidden", "No permission."},
		{"only the list does not", other, byKey, byKey, "gateway", otherMessage},
		{"only the first zone does not", byKey, other, byKey, "gateway", otherMessage},
		{"only the second zone does not", byKey, byKey, other, "gateway", otherMessage},
		{"no structured answer", byKey, "<html>", other, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, map[string]string{"/dnszone": tc.list, "/dnszone/1": tc.zone1, "/dnszone/2": tc.zone2}[r.URL.Path])
			}))
			defer srv.Close()
			line := runKeyCheckWithStore(t, srv.URL, checkScopedKey, http.DefaultClient, storeWithTokens(t, []int64{1, 2}))
			if line["error_key"] != tc.wantKey || line["error_message"] != tc.wantMessage {
				t.Errorf("error key %q and message %q, want %q and %q", line["error_key"], line["error_message"], tc.wantKey, tc.wantMessage)
			}
			msg, _ := line["msg"].(string)
			if !reflect.DeepEqual(line["zones_refused"], any([]any{1., 2.})) || !reflect.DeepEqual(line["zones_ok"], any([]any{})) ||
				!strings.Contains(msg, "or something between the proxy and bunny.net refused the request") {
				t.Errorf("log %v, want both zones refused and all causes", line)
			}
		})
	}
}

// TestCheckBunnyKey_FirstZoneFails: without any answer about a zone, the log
// does not say what the key lacks.
func TestCheckBunnyKey_FirstZoneFails(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusBadGateway} {
		url, _ := limitedBunny(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		line := runKeyCheckWithStore(t, url, checkScopedKey, http.DefaultClient, storeWithTokens(t, []int64{1, 2}))
		msg, _ := line["msg"].(string)
		if strings.Contains(msg, "It lacks") || !strings.Contains(msg, "Not all zones of the tokens could be checked") ||
			line["zones_not_checked"] != 2. || line["error"] == nil {
			t.Errorf("%d: log %v", status, line)
		}
	}
}

// zoneZeroStore has a permission for zone 0 next to the others. No version
// could store one, but another program can have written it into the database.
type zoneZeroStore struct{ tokenLister }

func (s zoneZeroStore) GetPermissionsForToken(ctx context.Context, id int64) ([]*storage.Permission, error) {
	perms, err := s.tokenLister.GetPermissionsForToken(ctx, id)
	return append(perms, &storage.Permission{ZoneID: 0}), err
}

// TestCheckBunnyKey_ZoneZero: zone 0 is not a zone. The check does not ask
// bunny.net for it, so the log does not name it as a zone that is missing.
func TestCheckBunnyKey_ZoneZero(t *testing.T) {
	url, asked := limitedBunny(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) })
	runKeyCheckWithStore(t, url, checkScopedKey, http.DefaultClient, zoneZeroStore{storeWithTokens(t, []int64{1})})
	if want := []string{"/dnszone/1"}; !slices.Equal(*asked, want) {
		t.Errorf("asked %v, want %v", *asked, want)
	}
}

// TestCheckBunnyKey_StoreFails: the tokens cannot be read.
func TestCheckBunnyKey_StoreFails(t *testing.T) {
	url, asked := limitedBunny(t, nil)
	store := storeWithTokens(t, []int64{1})
	_ = store.Close()
	line := runKeyCheckWithStore(t, url, checkScopedKey, http.DefaultClient, store)
	if msg, _ := line["msg"].(string); len(*asked) != 0 || line["level"] != "WARN" || line["error"] == nil || strings.Contains(msg, "It lacks") {
		t.Errorf("asked %v, log %v; want a warning with the error, and not what the key lacks", *asked, line)
	}
}

// TestCheckBunnyKey_ShutdownWhileReadingZones: like TestCheckBunnyKey_Shutdown,
// in the second half of the check.
func TestCheckBunnyKey_ShutdownWhileReadingZones(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	url, asked := limitedBunny(t, func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	})
	var logs bytes.Buffer
	checkBunnyKey(ctx, bunny.NewClient(checkScopedKey, bunny.WithBaseURL(url)), storeWithTokens(t, []int64{1, 2}), checkScopedKey,
		slog.New(slog.NewJSONHandler(&logs, nil)))
	if logs.Len() != 0 || len(*asked) != 1 {
		t.Errorf("asked %v, log after shutdown: %s", *asked, logs.String())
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
