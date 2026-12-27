package main

// Upstream key tests: how the proxy behaves with a scoped bunny.net key as
// its own key (BUNNY_API_KEY), through the real stack. They reuse the cases
// of the authorization matrix (authz_matrix_test.go).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/sipico/bunny-api-proxy/internal/config"
	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

const scopedUpstreamKey = "bnyscpd_upstream-key"

var allDNSPermissions = []string{
	mockbunny.PermissionRead, mockbunny.PermissionUpdate, mockbunny.PermissionCreate,
	mockbunny.PermissionDelete, mockbunny.PermissionStatistics,
}

// upstreamKey is a scoped bunny.net key for all zones.
func upstreamKey(permissions ...string) *mockbunny.ScopedKey {
	return &mockbunny.ScopedKey{Key: scopedUpstreamKey, Permissions: permissions}
}

// proxiedCases are the matrix cases of all routes that call bunny.net.
func proxiedCases() []matrixCase {
	return slices.DeleteFunc(matrixCases(), func(c matrixCase) bool {
		return c.local || !strings.Contains(c.route, " /dnszone")
	})
}

var pathParam = regexp.MustCompile(`\{[^}]*\}`)

// acceptedPermissions returns the bunny.net permissions for a proxy route
// (any one is enough), from the endpoint descriptions in bunny.net's spec.
func acceptedPermissions(t *testing.T, route string) []string {
	t.Helper()
	raw, err := os.ReadFile(specFile)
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
	if route == "POST /dnszone/{zoneID}/records" {
		route = "PUT /dnszone/{zoneID}/records" // the proxy's alias
	}
	method, path, _ := strings.Cut(route, " ")
	for specPath, ops := range spec.Paths {
		if pathParam.ReplaceAllString(specPath, "{}") != pathParam.ReplaceAllString(path, "{}") {
			continue
		}
		perms := regexp.MustCompile(`DnsZone\.\w+`).FindAllString(ops[strings.ToLower(method)].Description, -1)
		if len(perms) > 0 {
			return perms
		}
	}
	t.Fatalf("no scoped key permission for %s in the spec", route)
	return nil
}

// refusedZone returns the zone in the path of a request, or 0.
func refusedZone(path string) int64 {
	var id int64
	_, _ = fmt.Sscanf(path, "/dnszone/%d", &id)
	return id
}

// captureLog sends the proxy's log to the returned buffer. Call it after the
// proxy is started, which sets the default logger too.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &logs
}

// checkUpstreamRefused sends the case as admin, and as the scoped token when
// that token may do it: the answer must be 502 and say whose key it is. The
// log and the answer to an admin name what the key needs and the zone; the
// answer to the scoped token does not.
func checkUpstreamRefused(t *testing.T, c matrixCase, key *mockbunny.ScopedKey) {
	t.Helper()
	accepted := acceptedPermissions(t, c.route)
	roles := []string{roleAdmin}
	if want := c.expected(roleScoped); want >= 200 && want < 300 {
		roles = append(roles, roleScoped)
	}
	for _, role := range roles {
		e := newMatrixEnvWithKey(t, key)
		logs := captureLog(t)
		method, path, body := c.req(e)
		status, resp := e.do(role, method, path, body)
		var answer struct{ Error string }
		if status != http.StatusBadGateway || json.Unmarshal(resp, &answer) != nil ||
			!strings.HasPrefix(answer.Error, "the proxy's bunny.net key is not allowed to do this. ") {
			t.Errorf("%s: %s %s = %d %s, want 502 naming the proxy's key", role, method, path, status, resp)
		}
		if strings.Contains(string(resp)+logs.String(), scopedUpstreamKey) {
			t.Errorf("%s: the answer or the log reveals the key: %s %s", role, resp, logs)
		}
		zone := refusedZone(path)

		if role == roleScoped && answer.Error != generalKeyMessage {
			t.Errorf("the scoped token gets %q, want only %q", answer.Error, generalKeyMessage)
		}
		if role == roleAdmin {
			want := []string{"It needs " + strings.Join(accepted, " or ") + " for ", "IP address"}
			if zone != 0 {
				want = append(want, fmt.Sprintf("for zone %d,", zone))
			}
			if c.route == "GET /dnszone" {
				want = append(want, "cannot list zones", "can still be opened by ID")
			}
			for _, part := range want {
				if !strings.Contains(answer.Error, part) {
					t.Errorf("the admin gets %q, want %q in it", answer.Error, part)
				}
			}
		}

		var line map[string]any
		if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
			t.Fatalf("%s: want one log line, got %s", role, logs)
		}
		if line["level"] != "ERROR" || line["msg"] != "bunny.net refused the proxy's API key" ||
			fmt.Sprint(line["method"], " ", line["route"]) != c.route || line["needs_any_of"] != strings.Join(accepted, ", ") || line["error_key"] != "scopedApiKey.forbidden" {
			t.Errorf("%s: log line %v, want route %s and permissions %v", role, line, c.route, accepted)
		}
		if zoneID, found := line["zone_id"]; found != (zone != 0) || found && zoneID != float64(zone) {
			t.Errorf("%s: zone_id %v in the log, want %d", role, zoneID, zone)
		}
		// The scoped token's list reads its zones by ID: all were refused.
		if role == roleScoped && c.route == "GET /dnszone" && fmt.Sprint(line["zone_ids"]) != fmt.Sprintf("[%d]", e.allowedZone) {
			t.Errorf("zone_ids %v in the log, want zone %d", line["zone_ids"], e.allowedZone)
		}
	}
}

// TestUpstreamKey_ScopedTokenLearnsNothing: through no endpoint of the proxy,
// the admin API included, does anyone but an admin learn what the proxy's
// bunny.net key may do.
func TestUpstreamKey_ScopedTokenLearnsNothing(t *testing.T) {
	const noZone = 999999
	for name, key := range map[string]*mockbunny.ScopedKey{
		"no permission": upstreamKey(),
		"other zone":    {Key: scopedUpstreamKey, Permissions: allDNSPermissions, ZoneIDs: []int64{noZone}},
	} {
		e := newMatrixEnvWithKey(t, key)
		for _, c := range matrixCases() {
			for _, role := range allRoles {
				if role == roleAdmin {
					continue
				}
				method, path, body := c.req(e)
				if _, resp := e.do(role, method, path, body); saysHowKeyIsSetUp(resp) {
					t.Errorf("%s: %s %s as %s: %s", name, method, path, role, resp)
				}
			}
		}
	}
}

// TestUpstreamKey_ScanOneZone: with a key limited to zones, the answer to a
// refused scan does not name a zone, because the request has only a domain.
func TestUpstreamKey_ScanOneZone(t *testing.T) {
	key := upstreamKey(allDNSPermissions...)
	key.ZoneIDs = []int64{newMatrixEnvWithKey(t, upstreamKey()).allowedZone}
	e := newMatrixEnvWithKey(t, key)
	status, resp := e.do(roleAdmin, http.MethodPost, "/dnszone/records/scan", `{"Domain":"other.example"}`)
	if status != http.StatusBadGateway || !strings.Contains(string(resp), "for the zone of this domain") {
		t.Errorf("scan of another zone = %d %s", status, resp)
	}
}

// TestUpstreamKey_NotAllowed: bunny.net refuses the proxy's key, because it
// lacks the permission or the zone. The client must not see 403.
func TestUpstreamKey_NotAllowed(t *testing.T) {
	covered := map[string]bool{}
	for _, c := range proxiedCases() {
		covered[c.route] = true
		t.Run(fmt.Sprintf("%s/%s/permission", c.route, c.name), func(t *testing.T) {
			accepted := acceptedPermissions(t, c.route)
			others := slices.DeleteFunc(slices.Clone(allDNSPermissions), func(p string) bool { return slices.Contains(accepted, p) })
			checkUpstreamRefused(t, c, upstreamKey(others...))
		})
		t.Run(fmt.Sprintf("%s/%s/zone", c.route, c.name), func(t *testing.T) {
			key := upstreamKey(allDNSPermissions...)
			key.ZoneIDs = []int64{999999}
			checkUpstreamRefused(t, c, key)
		})
	}
	for _, c := range matrixCases() {
		if strings.Contains(c.route, " /dnszone") && !covered[c.route] {
			t.Errorf("no case for %s reaches bunny.net", c.route)
		}
	}
}

// TestUpstreamKey_RightPermission: with a bunny.net key that has just one
// accepted permission, every caller gets the same answers as with the account
// key: an admin can do everything, a scoped token only what it was granted.
func TestUpstreamKey_RightPermission(t *testing.T) {
	for _, c := range proxiedCases() {
		for _, perm := range acceptedPermissions(t, c.route) {
			for _, role := range []string{roleAdmin, roleScoped} {
				t.Run(fmt.Sprintf("%s/%s/%s/%s", c.route, c.name, perm, role), func(t *testing.T) {
					status := checkCase(t, newMatrixEnvWithKey(t, upstreamKey(perm)), c, role)
					if c.expected(role) == allowed && status > 299 {
						t.Errorf("status %d, want success", status)
					}
				})
			}
		}
	}
}

// TestUpstreamKey_OneZone: with a bunny.net key limited to the scoped
// token's zone, that token gets the same answers as with the account key,
// the zone list included.
func TestUpstreamKey_OneZone(t *testing.T) {
	zones := []int64{newMatrixEnvWithKey(t, upstreamKey()).allowedZone} // the same ID in every new environment
	for _, c := range proxiedCases() {
		t.Run(fmt.Sprintf("%s/%s", c.route, c.name), func(t *testing.T) {
			key := upstreamKey(allDNSPermissions...)
			key.ZoneIDs = zones
			checkCase(t, newMatrixEnvWithKey(t, key), c, roleScoped)
		})
	}
}

// replaceEnv is a proxy whose database survives a restart, against a
// mockbunny with two zones and an account key (matrixMasterKey).
type replaceEnv struct {
	*matrixEnv
	db    string
	store io.Closer
}

func newReplaceEnv(t *testing.T) *replaceEnv {
	t.Helper()
	t.Setenv("BUNNY_API_KEY", matrixMasterKey) // read by mockbunny.New
	mock := mockbunny.New()
	t.Cleanup(mock.Close)
	e := &replaceEnv{matrixEnv: &matrixEnv{mock: mock, tokens: map[string]string{}}, db: filepath.Join(t.TempDir(), "proxy.db")}
	e.allowedZone = mock.AddZone("allowed.example")
	e.otherZone = mock.AddZone("other.example")
	t.Cleanup(func() { _ = e.store.Close() })
	return e
}

// start starts the proxy with the given BUNNY_API_KEY, after stopping it when
// it runs.
func (e *replaceEnv) start(t *testing.T, key string) {
	t.Helper()
	if e.store != nil {
		if err := e.store.Close(); err != nil {
			t.Fatal(err)
		}
	}
	c, err := initializeComponents(&config.Config{LogLevel: "error", ListenAddr: ":0", DatabasePath: e.db,
		BunnyAPIURL: e.mock.URL(), BunnyAPIKey: key, MetricsListenAddr: "localhost:0"})
	if err != nil {
		t.Fatal(err)
	}
	e.handler, e.store = c.mainRouter, c.store
}

// bootstrap creates the admin token and a token for TXT records in one zone.
func (e *replaceEnv) bootstrap(t *testing.T, key string) {
	t.Helper()
	e.tokens[roleAdmin] = e.createToken(t, key, `{"name":"admin","is_admin":true}`).Token
	e.tokens[roleScoped] = e.createToken(t, e.tokens[roleAdmin], fmt.Sprintf(
		`{"name":"acme","is_admin":false,"zones":[%d],"actions":["add_record","delete_record"],"record_types":["TXT"]}`, e.allowedZone)).Token
}

// want sends a request and checks the status.
func (e *replaceEnv) want(t *testing.T, status int, role, method, path, body string) []byte {
	t.Helper()
	got, resp := e.do(role, method, path, body)
	if got != status {
		t.Errorf("%s: %s %s = %d %s, want %d", role, method, path, got, resp, status)
	}
	return resp
}

// checkTokens checks that both tokens can do what they were granted, and no
// more. It returns their descriptions in the admin API, for comparison.
func (e *replaceEnv) checkTokens(t *testing.T) string {
	t.Helper()
	allowedRecords := fmt.Sprintf("/dnszone/%d/records", e.allowedZone)
	otherRecords := fmt.Sprintf("/dnszone/%d/records", e.otherZone)

	zones := e.want(t, http.StatusOK, roleAdmin, http.MethodGet, "/dnszone", "")
	if !containsZone(zones, e.allowedZone) || !containsZone(zones, e.otherZone) {
		t.Errorf("admin does not see both zones: %s", zones)
	}
	e.want(t, http.StatusCreated, roleAdmin, http.MethodPut, otherRecords, aBody("www"))

	zones = e.want(t, http.StatusOK, roleScoped, http.MethodGet, "/dnszone", "")
	if !containsZone(zones, e.allowedZone) || containsZone(zones, e.otherZone) {
		t.Errorf("scoped token should see only its own zone: %s", zones)
	}
	var rec struct{ ID int64 }
	if err := json.Unmarshal(e.want(t, http.StatusCreated, roleScoped, http.MethodPut, allowedRecords, txtBody("_acme-challenge")), &rec); err != nil {
		t.Fatal(err)
	}
	e.want(t, http.StatusNoContent, roleScoped, http.MethodDelete, fmt.Sprintf("%s/%d", allowedRecords, rec.ID), "")
	e.want(t, http.StatusForbidden, roleScoped, http.MethodPut, allowedRecords, aBody("www"))
	e.want(t, http.StatusForbidden, roleScoped, http.MethodPut, otherRecords, txtBody("_acme-challenge"))

	return string(e.want(t, http.StatusOK, roleAdmin, http.MethodGet, "/admin/api/tokens", "")) +
		string(e.want(t, http.StatusOK, roleAdmin, http.MethodGet, "/admin/api/whoami", "")) +
		string(e.want(t, http.StatusOK, roleScoped, http.MethodGet, "/admin/api/whoami", ""))
}

// wantLocked checks that the proxy does not accept a bunny.net key.
func (e *replaceEnv) wantLocked(t *testing.T, key string) {
	t.Helper()
	e.tokens["bunny.net key"] = key
	e.want(t, http.StatusUnauthorized, "bunny.net key", http.MethodPost, "/admin/api/tokens", `{"name":"x","is_admin":true}`)
	e.want(t, http.StatusUnauthorized, "bunny.net key", http.MethodGet, "/admin/api/whoami", "")
	e.want(t, http.StatusUnauthorized, "bunny.net key", http.MethodGet, "/dnszone", "")
}

// TestReplaceKey: replacing BUNNY_API_KEY changes nothing for the tokens of
// the proxy, and no bunny.net key can be used on the proxy.
func TestReplaceKey(t *testing.T) {
	const scoped1, scoped2 = "bnyscpd_first", "bnyscpd_second"
	for _, tc := range []struct{ name, old, new string }{
		{"account to scoped", matrixMasterKey, scoped1},
		{"scoped to scoped", scoped1, scoped2},
		{"scoped to account", scoped1, matrixMasterKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newReplaceEnv(t)
			for _, key := range []string{tc.old, tc.new} {
				if key != matrixMasterKey {
					e.mock.AddScopedKey(mockbunny.ScopedKey{Key: key,
						Permissions: []string{mockbunny.PermissionRead, mockbunny.PermissionUpdate}})
				}
			}
			e.start(t, tc.old)
			e.bootstrap(t, tc.old)
			before := e.checkTokens(t)

			e.start(t, tc.new)
			if tc.old != matrixMasterKey {
				e.mock.RevokeScopedKey(tc.old) // the proxy must not use it any more
			}
			if after := e.checkTokens(t); after != before {
				t.Errorf("tokens changed:\nbefore %s\nafter  %s", before, after)
			}
			e.wantLocked(t, tc.old)
			e.wantLocked(t, tc.new)
		})
	}
}

// TestReplaceKey_Narrower: what the new key does not cover gives 502, the
// rest works.
func TestReplaceKey_Narrower(t *testing.T) {
	const all, records, oneZone = "bnyscpd_all", "bnyscpd_records", "bnyscpd_one-zone"
	e := newReplaceEnv(t)
	e.mock.AddScopedKey(mockbunny.ScopedKey{Key: all, Permissions: allDNSPermissions})
	recordsOnly := []string{mockbunny.PermissionRead, mockbunny.PermissionUpdate}
	e.mock.AddScopedKey(mockbunny.ScopedKey{Key: records, Permissions: recordsOnly})
	e.mock.AddScopedKey(mockbunny.ScopedKey{Key: oneZone, Permissions: recordsOnly, ZoneIDs: []int64{e.allowedZone}})
	allowedZone, otherZone := fmt.Sprintf("/dnszone/%d", e.allowedZone), fmt.Sprintf("/dnszone/%d", e.otherZone)

	e.start(t, all)
	e.bootstrap(t, all)
	e.want(t, http.StatusOK, roleAdmin, http.MethodGet, allowedZone+"/statistics", "")
	e.want(t, http.StatusCreated, roleAdmin, http.MethodPost, "/dnszone", `{"Domain":"new.example"}`)

	// Fewer permissions.
	e.start(t, records)
	e.checkTokens(t)
	e.want(t, http.StatusBadGateway, roleAdmin, http.MethodGet, allowedZone+"/statistics", "")
	e.want(t, http.StatusBadGateway, roleAdmin, http.MethodPost, "/dnszone", `{"Domain":"new2.example"}`)
	e.want(t, http.StatusBadGateway, roleAdmin, http.MethodDelete, otherZone, "")

	// Fewer zones: bunny.net does not let the key list zones, so the admin's
	// list fails. The scoped token gets its own zone.
	e.start(t, oneZone)
	e.want(t, http.StatusBadGateway, roleAdmin, http.MethodGet, "/dnszone", "")
	seesOnlyAllowedZone(t, e.matrixEnv, e.want(t, http.StatusOK, roleScoped, http.MethodGet, "/dnszone", ""))
	e.want(t, http.StatusBadGateway, roleAdmin, http.MethodGet, otherZone, "")
	e.want(t, http.StatusOK, roleAdmin, http.MethodGet, allowedZone, "")
	e.want(t, http.StatusCreated, roleScoped, http.MethodPut, allowedZone+"/records", txtBody("_acme-challenge"))
}

// TestReplaceKey_BeforeBootstrap: without an admin token, only the current
// key can create one.
func TestReplaceKey_BeforeBootstrap(t *testing.T) {
	const newKey = "bnyscpd_new"
	e := newReplaceEnv(t)
	e.mock.AddScopedKey(mockbunny.ScopedKey{Key: newKey, Permissions: []string{mockbunny.PermissionRead, mockbunny.PermissionUpdate}})
	e.start(t, matrixMasterKey)
	e.start(t, newKey)
	e.wantLocked(t, matrixMasterKey)
	e.bootstrap(t, newKey)
	e.checkTokens(t)
	e.wantLocked(t, newKey)
}
