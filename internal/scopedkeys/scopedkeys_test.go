package scopedkeys

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	set := &Set{Keys: []Key{{Name: "x", Key: "bnyscpd_very-secret"}}}
	sealed, err := Seal(testAccountKey, Header{Batch: "b1", Expires: now}, set)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("bnyscpd")) || bytes.Contains(sealed, []byte(testAccountKey)) {
		t.Fatal("the file shows a key")
	}
	h, got, err := Open(testAccountKey, sealed)
	if err != nil || h.Batch != "b1" || !h.Expires.Equal(now) {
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
}

func TestVariants(t *testing.T) {
	keys := variants()
	if len(keys) != 32 { // 31 combinations + another product
		t.Fatalf("%d variants, want 32", len(keys))
	}
	seen := map[string]bool{}
	for i, k := range keys {
		if seen[k.Name] {
			t.Errorf("%s is there twice", k.Name)
		}
		seen[k.Name] = true
		// The full key, then 6 keys with one permission, then the rest.
		if single := len(k.Permissions) == 1; single != (i >= 1 && i < 7) {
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
	if result.Created != 32 || len(set.Keys) != 32 || result.LimitReached || result.Works == 0 || result.Stops == 0 {
		t.Errorf("result = %+v", result)
	}
	if !slices.Equal(result.WildcardOnly, []string{"DnsZone.Create"}) {
		t.Errorf("wildcard only: %v", result.WildcardOnly)
	}
	if names := keyNames(t, c); len(names) != 32 { // the canary is gone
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
	if want := (1+32+5)*len(calls()) + len(deletions); r.Requests != want {
		t.Errorf("%d requests, want %d", r.Requests, want)
	}
	if after := mock.GetState(); !reflect.DeepEqual(before, after) {
		t.Errorf("the check left something: %v -> %v", before, after)
	}
	if n := len(keyNames(t, c)); n != 32 {
		t.Errorf("%d keys after the check, want the 32 in the file", n)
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
	i := slices.IndexFunc(set.Keys, func(k Key) bool { return k.Name == "all-RU" })
	special := set.Keys[i].Key
	export := func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/export") }
	tests := map[string]struct {
		handler func(w http.ResponseWriter, r *http.Request) bool
		want    string
		count   int
	}{
		"accepts more": {func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/statistics") {
				_, _ = w.Write([]byte(`{}`))
				return true
			}
			return false
		}, "bunny.net does not refuse the key, mockbunny refuses it", 2},
		"accepts less": {func(w http.ResponseWriter, r *http.Request) bool {
			if export(r) {
				w.WriteHeader(http.StatusForbidden)
				return true
			}
			return false
		}, "bunny.net refuses the key, mockbunny does not refuse it", 2},
		"other refusal": {func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodPost && r.URL.Path == "/dnszone" {
				w.WriteHeader(http.StatusUnauthorized)
				return true
			}
			return false
		}, "refused in another way, 1 times. bunny.net: 401 ``, mockbunny: 403", 1},
		"other status": {func(w http.ResponseWriter, r *http.Request) bool {
			if export(r) {
				w.WriteHeader(http.StatusTeapot)
				return true
			}
			return false
		}, "status 418, but 200 with the account key", 2},
		"no answer": {func(_ http.ResponseWriter, r *http.Request) bool {
			if export(r) {
				panic(http.ErrAbortHandler)
			}
			return false
		}, "no answer", 2},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			front(t, mock, c, func(w http.ResponseWriter, r *http.Request) bool {
				return r.Header.Get("AccessKey") == special && tt.handler(w, r)
			})
			r, err := Check(context.Background(), c, h, set, now)
			if err != nil {
				t.Fatal(err)
			}
			if len(r.Findings) != tt.count {
				t.Errorf("%d findings, want %d: %q", len(r.Findings), tt.count, r.Findings)
			}
			for _, f := range r.Findings {
				if !strings.Contains(f, tt.want) {
					t.Errorf("finding %q, want %q", f, tt.want)
				}
			}
		})
	}
}

// TestCheck_LeavesNothing: a check that breaks, or a leftover of one that was
// killed, leaves no zones and keys in the account. Others stay.
func TestCheck_LeavesNothing(t *testing.T) {
	mock, c := newMock(t)
	mock.AddZone("someone-elses.example")
	mock.AddZone("a-20200101-bapkeys.xyz")
	ctx := context.Background()
	_, _, h, set := create(t, c, now, "")
	if _, err := c.createKey(ctx, zonePrefix+"20200101000000-a-R", now, []string{"DnsZone.Read"}, "dnszone", []string{"2"}); err != nil {
		t.Fatal(err)
	}
	direct := *c
	reply := func(status int, body string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { w.WriteHeader(status); _, _ = w.Write([]byte(body)) }
	}
	for name, tt := range map[string]struct {
		method, path string
		after        int
		reply        func(http.ResponseWriter)
		want         string // "" = succeeds
	}{
		"zone A":         {"POST", "/dnszone", 0, reply(401, "oops"), "status 401"},
		"zone B":         {"POST", "/dnszone", 1, reply(201, "{}"), "without an ID"},
		"permissions":    {"GET", "/apikey/scoped/permissions", 0, reply(401, "oops"), "status 401"},
		"no DNS":         {"GET", "/apikey/scoped/permissions", 0, reply(200, "{}"), "does not list"},
		"third key":      {"POST", "/apikey/scoped", 2, reply(401, "oops"), "status 401"},
		"key refused":    {"POST", "/apikey/scoped", 3, reply(400, `{"ErrorKey":"scopedapikey.validation"}`), ""},
		"clean-up fails": {"GET", "/apikey/scoped", 0, reply(401, "oops"), "status 401"},
	} {
		t.Run(name, func(t *testing.T) {
			seen := 0
			front(t, mock, c, func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != tt.method || r.URL.Path != tt.path || r.Header.Get("AccessKey") != testAccountKey {
					return false
				}
				seen++
				if seen != tt.after+1 {
					return false
				}
				tt.reply(w)
				return true
			})
			r, err := Check(ctx, c, h, set, now)
			switch {
			case tt.want == "" && (err != nil || len(r.Findings) != 1 || !strings.Contains(r.Findings[0], "`a-D` for one zone was not made")):
				t.Errorf("report %+v, %v", r, err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("error %v, want %q", err, tt.want)
			}
			if name == "clean-up fails" {
				return // stopped before it made anything
			}
			if zones := mock.GetState(); len(zones) != 1 || zones[1].Domain != "someone-elses.example" {
				t.Errorf("zones left: %v", zones)
			}
			if names := keyNames(t, &direct); len(names) != 32 {
				t.Errorf("%d keys left, want 32", len(names))
			}
		})
	}
}

// TestCheck_ZoneKeyNeverWorks: also then nothing is left.
func TestCheck_ZoneKeyNeverWorks(t *testing.T) {
	mock, c := newMock(t)
	_, _, h, set := create(t, c, now, "")
	front(t, mock, c, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("AccessKey") == testAccountKey {
			return false
		}
		w.WriteHeader(http.StatusUnauthorized)
		return true
	})
	if _, err := Check(context.Background(), c, h, set, now); err == nil || !strings.Contains(err.Error(), "does not work") {
		t.Errorf("error: %v", err)
	}
	if n := len(mock.GetState()); n != 0 {
		t.Errorf("%d zones left", n)
	}
}

func TestCheck_CannotRun(t *testing.T) {
	mock, c := newMock(t)
	_, _, h, set := create(t, c, now, "")
	run := func() error {
		_, err := Check(context.Background(), c, h, set, now)
		return err
	}
	front(t, mock, c, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/export") {
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		return false
	})
	r, err := Check(context.Background(), c, h, set, now)
	if err != nil || len(r.Findings) != 2 || !strings.Contains(r.Findings[0], "refused with the account key") {
		t.Errorf("one call refused with the account key: %+v %v", r, err)
	}
	front(t, mock, c, func(w http.ResponseWriter, r *http.Request) bool {
		missing := r.URL.Path == "/dnszone/2000000000"
		cleanUp := r.Method == http.MethodDelete && strings.Count(r.URL.Path, "/") == 2 && !missing
		if strings.HasPrefix(r.URL.Path, "/apikey") || cleanUp || r.URL.RawQuery != "" || missing && r.Method == http.MethodGet {
			return false
		}
		if r.Method == http.MethodPost && r.URL.Path == "/dnszone" && len(mock.GetState()) < 2 {
			return false
		}
		w.WriteHeader(http.StatusForbidden)
		return true
	})
	if err := run(); err == nil || !strings.Contains(err.Error(), "no call works with the account key") {
		t.Errorf("the account key can do nothing: %v", err)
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
	if result.Deleted != 32 {
		t.Errorf("deleted %d keys, want the 32 of the abandoned batch", result.Deleted)
	}
	if n := len(keyNames(t, c)); n != 3+2*32 {
		t.Errorf("%d keys, want ours twice and three others", n)
	}
	r, err := Check(ctx, c, third, set, now)
	if err != nil || r.Deleted != 32 {
		t.Fatalf("check deleted %d keys (%v), want the 32 of the old batch", r.Deleted, err)
	}
	names := keyNames(t, c)
	if len(names) != 3+32 || !slices.Contains(names, "customer key") || !slices.Contains(names, "bunnyproxytestkey") {
		t.Errorf("keys left: %v", names)
	}
}

func TestCreate_LimitReached(t *testing.T) {
	mock, c := newMock(t)
	mock.SetScopedKeyLimit(12)
	_, result, h, set := create(t, c, now, "")
	if !result.LimitReached || len(set.Keys) != 7 || result.Created != 7 || set.Keys[0].Name != FullKeyName {
		t.Errorf("result %+v, %d keys", result, len(set.Keys))
	}
	if !strings.Contains(result.Markdown(), "limit on the number of keys was reached") {
		t.Error("the limit is not in the report")
	}
	// The check still has room for its five keys.
	r, err := Check(context.Background(), c, h, set, now)
	if err != nil || len(r.Findings) != 0 {
		t.Errorf("check: %+v %v", r, err)
	}
	mock.SetScopedKeyLimit(9)
	r, err = Check(context.Background(), c, h, set, now)
	if err != nil || r.Keys != 9 || len(r.Findings) != 3 || !strings.Contains(r.Findings[0], "limit_reached") {
		t.Errorf("check without room: %+v %v", r, err)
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
		"list keys":           {"GET", "/apikey/scoped", 0, reply(401, "oops"), "status 401: oops"},
		"canary not made":     {"POST", "/apikey/scoped", 0, reply(401, "oops"), "status 401"},
		"key does not parse":  {"POST", "/apikey/scoped", 0, reply(200, `bnyscpd_secret`), "not the expected JSON"},
		"key is empty":        {"POST", "/apikey/scoped", 0, reply(200, `{}`), "without an ID or key"},
		"canary not deleted":  {"DELETE", "/apikey/scoped/", 0, reply(403, "no"), "status 403"},
		"429 half-way":        {"POST", "/apikey/scoped", 20, reply(429, "slow down"), ""},
		"breaks half-way":     {"POST", "/apikey/scoped", 20, reply(401, "oops"), "status 401"},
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
				if name == "429 half-way" { // repeated: no key is lost
					if err != nil || result.Created != 32 || len(keyNames(t, &direct)) != 32 {
						t.Fatalf("result %+v, %v", result, err)
					}
					return
				}
				if err != nil || result.Created != 31 || len(result.Refused) != 1 || !strings.Contains(result.Markdown(), "needs all zones") {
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

// TestCheck_TemporaryAnswers: "try again" answers never count as an answer
// about the key, and only cost patience when they go away.
func TestCheck_TemporaryAnswers(t *testing.T) {
	for _, status := range []int{http.StatusConflict, http.StatusTooManyRequests, http.StatusInternalServerError} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			mock, c := newMock(t)
			_, _, h, set := create(t, c, now, "")
			set.Keys = set.Keys[:3]
			var mu sync.Mutex
			seen := map[string]int{}
			front(t, mock, c, func(w http.ResponseWriter, r *http.Request) bool {
				mu.Lock()
				defer mu.Unlock()
				// Counted per key: Check sends the calls of several keys at a
				// time, so with one count for all of them a key could get the
				// temporary answer at every attempt.
				request := r.Header.Get("AccessKey") + r.Method + r.URL.Path
				seen[request]++
				if r.Method != http.MethodDelete || seen[request]%2 == 0 {
					return false
				}
				w.WriteHeader(status) // every other DELETE of a key
				return true
			})
			r, err := Check(context.Background(), c, h, set, now)
			if err != nil || len(r.Findings) != 0 {
				t.Errorf("passing: %+v %v", r, err)
			}

			special := set.Keys[0].Key // all permissions
			front(t, mock, c, func(w http.ResponseWriter, r *http.Request) bool {
				if r.Header.Get("AccessKey") != special || r.Method != http.MethodDelete || !strings.HasSuffix(r.URL.Path, "/dnssec") {
					return false
				}
				w.WriteHeader(status)
				return true
			})
			r, err = Check(context.Background(), c, h, set, now)
			if err != nil || len(r.Findings) != 2 || !strings.Contains(r.Findings[0], "no answer") {
				t.Errorf("lasting: %+v %v", r, err)
			}
		})
	}
}

// TestCheck_CleanUpFails: the report is not lost, and the rest is still
// cleaned up.
func TestCheck_CleanUpFails(t *testing.T) {
	mock, c := newMock(t)
	_, _, h, set := create(t, c, now, "")
	direct := *c
	first := ""
	front(t, mock, c, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodDelete || !strings.HasPrefix(r.URL.Path, "/apikey/") {
			return false
		}
		if first == "" {
			first = r.URL.Path
		}
		if r.URL.Path != first {
			return false
		}
		w.WriteHeader(http.StatusForbidden)
		return true
	})
	r, err := Check(context.Background(), c, h, set, now)
	if err == nil || !strings.Contains(err.Error(), "clean-up") || r == nil || r.Requests == 0 {
		t.Fatalf("report %+v, error %v", r, err)
	}
	if n := len(keyNames(t, &direct)); n != 33 {
		t.Errorf("%d keys, want the 32 in the file and the one that could not be deleted", n)
	}
	if n := len(mock.GetState()); n != 0 {
		t.Errorf("%d zones left", n)
	}

	// Later: Clean removes it, and the keys of a cancelled Create on request.
	create(t, &direct, now.Add(time.Hour), h.Batch)
	if err := CleanCheck(context.Background(), &direct); err != nil || len(keyNames(t, &direct)) != 64 {
		t.Errorf("clean: %v, %d keys, want both batches", err, len(keyNames(t, &direct)))
	}
	if err := CleanCreate(context.Background(), &direct, h.Batch); err != nil || len(keyNames(t, &direct)) != 32 {
		t.Errorf("clean -unused-keys: %v, %d keys, want the 32 in the file", err, len(keyNames(t, &direct)))
	}
}

// TestCheck_RealRequests looks at what the check sends to bunny.net.
func TestCheck_RealRequests(t *testing.T) {
	mock, c := newMock(t)
	_, _, h, set := create(t, c, now, "")
	set.Keys = set.Keys[:8]
	var writes, zoneKeys, deletedA atomic.Int32
	front(t, mock, c, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet {
			return false
		}
		if n := writes.Add(1); n > 1 {
			t.Errorf("%d changes at the same time", n)
		}
		defer writes.Add(-1)
		time.Sleep(100 * time.Microsecond)
		if r.Method == http.MethodPost && r.URL.Path == "/apikey/scoped" {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var req struct{ Expiry time.Time }
			// Shorter, and bunny.net may mail that the key is about to expire.
			if json.Unmarshal(body, &req) != nil || req.Expiry.Before(now.Add(90*24*time.Hour)) {
				t.Errorf("key for one zone: %s", body)
			}
			zoneKeys.Add(1)
		}
		if r.Method == http.MethodDelete && r.Header.Get("AccessKey") == testAccountKey && strings.Count(r.URL.Path, "/") == 3 {
			// Deleted, but the answer says it was gone already.
			mock.Handler().ServeHTTP(httptest.NewRecorder(), r)
			w.WriteHeader(http.StatusNotFound)
			return true
		}
		// The key for deleting zone A: deletions[1] is its first permitted DELETE.
		if r.Method == http.MethodDelete && r.Header.Get("AccessKey") != testAccountKey && strings.Count(r.URL.Path, "/") == 2 {
			rec := httptest.NewRecorder()
			mock.Handler().ServeHTTP(rec, r)
			if rec.Code == http.StatusNoContent && deletedA.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				return true
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return true
		}
		return false
	})
	r, err := Check(context.Background(), c, h, set, now)
	if err != nil {
		t.Fatal(err)
	}
	if zoneKeys.Load() != 5 {
		t.Errorf("%d keys made, want 5 (one e-mail each)", zoneKeys.Load())
	}
	if len(r.Findings) != 1 || !strings.Contains(r.Findings[0], "key `a-D`, `DELETE /dnszone/{A}`: status 400") {
		t.Errorf("findings: %q, want only the failed deletion of zone A", r.Findings)
	}
}

// TestCheck_GivesUpOnACall: a call that keeps failing does not use up the time
// for the rest.
func TestCheck_GivesUpOnACall(t *testing.T) {
	mock, c := newMock(t)
	_, _, h, set := create(t, c, now, "")
	var tried atomic.Int32
	front(t, mock, c, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("AccessKey") == testAccountKey || !strings.HasSuffix(r.URL.Path, "/statistics") {
			return false
		}
		tried.Add(1)
		w.WriteHeader(http.StatusConflict)
		return true
	})
	r, err := Check(context.Background(), c, h, set, now)
	if err != nil {
		t.Fatal(err)
	}
	// Two zones; three keys, and at most three more that were already busy.
	if n := tried.Load(); n > 2*6*maxAttempts {
		t.Errorf("%d attempts", n)
	}
	skipped := 0
	for _, f := range r.Findings {
		if strings.Contains(f, "skipped for the other keys") {
			skipped++
		}
	}
	if skipped != 2 {
		t.Errorf("findings: %q", r.Findings)
	}
}

func TestClient_Retry(t *testing.T) {
	calls, status := 0, http.StatusTooManyRequests
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls < 3 {
			w.WriteHeader(status)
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
	if _, err := c.do(context.Background(), "k", http.MethodPost, "/", "", false); err != nil || calls != 3 {
		t.Errorf("429 not repeated: %d calls, %v", calls, err)
	}
	status = http.StatusBadGateway
	calls = 0
	if _, err := c.do(context.Background(), "k", http.MethodPost, "/", "", false); err == nil || calls != 1 {
		t.Errorf("repeated though it may have been carried out: %d calls, %v", calls, err)
	}
	c.BaseURL = "://"
	if _, err := c.do(context.Background(), "k", http.MethodGet, "/", "", false); err == nil {
		t.Error("no error for a bad URL")
	}
}

// TestClient_NoRedirects: a redirect is an error; the account key does not
// go to another server.
func TestClient_NoRedirects(t *testing.T) {
	received := 0
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { received++ }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	for _, client := range []*http.Client{nil, {}} {
		c := &Client{BaseURL: srv.URL, AccountKey: "k", HTTP: client, Pause: time.Millisecond}
		err := c.account(context.Background(), http.MethodPost, "/apikey", map[string]string{"Name": "n"}, nil)
		if err == nil || !strings.Contains(err.Error(), "status 307") || received != 0 {
			t.Errorf("error %v, the other server received %d requests", err, received)
		}
	}
}
