package main

// Upstream key tests: how the proxy behaves with a scoped bunny.net key as
// its own key (BUNNY_API_KEY), through the real stack. They reuse the cases
// of the authorization matrix (authz_matrix_test.go).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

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

// checkUpstreamRefused sends the case as admin, and as the scoped token when
// that token may do it: the answer must be 502 and say whose key it is.
func checkUpstreamRefused(t *testing.T, c matrixCase, key *mockbunny.ScopedKey) {
	t.Helper()
	roles := []string{roleAdmin}
	if want := c.expected(roleScoped); want >= 200 && want < 300 {
		roles = append(roles, roleScoped)
	}
	for _, role := range roles {
		e := newMatrixEnvWithKey(t, key)
		method, path, body := c.req(e)
		status, resp := e.do(role, method, path, body)
		if status != http.StatusBadGateway || !strings.Contains(string(resp), "the proxy's bunny.net key is not allowed") {
			t.Errorf("%s: %s %s = %d %s, want 502 naming the proxy's key", role, method, path, status, resp)
		}
		if strings.Contains(string(resp), scopedUpstreamKey) {
			t.Errorf("%s: the answer reveals the key: %s", role, resp)
		}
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
