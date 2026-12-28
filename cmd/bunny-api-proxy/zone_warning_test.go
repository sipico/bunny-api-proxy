package main

// Warnings when a token is created for a zone that the proxy's bunny.net key
// cannot reach (issue #493), through the real stack.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

func newTokenBody(zones ...int64) string {
	ids, _ := json.Marshal(zones)
	return fmt.Sprintf(`{"name":"new","is_admin":false,"zones":%s,"actions":["add_record"],"record_types":["TXT"]}`, ids)
}

func newPermissionBody(zone int64) string {
	return fmt.Sprintf(`{"zone_id":%d,"allowed_actions":["add_record"],"record_types":["TXT"]}`, zone)
}

// wantWarnings checks that an answer has one warning per part, in order, with
// that part in it.
func wantWarnings(t *testing.T, what string, status int, body []byte, parts ...string) {
	t.Helper()
	var answer struct{ Warnings []string }
	if err := json.Unmarshal(body, &answer); status != http.StatusCreated || err != nil {
		t.Fatalf("%s: %d %s, want 201", what, status, body)
	}
	if !slices.EqualFunc(answer.Warnings, parts, strings.Contains) {
		t.Errorf("%s: warnings %q, want one for each of %q", what, answer.Warnings, parts)
	}
	if len(parts) == 0 && strings.Contains(string(body), "warnings") {
		t.Errorf("%s: the field should be left out: %s", what, body)
	}
}

func TestZoneWarnings(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	const missing = 999999
	ids := newMatrixEnv(t) // every new environment has the same IDs
	good, other := ids.allowedZone, ids.otherZone
	refused := func(id int64) string {
		return fmt.Sprintf("zone %d: bunny.net does not let the proxy read this zone", id)
	}
	notFound := func(id int64) string { return fmt.Sprintf("zone %d: bunny.net has no zone with this ID", id) }

	oneZone := upstreamKey(mockbunny.PermissionRead, mockbunny.PermissionUpdate)
	oneZone.ZoneIDs = []int64{good}
	for _, tc := range []struct {
		name  string
		key   *mockbunny.ScopedKey
		zones []int64
		want  []string // for the token with all zones
	}{
		{"account key, zone reachable", nil, []int64{good}, nil},
		{"account key, no such zone", nil, []int64{missing}, []string{notFound(missing)}},
		{"key for one zone, zone reachable", oneZone, []int64{good}, nil},
		{"key for one zone, two others", oneZone, []int64{missing, good, other}, []string{refused(other), refused(missing)}},
		{"key without Read and Update", upstreamKey(mockbunny.PermissionStatistics), []int64{good}, []string{refused(good)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newMatrixEnvWithKey(t, tc.key)
			status, body := e.do(roleAdmin, http.MethodPost, "/admin/api/tokens", newTokenBody(tc.zones...))
			wantWarnings(t, "new token", status, body, tc.want...)
			var created createdToken
			if err := json.Unmarshal(body, &created); err != nil || created.Token == "" {
				t.Fatalf("no token in %s", body)
			}
			// The token exists with all its zones, whatever the key can do.
			if perms, err := e.store.GetPermissionsForToken(t.Context(), created.ID); err != nil || len(perms) != len(tc.zones) {
				t.Errorf("permissions %v (%v), want %d", perms, err, len(tc.zones))
			}
			// The token itself does not learn about the key.
			e.tokens["new"] = created.Token
			if _, body := e.do("new", http.MethodGet, "/admin/api/whoami", ""); strings.Contains(string(body), "warnings") || saysHowKeyIsSetUp(body) {
				t.Errorf("whoami tells the scoped token: %s", body)
			}

			if len(tc.zones) == 1 {
				// Its only permission, so that it can get one for any zone.
				if err := e.store.RemovePermissionForToken(t.Context(), e.scopedTokenID, e.scopedPermID); err != nil {
					t.Fatal(err)
				}
				status, body = e.do(roleAdmin, http.MethodPost, fmt.Sprintf("/admin/api/tokens/%d/permissions", e.scopedTokenID), newPermissionBody(tc.zones[0]))
				wantWarnings(t, "new permission", status, body, tc.want...)
			}
		})
	}
}

// TestZoneWarnings_RecordNames: a limit to a name with the name of the zone in
// it is stored, but the answer says that it does not work.
func TestZoneWarnings_RecordNames(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newMatrixEnv(t)
	const names = `,"record_names":["www","www.other.example","_acme-challenge.ALLOWED.example.*","_acme-challenge.allowed","@"]}`
	want := func(zone int64, name string) string {
		return fmt.Sprintf("zone %d: the token cannot add a record for %q", zone, name)
	}
	status, body := e.do(roleAdmin, http.MethodPost, "/admin/api/tokens", strings.TrimSuffix(newTokenBody(e.allowedZone, e.otherZone), "}")+names)
	wantWarnings(t, "new token", status, body, want(e.allowedZone, "_acme-challenge.ALLOWED.example.*"), want(e.otherZone, "www.other.example"))

	status, body = e.do(roleAdmin, http.MethodPost, fmt.Sprintf("/admin/api/tokens/%d/permissions", e.scopedTokenID), strings.TrimSuffix(newPermissionBody(e.otherZone), "}")+names)
	wantWarnings(t, "new permission", status, body, want(e.otherZone, "www.other.example"))
}

// TestZoneWarnings_NoNeedToAsk: bunny.net is not asked for an admin token
// (it has access to all zones; zones in the request mean nothing), and not
// for a request that the proxy refuses anyway.
func TestZoneWarnings_NoNeedToAsk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTimeoutProxy(t, "error", func(_ http.ResponseWriter, r *http.Request) {
			t.Errorf("unexpected request to bunny.net: %s %s", r.Method, r.URL)
		})
		status, body, err := p.do(t, p.admin, http.MethodPost, "/admin/api/tokens", `{"name":"admin2","is_admin":true,"zones":[1]}`)
		if err != nil {
			t.Fatal(err)
		}
		wantWarnings(t, "admin token", status, []byte(body))

		const tokens, permissions = "/admin/api/tokens", "/admin/api/tokens/2/permissions"
		token := func(zones, actions, types string) string {
			return fmt.Sprintf(`{"name":"new","is_admin":false,"zones":%s,"actions":%s,"record_types":%s}`, zones, actions, types)
		}
		permission := func(zone, actions, types string) string {
			return fmt.Sprintf(`{"zone_id":%s,"allowed_actions":%s,"record_types":%s}`, zone, actions, types)
		}
		const add, txt = `["add_record"]`, `["TXT"]`
		for _, tc := range []struct {
			key, path, body string
			want            int
		}{
			{p.scoped, tokens, token(`[1]`, add, txt), http.StatusForbidden},
			{"wrong", tokens, token(`[1]`, add, txt), http.StatusUnauthorized},
			{p.admin, tokens, token(`[]`, add, txt), http.StatusBadRequest},
			{p.admin, tokens, token(`[1,0]`, add, txt), http.StatusBadRequest},
			{p.admin, tokens, token(`[1,-5]`, add, txt), http.StatusBadRequest},
			{p.admin, tokens, token(`[1]`, `[]`, txt), http.StatusBadRequest},
			{p.admin, tokens, token(`[1]`, `["fly"]`, txt), http.StatusBadRequest},
			{p.admin, tokens, token(`[1]`, add, `[]`), http.StatusBadRequest},
			{p.admin, tokens, token(`[1]`, add, `["SPAM"]`), http.StatusBadRequest},
			{p.scoped, permissions, permission(`1`, add, txt), http.StatusForbidden},
			{p.admin, "/admin/api/tokens/999/permissions", permission(`1`, add, txt), http.StatusNotFound},
			{p.admin, "/admin/api/tokens/1/permissions", permission(`1`, add, txt), http.StatusBadRequest}, // an admin token
			{p.admin, permissions, permission(`0`, add, txt), http.StatusBadRequest},
			{p.admin, permissions, permission(`1`, `[]`, txt), http.StatusBadRequest},
			{p.admin, permissions, permission(`1`, `["fly"]`, txt), http.StatusBadRequest},
			{p.admin, permissions, permission(`1`, add, `[]`), http.StatusBadRequest},
			{p.admin, permissions, permission(`1`, add, `["SPAM"]`), http.StatusBadRequest},
		} {
			if status, body, err := p.do(t, tc.key, http.MethodPost, tc.path, tc.body); err != nil || status != tc.want {
				t.Errorf("%s %s: %d %s (%v), want %d", tc.path, tc.body, status, body, err, tc.want)
			}
		}
	})
}

// TestZoneWarnings_ClientGone: when the client disconnects during the check,
// noticePause is how long the admin API waits after it has read a body, see
// readBodyFirst in internal/admin.
const noticePause = 10 * time.Millisecond

// the check stops at once and nothing is created: nobody would have the token.
func TestZoneWarnings_ClientGone(t *testing.T) {
	for path, body := range map[string]string{
		"/admin/api/tokens":               newTokenBody(1),
		"/admin/api/tokens/2/permissions": newPermissionBody(5),
	} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				took := make(chan time.Duration, 1)
				p := newTimeoutProxy(t, "error", func(_ http.ResponseWriter, r *http.Request) {
					start := time.Now()
					<-r.Context().Done()
					took <- time.Since(start)
				})
				stored := func() (n int) {
					list, err := p.store.ListTokens(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					for _, token := range list {
						perms, err := p.store.GetPermissionsForToken(t.Context(), token.ID)
						if err != nil {
							t.Fatal(err)
						}
						n += 1 + len(perms)
					}
					return n
				}
				before := stored()

				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://proxy.example"+path, strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("AccessKey", p.admin)
				if resp, err := p.client.Do(req); err == nil {
					_ = resp.Body.Close()
					t.Fatalf("answer %d before the client gave up", resp.StatusCode)
				}
				time.Sleep(time.Minute) // everything that still runs has ended
				if after := <-took; after != time.Second-noticePause {
					t.Errorf("the request to bunny.net ended after %v, want %v, when the client left", after, time.Second-noticePause)
				}
				if after := stored(); after != before {
					t.Errorf("%d tokens and permissions after the client left, want %d", after, before)
				}
			})
		})
	}
}

// TestZoneWarnings_BunnyNotWorking: the token and the permission are created
// without a warning, after a few seconds at most, whatever bunny.net does.
func TestZoneWarnings_BunnyNotWorking(t *testing.T) {
	const limit = 5 * time.Second // for all zones together
	for _, tc := range []struct {
		name     string
		upstream http.HandlerFunc
		most     time.Duration
	}{
		{"no answer", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, limit},
		{"slow answers", answerAfter(2*time.Second, http.StatusOK, `{}`), limit},
		{"500", answerAfter(0, http.StatusInternalServerError, ``), limit},
		{"401", answerAfter(0, http.StatusUnauthorized, ``), 0},
		{"429", answerAfter(0, http.StatusTooManyRequests, ``), 0},
		{"not a zone", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newTimeoutProxy(t, "error", tc.upstream)
				for path, body := range map[string]string{
					"/admin/api/tokens":               newTokenBody(1, 2, 3),
					"/admin/api/tokens/2/permissions": newPermissionBody(5),
				} {
					start := time.Now()
					status, answer, err := p.do(t, p.admin, http.MethodPost, path, body)
					if err != nil {
						t.Fatal(err)
					}
					wantWarnings(t, path, status, []byte(answer))
					if after := time.Since(start); after > tc.most+noticePause {
						t.Errorf("%s: answered after %v, want at most %v", path, after, tc.most+noticePause)
					}
				}
			})
		})
	}
}

// TestZoneWarnings_KeepsWhatItFound: a warning found before bunny.net stopped
// answering is still given.
func TestZoneWarnings_KeepsWhatItFound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTimeoutProxy(t, "error", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/dnszone/1" {
				<-r.Context().Done()
				return
			}
			w.WriteHeader(http.StatusNotFound)
		})
		status, body, err := p.do(t, p.admin, http.MethodPost, "/admin/api/tokens", newTokenBody(2, 1))
		if err != nil {
			t.Fatal(err)
		}
		wantWarnings(t, "new token", status, []byte(body), "zone 1: bunny.net has no zone")
	})
}

// TestZoneWarnings_DatabaseFree: other requests can use the database while
// the zones are checked. (It has one connection, so a transaction would block
// them.)
func TestZoneWarnings_DatabaseFree(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTimeoutProxy(t, "error", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
		created := make(chan int, 1)
		go func() {
			status, _, _ := p.do(t, p.admin, http.MethodPost, "/admin/api/tokens", newTokenBody(1))
			created <- status
		}()
		time.Sleep(time.Second) // in the middle of the check
		start := time.Now()
		if status, body, err := p.do(t, p.admin, http.MethodGet, "/admin/api/tokens", ""); err != nil || status != http.StatusOK || time.Since(start) != 0 {
			t.Errorf("list of tokens during the check: %d %s (%v) after %v", status, body, err, time.Since(start))
		}
		if status := <-created; status != http.StatusCreated {
			t.Errorf("token creation gave %d", status)
		}
	})
}
