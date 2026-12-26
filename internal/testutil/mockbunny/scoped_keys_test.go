package mockbunny

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

const testScopedKey = "bnyscpd_test"

var allPermissions = []string{PermissionRead, PermissionUpdate, PermissionCreate, PermissionDelete, PermissionStatistics}

// scopedRequests has one valid request per route that takes scoped keys.
// ZONE and RECORD stand for the IDs. (bunny.net's scan takes a zone ID or a
// domain; the mock's handler always wants the domain.)
var scopedRequests = []struct{ route, path, body string }{
	{"GET /dnszone", "/dnszone", ""},
	{"POST /dnszone", "/dnszone", `{"Domain":"new.example"}`},
	{"POST /dnszone/checkavailability", "/dnszone/checkavailability", `{"Name":"free.example"}`},
	{"GET /dnszone/{id}", "/dnszone/ZONE", ""},
	{"POST /dnszone/{id}", "/dnszone/ZONE", `{"LoggingEnabled":true}`},
	{"DELETE /dnszone/{id}", "/dnszone/ZONE", ""},
	{"POST /dnszone/{id}/import", "/dnszone/ZONE/import", "www 300 IN A 192.0.2.1\n"},
	{"GET /dnszone/{id}/export", "/dnszone/ZONE/export", ""},
	{"POST /dnszone/{id}/dnssec", "/dnszone/ZONE/dnssec", ""},
	{"DELETE /dnszone/{id}/dnssec", "/dnszone/ZONE/dnssec", ""},
	{"POST /dnszone/{id}/certificate/issue", "/dnszone/ZONE/certificate/issue", `{"Domain":"*.one.example"}`},
	{"GET /dnszone/{id}/statistics", "/dnszone/ZONE/statistics", ""},
	{"POST /dnszone/records/scan", "/dnszone/records/scan", `{"ZoneId":ZONE}`},
	{"GET /dnszone/{id}/records/scan", "/dnszone/ZONE/records/scan", ""},
	{"GET /dnszone/{zoneId}/records", "/dnszone/ZONE/records", ""},
	{"PUT /dnszone/{zoneId}/records", "/dnszone/ZONE/records", `{"Type":3,"Name":"new","Value":"v","Ttl":300}`},
	{"POST /dnszone/{zoneId}/records/{id}", "/dnszone/ZONE/records/RECORD", `{"Type":3,"Name":"txt","Value":"v2","Ttl":300}`},
	{"DELETE /dnszone/{zoneId}/records/{id}", "/dnszone/ZONE/records/RECORD", ""},
}

// allZoneRoutes always need a key for all zones.
var allZoneRoutes = []string{"GET /dnszone", "POST /dnszone", "POST /dnszone/checkavailability"}

type scopedEnv struct {
	s      *Server
	zone   int64
	other  int64
	record int64 // in zone
	oRec   int64 // in other
}

func newScopedEnv(t *testing.T) *scopedEnv {
	t.Helper()
	s := New()
	t.Cleanup(s.Close)
	e := &scopedEnv{s: s}
	recs := []Record{{Type: 3, Name: "txt", Value: "v", TTL: 300}}
	e.zone = s.AddZoneWithRecords("one.example", recs)
	e.record = recs[0].ID
	recs = []Record{{Type: 3, Name: "txt", Value: "v", TTL: 300}}
	e.other = s.AddZoneWithRecords("two.example", recs)
	e.oRec = recs[0].ID
	s.StartScan(e.zone)          // or there is no scan result to get
	s.SetDelegated(e.zone, true) // or bunny.net refuses a certificate for it
	return e
}

func (e *scopedEnv) fill(s string, zone, record int64) string {
	return strings.NewReplacer("ZONE", fmt.Sprint(zone), "RECORD", fmt.Sprint(record)).Replace(s)
}

func (e *scopedEnv) do(t *testing.T, key, method, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, e.s.URL()+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("AccessKey", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

func wantForbidden(t *testing.T, status int, body string) {
	t.Helper()
	var e ErrorResponse
	if status != http.StatusForbidden || json.Unmarshal([]byte(body), &e) != nil ||
		e.ErrorKey != "scopedApiKey.forbidden" ||
		e.Message != "The scoped API key does not have permission to perform this action." {
		t.Errorf("got %d %s, want 403 scopedApiKey.forbidden", status, body)
	}
}

func wantUnauthorized(t *testing.T, status int, body string) {
	t.Helper()
	var e ErrorResponse
	if status != http.StatusUnauthorized || json.Unmarshal([]byte(body), &e) != nil || e.ErrorKey != "unauthorized" {
		t.Errorf("got %d %s, want 401 unauthorized", status, body)
	}
}

// TestScopedKey_Permissions sends every request with a key that has exactly
// one permission: it works when the route accepts that permission.
func TestScopedKey_Permissions(t *testing.T) {
	for _, rq := range scopedRequests {
		for _, perm := range allPermissions {
			t.Run(rq.route+"/"+perm, func(t *testing.T) {
				e := newScopedEnv(t)
				e.s.AddScopedKey(ScopedKey{Key: testScopedKey, Permissions: []string{perm}})
				method, _, _ := strings.Cut(rq.route, " ")
				status, body := e.do(t, testScopedKey, method, e.fill(rq.path, e.zone, e.record), e.fill(rq.body, e.zone, e.record))
				if !slices.Contains(scopedPermissions[rq.route], perm) {
					wantForbidden(t, status, body)
				} else if status < 200 || status > 299 {
					t.Errorf("got %d %s, want success", status, body)
				}
			})
		}
	}
}

// TestScopedKey_Zones sends every request with a key limited to one zone.
func TestScopedKey_Zones(t *testing.T) {
	for _, rq := range scopedRequests {
		t.Run(rq.route, func(t *testing.T) {
			e := newScopedEnv(t)
			e.s.AddScopedKey(ScopedKey{Key: testScopedKey, Permissions: allPermissions, ZoneIDs: []int64{e.zone}})
			method, _, _ := strings.Cut(rq.route, " ")

			status, body := e.do(t, testScopedKey, method, e.fill(rq.path, e.other, e.oRec), e.fill(rq.body, e.other, e.oRec))
			wantForbidden(t, status, body)

			status, body = e.do(t, testScopedKey, method, e.fill(rq.path, e.zone, e.record), e.fill(rq.body, e.zone, e.record))
			if slices.Contains(allZoneRoutes, rq.route) {
				wantForbidden(t, status, body)
			} else if status < 200 || status > 299 {
				t.Errorf("own zone: got %d %s, want success", status, body)
			}
		})
	}
}

// TestScopedKey_ScanByDomain: a domain counts as the zone with that domain.
func TestScopedKey_ScanByDomain(t *testing.T) {
	e := newScopedEnv(t)
	e.s.AddScopedKey(ScopedKey{Key: "limited", Permissions: allPermissions, ZoneIDs: []int64{e.zone}})
	e.s.AddScopedKey(ScopedKey{Key: "all", Permissions: []string{PermissionUpdate}})
	const path = "/dnszone/records/scan"
	for _, body := range []string{`{"Domain":"one.example"}`, `{"Domain":"two.example"}`, `{"Domain":"unknown.example"}`} {
		if status, resp := e.do(t, "all", http.MethodPost, path, body); status != http.StatusOK {
			t.Errorf("key for all zones, %s: got %d %s", body, status, resp)
		}
	}
	if status, resp := e.do(t, "limited", http.MethodPost, path, `{"Domain":"One.example"}`); status != http.StatusOK {
		t.Errorf("own zone: got %d %s", status, resp)
	}
	for _, body := range []string{`{"Domain":"two.example"}`, `{"Domain":"unknown.example"}`, `not json`} {
		status, resp := e.do(t, "limited", http.MethodPost, path, body)
		wantForbidden(t, status, resp)
	}
}

// TestScopedKey_ForbiddenBody: the two spellings of the real API.
func TestScopedKey_ForbiddenBody(t *testing.T) {
	e := newScopedEnv(t)
	e.s.AddScopedKey(ScopedKey{Key: testScopedKey, Permissions: []string{PermissionCreate}})
	for path, want := range map[string]string{
		"/dnszone":              `{"errorKey":"scopedApiKey.forbidden","message":"The scoped API key does not have permission to perform this action.","field":"ScopedApiKey"}`,
		"/dnszone/1/export":     `{"errorKey":"scopedApiKey.forbidden","message":"The scoped API key does not have permission to perform this action.","field":"ScopedApiKey"}`,
		"/dnszone/1/statistics": `{"ErrorKey":"scopedApiKey.forbidden","Field":"ScopedApiKey","Message":"The scoped API key does not have permission to perform this action."}`,
	} {
		if status, body := e.do(t, testScopedKey, http.MethodGet, path, ""); status != http.StatusForbidden || body != want {
			t.Errorf("GET %s: %d %s", path, status, body)
		}
	}
}

func TestScopedKey_InvalidKeys(t *testing.T) {
	e := newScopedEnv(t)
	e.s.AddScopedKey(ScopedKey{Key: "expired", Permissions: allPermissions, ExpiresAt: time.Now().Add(-time.Second)})
	e.s.AddScopedKey(ScopedKey{Key: "valid", Permissions: allPermissions, ExpiresAt: time.Now().Add(time.Hour)})
	for _, key := range []string{"", "unknown", "expired"} {
		status, body := e.do(t, key, http.MethodGet, "/dnszone", "")
		wantUnauthorized(t, status, body)
	}
	if status, body := e.do(t, "valid", http.MethodGet, "/dnszone", ""); status != http.StatusOK {
		t.Fatalf("valid key: got %d %s", status, body)
	}
	// Revoking every key must not turn authentication off.
	e.s.RevokeScopedKey("valid")
	e.s.RevokeScopedKey("expired")
	for _, key := range []string{"", "valid", "expired"} {
		status, body := e.do(t, key, http.MethodGet, "/dnszone", "")
		wantUnauthorized(t, status, body)
	}
}

// TestScopedKey_OtherEndpoints: an endpoint that lists no scoped permission
// does not take scoped keys (401); /pullzone needs a PullZone permission (403).
func TestScopedKey_OtherEndpoints(t *testing.T) {
	e := newScopedEnv(t)
	e.s.AddScopedKey(ScopedKey{Key: testScopedKey, Permissions: allPermissions})
	e.s.router.With(e.s.authMiddleware).Get("/lists-no-permission", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	status, body := e.do(t, testScopedKey, http.MethodGet, "/lists-no-permission", "")
	wantUnauthorized(t, status, body)
	status, body = e.do(t, testScopedKey, http.MethodGet, "/pullzone", "")
	wantForbidden(t, status, body)
}

// TestScopedKey_AccountKeyKeepsFullAccess: BUNNY_API_KEY stays an account key.
func TestScopedKey_AccountKeyKeepsFullAccess(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", "account-key")
	e := newScopedEnv(t)
	e.s.AddScopedKey(ScopedKey{Key: testScopedKey, Permissions: []string{PermissionRead}, ZoneIDs: []int64{e.zone}})
	for _, path := range []string{"/dnszone", "/pullzone", fmt.Sprintf("/dnszone/%d/statistics", e.other)} {
		if status, body := e.do(t, "account-key", http.MethodGet, path, ""); status != http.StatusOK {
			t.Errorf("GET %s with the account key: %d %s", path, status, body)
		}
	}
}

// TestScopedPermissionsMatchSpec compares the permissions of every /dnszone
// route of the mock with the endpoint descriptions in bunny.net's spec.
func TestScopedPermissionsMatchSpec(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/bunny-api-official-docs/openapi-v3.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]struct {
			Description string `json:"description"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	params := regexp.MustCompile(`\{[^}]*\}`)
	permission := regexp.MustCompile("- `([^`]+)`")
	inSpec := map[string][]string{} // route without parameter names -> permissions
	for path, methods := range spec.Paths {
		for method, op := range methods {
			perms := []string{}
			if _, list, ok := strings.Cut(op.Description, "Scoped API key permission"); ok {
				for _, m := range permission.FindAllStringSubmatch(list, -1) {
					perms = append(perms, m[1])
				}
			}
			slices.Sort(perms)
			inSpec[strings.ToUpper(method)+" "+params.ReplaceAllString(path, "{}")] = perms
		}
	}

	s := New()
	defer s.Close()
	served := map[string]bool{}
	err = chi.Walk(s.Handler(), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		key := method + " " + route
		served[key] = true
		if !strings.HasPrefix(route, "/dnszone") {
			return nil
		}
		want, ok := inSpec[method+" "+params.ReplaceAllString(route, "{}")]
		got := slices.Clone(scopedPermissions[key])
		slices.Sort(got)
		switch {
		case !ok:
			t.Errorf("%s is not in the spec", key)
		case !slices.Equal(got, want):
			t.Errorf("%s: mock accepts %v, spec says %v", key, got, want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for route := range scopedPermissions {
		if !served[route] {
			t.Errorf("table has %q, but the mock has no such route", route)
		}
	}
	for route := range served {
		if strings.Contains(route, " /dnszone") && !slices.ContainsFunc(scopedRequests, func(rq struct{ route, path, body string }) bool { return rq.route == route }) {
			t.Errorf("%q has no request in scopedRequests", route)
		}
	}
}
