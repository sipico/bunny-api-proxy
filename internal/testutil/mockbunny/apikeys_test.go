package mockbunny

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestScopedKeyAPI(t *testing.T) {
	const account = "account-key"
	t.Setenv("BUNNY_API_KEY", account)
	e := newScopedEnv(t)
	mk := func(name, perms, resources string) (int, string, string) {
		status, body := e.do(t, account, "POST", "/apikey/scoped",
			fmt.Sprintf(`{"Name":%q,"Expiry":%q,"Permissions":%s,"Resources":%s}`, name, time.Now().Add(time.Hour).Format(time.RFC3339), perms, resources))
		var k struct{ Id, Key string }
		_ = json.Unmarshal([]byte(body), &k)
		return status, k.Id, k.Key
	}
	zone, other := fmt.Sprintf("/dnszone/%d", e.zone), fmt.Sprintf("/dnszone/%d", e.other)

	status, id, key := mk("one zone", `["DnsZone.Read"]`, fmt.Sprintf(`{"dnszone":["%d"]}`, e.zone))
	if status != http.StatusOK || !strings.HasPrefix(key, "bnyscpd_") {
		t.Fatalf("create: %d", status)
	}
	if status, _ := e.do(t, key, "GET", zone, ""); status != http.StatusOK {
		t.Errorf("own zone: %d", status)
	}
	status, body := e.do(t, key, "GET", other, "")
	wantForbidden(t, status, body)

	_, _, all := mk("all zones", `["DnsZone.Read"]`, `{"dnszone":["*"]}`)
	if status, _ := e.do(t, all, "GET", other, ""); status != http.StatusOK {
		t.Errorf("all zones: %d", status)
	}
	// "A permission only works on a resource type listed" in Resources.
	_, _, none := mk("no resources", `["DnsZone.Read"]`, `{}`)
	status, body = e.do(t, none, "GET", zone, "")
	wantForbidden(t, status, body)

	// Scoped keys cannot manage keys.
	status, body = e.do(t, all, "GET", "/apikey/scoped", "")
	wantUnauthorized(t, status, body)

	status, body = e.do(t, account, "GET", "/apikey/scoped", "")
	if status != http.StatusOK || strings.Contains(body, "bnyscpd_") || !strings.Contains(body, `"dnszone.read"`) || !strings.Contains(body, `"TotalItems":3`) {
		t.Errorf("list: %d %s", status, body)
	}

	for name, args := range map[string][3]string{
		"duplicate name":     {"ONE zone", `[]`, `{}`},
		"no name":            {"", `[]`, `{}`},
		"unknown permission": {"x", `["Dns.Fly"]`, `{}`},
		"unknown resource":   {"x", `[]`, `{"moon":["*"]}`},
		"zone is no number":  {"x", `[]`, `{"dnszone":["one.example"]}`},
	} {
		if status, _, _ := mk(args[0], args[1], args[2]); status != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, status)
		}
	}
	e.s.SetScopedKeyLimit(3)
	if status, _, _ := mk("one more", `[]`, `{}`); status != http.StatusBadRequest {
		t.Errorf("over the limit: %d", status)
	}

	if status, _ := e.do(t, account, "DELETE", "/apikey/scoped/"+id, ""); status != http.StatusNoContent {
		t.Errorf("delete: %d", status)
	}
	if status, _ := e.do(t, account, "DELETE", "/apikey/scoped/"+id, ""); status != http.StatusNotFound {
		t.Errorf("delete again: %d", status)
	}
	status, body = e.do(t, key, "GET", zone, "")
	wantUnauthorized(t, status, body)
}

// TestScopedResources_PermissionsExist: the mock lists exactly the DNS
// permissions that its routes know.
func TestScopedResources_PermissionsExist(t *testing.T) {
	for _, p := range allPermissions {
		if _, ok := scopedResources[zoneResource].Permissions[p]; !ok {
			t.Errorf("%s is missing", p)
		}
	}
	if len(scopedResources[zoneResource].Permissions) != len(allPermissions) {
		t.Error("the mock lists unknown permissions")
	}
}
