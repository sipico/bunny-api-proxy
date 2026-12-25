package scopedkeys

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

const testAccountKey = "account-key-of-the-test"

var now = time.Date(2099, 1, 2, 3, 4, 5, 0, time.UTC)

func newMock(t *testing.T) (*mockbunny.Server, *Client) {
	t.Helper()
	t.Setenv("BUNNY_API_KEY", testAccountKey) // read by mockbunny.New
	mock := mockbunny.New()
	t.Cleanup(mock.Close)
	return mock, &Client{BaseURL: mock.URL(), AccountKey: testAccountKey, Pause: time.Millisecond}
}

// front puts a handler before the mock; it returns true when it answered.
func front(t *testing.T, mock *mockbunny.Server, c *Client, h func(w http.ResponseWriter, r *http.Request) bool) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h(w, r) {
			mock.Handler().ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c.BaseURL = srv.URL
}

func create(t *testing.T, c *Client, at time.Time, keep string) ([]byte, *Creation, Header, *Set) {
	t.Helper()
	sealed, result, err := Create(context.Background(), c, at, keep)
	if err != nil {
		t.Fatal(err)
	}
	h, set, err := Open(testAccountKey, sealed)
	if err != nil {
		t.Fatal(err)
	}
	return sealed, result, h, set
}

func keyNames(t *testing.T, c *Client) []string {
	t.Helper()
	keys, err := c.listKeys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(keys))
	for _, k := range keys {
		names = append(names, k.Name)
	}
	return names
}

func TestSealOpen(t *testing.T) {
	set := &Set{ZoneA: Zone{ID: 7, Domain: domainA}, Keys: []Key{{Name: "x", Key: "bnyscpd_very-secret"}}}
	sealed, err := Seal(testAccountKey, Header{Batch: "b1", Expires: now}, set)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("bnyscpd")) || bytes.Contains(sealed, []byte(testAccountKey)) {
		t.Fatal("the file shows a key")
	}
	h, got, err := Open(testAccountKey, sealed)
	if err != nil || h.Batch != "b1" || !h.Expires.Equal(now) || got.ZoneA.ID != 7 {
		t.Fatalf("Open = %+v %+v %v", h, got, err)
	}
	if k, err := got.Get("x"); err != nil || k != "bnyscpd_very-secret" {
		t.Errorf("Get(x) = %q %v", k, err)
	}
	if _, err := got.Get("y"); err == nil {
		t.Error("Get of an unknown key succeeded")
	}
	again, _ := Seal(testAccountKey, Header{Batch: "b1", Expires: now}, set)
	if bytes.Equal(sealed, again) {
		t.Error("two files are the same: salt or nonce is reused")
	}

	if _, _, err := Open("another key", sealed); !errors.Is(err, ErrCannotOpen) {
		t.Errorf("wrong key: %v", err)
	}
	// The readable part is protected too.
	if _, _, err := Open(testAccountKey, bytes.Replace(sealed, []byte(`"b1"`), []byte(`"b2"`), 1)); !errors.Is(err, ErrCannotOpen) {
		t.Errorf("changed batch: %v", err)
	}
	for name, bad := range map[string]string{
		"no JSON": "x", "version": `{"version":9}`, "no nonce": `{"version":1}`,
	} {
		if _, _, err := Open(testAccountKey, []byte(bad)); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
	if _, _, err := Open("", sealed); err == nil {
		t.Error("opened without a key")
	}
	if _, err := Seal("", Header{}, set); err == nil {
		t.Error("sealed without a key")
	}
	// The batch can be read without the account key.
	if h, err := ReadHeader(sealed); err != nil || h.Batch != "b1" {
		t.Errorf("ReadHeader = %+v %v", h, err)
	}
	path := filepath.Join(t.TempDir(), "keys.json")
	if _, _, err := OpenFile(testAccountKey, path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file: %v", err)
	}
	if err := os.WriteFile(path, sealed, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, got, err := OpenFile(testAccountKey, path); err != nil || len(got.Keys) != 1 {
		t.Errorf("OpenFile = %+v %v", got, err)
	}
	if _, err := ReadHeader([]byte("x")); err == nil {
		t.Error("read the header of nonsense")
	}
}

func TestVariants(t *testing.T) {
	keys := variants()
	if len(keys) != 63 { // 31 combinations x 2 zone scopes + another product
		t.Fatalf("%d variants, want 63", len(keys))
	}
	seen := map[string]bool{}
	for i, k := range keys {
		if seen[k.Name] {
			t.Errorf("%s is there twice", k.Name)
		}
		seen[k.Name] = true
		// 2 full keys, then 11 keys with one permission, then the rest.
		if single := len(k.Permissions) == 1; single != (i >= 2 && i < 13) {
			t.Errorf("%s is number %d", k.Name, i)
		}
	}
	if keys[0].Name != FullKeyName {
		t.Errorf("first key is %s", keys[0].Name)
	}
}

func TestCreateAndCheck(t *testing.T) {
	mock, c := newMock(t)
	mock.AddZone("someone-elses.example")
	sealed, result, h, set := create(t, c, now, "")
	if result.Created != 63 || len(set.Keys) != 63 || result.LimitReached || result.Works == 0 || result.Stops == 0 {
		t.Errorf("result = %+v", result)
	}
	if !slices.Equal(result.WildcardOnly, []string{"DnsZone.Create"}) {
		t.Errorf("wildcard only: %v", result.WildcardOnly)
	}
	if names := keyNames(t, c); len(names) != 63 { // the canary is gone
		t.Errorf("%d keys in the account", len(names))
	}
	for _, k := range set.Keys {
		if !strings.HasPrefix(k.Key, "bnyscpd_") || bytes.Contains(sealed, []byte(k.Key)) || strings.Contains(result.Markdown(), k.Key) {
			t.Fatalf("%s: key missing, or visible outside the encrypted part", k.Name)
		}
	}

	before := mock.GetState()
	r, err := Check(context.Background(), c, h, set, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Findings) != 0 {
		t.Errorf("mockbunny differs from itself: %d findings, first: %s", len(r.Findings), r.Findings[0])
	}
	if want := 64 * len(calls()); r.Requests != want {
		t.Errorf("%d requests, want %d", r.Requests, want)
	}
	after := mock.GetState()
	if len(after) != len(before) {
		t.Errorf("the check changed the number of zones: %d -> %d", len(before), len(after))
	}
	for id, z := range after {
		if len(z.Records) != len(before[id].Records) || z.DnsSecEnabled {
			t.Errorf("the check changed zone %s", z.Domain)
		}
	}
	for _, k := range set.Keys {
		if strings.Contains(r.Markdown(), k.Key) {
			t.Errorf("the report shows key %s", k.Name)
		}
	}
	if !strings.Contains(r.Markdown(), "scopedApiKey.forbidden") || !strings.Contains(r.Markdown(), "None.") {
		t.Errorf("report:\n%s", r.Markdown())
	}

	// Within 30 days of the expiry the check asks for new keys.
	r, err = Check(context.Background(), c, h, set, h.Expires.Add(-29*24*time.Hour))
	if err != nil || len(r.Findings) != 1 || !strings.Contains(r.Findings[0], "expire") {
		t.Errorf("near expiry: %v %v", r, err)
	}
}

// TestCheck_FindsDifferences: bunny.net behaves differently from the mock in
// each of the ways the check looks for.
func TestCheck_FindsDifferences(t *testing.T) {
	mock, c := newMock(t)
	_, _, h, set := create(t, c, now, "")
	find := func(name string) Key {
		i := slices.IndexFunc(set.Keys, func(k Key) bool { return k.Name == name })
		return set.Keys[i]
	}
	set.Keys = []Key{find("a-RU")}
	export := fmt.Sprintf("/dnszone/%d/export", set.ZoneA.ID)
	tests := map[string]struct {
		handler func(w http.ResponseWriter, r *http.Request) bool
		want    string
	}{
		"accepts more": {func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodGet && r.URL.Path == "/dnszone" {
				_, _ = w.Write([]byte(`{"Items":[]}`))
				return true
			}
			return false
		}, "bunny.net accepts the key, mockbunny refuses it"},
		"accepts less": {func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == export {
				w.WriteHeader(http.StatusForbidden)
				return true
			}
			return false
		}, "bunny.net refuses the key, mockbunny accepts it"},
		"other refusal": {func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodPost && r.URL.Path == "/dnszone" {
				w.WriteHeader(http.StatusUnauthorized)
				return true
			}
			return false
		}, "refused in another way"},
		"other status": {func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == export {
				w.WriteHeader(http.StatusTeapot)
				return true
			}
			return false
		}, "status 418, but 200 with the account key"},
		"no answer": {func(_ http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == export {
				panic(http.ErrAbortHandler)
			}
			return false
		}, "no answer"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			front(t, mock, c, func(w http.ResponseWriter, r *http.Request) bool {
				return r.Header.Get("AccessKey") != testAccountKey && tt.handler(w, r)
			})
			r, err := Check(context.Background(), c, h, set, now)
			if err != nil {
				t.Fatal(err)
			}
			if len(r.Findings) != 1 || !strings.Contains(r.Findings[0], tt.want) {
				t.Errorf("findings: %q, want one with %q", r.Findings, tt.want)
			}
		})
	}
}

func TestCheck_CannotRun(t *testing.T) {
	mock, c := newMock(t)
	_, _, h, set := create(t, c, now, "")
	run := func() error {
		_, err := Check(context.Background(), c, h, set, now)
		return err
	}
	moved := *set
	moved.ZoneB.ID = 12345
	if _, err := Check(context.Background(), c, h, &moved, now); err == nil || !strings.Contains(err.Error(), "made for ID 12345") {
		t.Errorf("zone with another ID: %v", err)
	}
	front(t, mock, c, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/export") {
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		return false
	})
	if err := run(); err == nil || !strings.Contains(err.Error(), "with the account key") {
		t.Errorf("account key refused: %v", err)
	}
	front(t, mock, c, func(_ http.ResponseWriter, r *http.Request) bool {
		return r.URL.Path == "/dnszone/2000000000" // 200
	})
	if err := run(); err == nil || !strings.Contains(err.Error(), "should not exist") {
		t.Errorf("the missing zone exists: %v", err)
	}
	c.BaseURL = "http://127.0.0.1:1"
	if err := run(); err == nil {
		t.Error("no error without a server")
	}
}

// TestBatches: the keys in use survive until the new file replaces them, and
// keys that are not ours are never deleted.
func TestBatches(t *testing.T) {
	_, c := newMock(t)
	ctx := context.Background()
	for _, name := range []string{"customer key", "bunnyproxytestkey", "bunnyproxytest-nobatch"} {
		if _, err := c.createKey(ctx, name, now, []string{"DnsZone.Read"}, "dnszone", []string{"*"}); err != nil {
			t.Fatal(err)
		}
	}
	_, _, first, _ := create(t, c, now, "")
	// Never committed:
	create(t, c, now.Add(time.Hour), first.Batch)
	_, result, third, set := create(t, c, now.Add(2*time.Hour), first.Batch)
	if result.Deleted != 63 {
		t.Errorf("deleted %d keys, want the 63 of the abandoned batch", result.Deleted)
	}
	if n := len(keyNames(t, c)); n != 3+2*63 {
		t.Errorf("%d keys, want ours twice and three others", n)
	}
	r, err := Check(ctx, c, third, set, now)
	if err != nil || r.Deleted != 63 {
		t.Fatalf("check deleted %d keys (%v), want the 63 of the old batch", r.Deleted, err)
	}
	names := keyNames(t, c)
	if len(names) != 3+63 || !slices.Contains(names, "customer key") || !slices.Contains(names, "bunnyproxytestkey") {
		t.Errorf("keys left: %v", names)
	}
}

func TestCreate_LimitReached(t *testing.T) {
	mock, c := newMock(t)
	mock.SetScopedKeyLimit(5)
	_, result, _, set := create(t, c, now, "")
	if !result.LimitReached || len(set.Keys) != 5 || set.Keys[0].Name != FullKeyName {
		t.Errorf("result %+v, %d keys", result, len(set.Keys))
	}
	if !strings.Contains(result.Markdown(), "limit on the number of keys was reached") {
		t.Error("the limit is not in the report")
	}
}

// TestCreate_Failures: keys whose value is lost are not left behind.
func TestCreate_Failures(t *testing.T) {
	reply := func(status int, body string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { w.WriteHeader(status); _, _ = w.Write([]byte(body)) }
	}
	tests := map[string]struct {
		method, path string
		after        int // let this many of these requests through first
		reply        func(http.ResponseWriter)
		want         string // "" = succeeds
	}{
		"permissions":         {"GET", "/apikey/scoped/permissions", 0, reply(401, `{"ErrorKey":"unauthorized"}`), "status 401"},
		"no DNS resource":     {"GET", "/apikey/scoped/permissions", 0, reply(200, `{}`), "does not list the permission"},
		"no other product":    {"GET", "/apikey/scoped/permissions", 0, reply(200, `{"dnszone":{"Permissions":{"DnsZone.Read":{}}}}`), "PullZone.Read"},
		"list keys":           {"GET", "/apikey/scoped", 0, reply(500, "oops"), "status 500: oops"},
		"zone search":         {"GET", "/dnszone", 0, reply(500, "oops"), "status 500"},
		"zone create":         {"POST", "/dnszone", 1, reply(400, "no"), "status 400"},
		"zone without ID":     {"POST", "/dnszone", 0, reply(201, `{}`), "without an ID"},
		"canary not made":     {"POST", "/apikey/scoped", 0, reply(500, "oops"), "status 500"},
		"key does not parse":  {"POST", "/apikey/scoped", 0, reply(200, `bnyscpd_secret`), "not the expected JSON"},
		"key is empty":        {"POST", "/apikey/scoped", 0, reply(200, `{}`), "without an ID or key"},
		"canary not deleted":  {"DELETE", "/apikey/scoped/", 0, reply(404, "no"), "status 404"},
		"breaks half-way":     {"POST", "/apikey/scoped", 20, reply(500, "oops"), "status 500"},
		"combination refused": {"POST", "/apikey/scoped", 20, reply(400, `{"ErrorKey":"scopedapikey.validation","Message":"needs all zones"}`), ""},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			mock, c := newMock(t)
			direct := *c
			seen := 0
			front(t, mock, c, func(w http.ResponseWriter, r *http.Request) bool {
				path := r.URL.Path == tt.path || strings.HasSuffix(tt.path, "/") && strings.HasPrefix(r.URL.Path, tt.path)
				if r.Method != tt.method || !path || r.Header.Get("AccessKey") != testAccountKey {
					return false
				}
				seen++
				if seen != tt.after+1 {
					return false
				}
				tt.reply(w)
				return true
			})
			_, result, err := Create(context.Background(), c, now, "")
			if tt.want == "" {
				if err != nil || result.Created != 62 || len(result.Refused) != 1 || !strings.Contains(result.Markdown(), "needs all zones") {
					t.Fatalf("result %+v, %v", result, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %v, want %q", err, tt.want)
			}
			if strings.Contains(err.Error(), "bnyscpd_") {
				t.Errorf("the error shows a key: %v", err)
			}
			if left := keyNames(t, &direct); len(left) != 0 {
				t.Errorf("keys left behind: %v", left)
			}
		})
	}
}

// TestCreate_Canary: a new key that never works stops the run before the other
// keys are made; a deleted key that stays accepted is only reported.
func TestCreate_Canary(t *testing.T) {
	mock, c := newMock(t)
	front(t, mock, c, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("AccessKey") == testAccountKey {
			return false
		}
		w.WriteHeader(http.StatusForbidden)
		return true
	})
	if _, _, err := Create(context.Background(), c, now, ""); err == nil || !strings.Contains(err.Error(), "does not work") {
		t.Errorf("keys that never work: %v", err)
	}
	front(t, mock, c, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("AccessKey") == testAccountKey {
			return false
		}
		_, _ = w.Write([]byte(`{}`))
		return true
	})
	_, result, _, _ := create(t, c, now, "")
	if result.Stops != 0 || !strings.Contains(result.Markdown(), "still worked") {
		t.Errorf("a deleted key that works for ever: %+v", result)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := Create(ctx, c, now, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

func TestClient_Retry(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(strings.Repeat("x", 1000)))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Pause: time.Millisecond}
	a, err := c.do(context.Background(), "k", http.MethodGet, "/", "", true)
	if err != nil || a.Status != http.StatusOK || calls != 3 {
		t.Errorf("status %d after %d calls (%v)", a.Status, calls, err)
	}
	if s := excerpt(a.Body); len(s) != 303 {
		t.Errorf("excerpt has %d bytes", len(s))
	}
	calls = 0
	if a, _ := c.do(context.Background(), "k", http.MethodPost, "/", "", false); a.Status != http.StatusTooManyRequests || calls != 1 {
		t.Errorf("repeated without permission: %d calls", calls)
	}
	c.BaseURL = "://"
	if _, err := c.do(context.Background(), "k", http.MethodGet, "/", "", false); err == nil {
		t.Error("no error for a bad URL")
	}
}
