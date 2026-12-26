package main

// Before the first admin token exists, the proxy accepts its bunny.net key, but
// only for the first setup: to create that token, and for whoami. This is
// defense in depth: whoever has the key can use bunny.net directly.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/sipico/bunny-api-proxy/internal/config"
)

// setupRefusal is what the bunny.net key gets for everything else.
const setupRefusal = "No admin token exists yet. The bunny.net key can only create the first one: " +
	"send POST /admin/api/tokens with a name and is_admin set to true, then use the new token. " +
	"See https://github.com/sipico/bunny-api-proxy#quick-start"

// checkSetupRefusal checks an answer to the bunny.net key before the setup.
func checkSetupRefusal(t *testing.T, request string, status int, body []byte) {
	t.Helper()
	var got map[string]string
	err := json.Unmarshal(body, &got)
	if status != http.StatusForbidden || err != nil || len(got) != 2 ||
		got["error"] != "no_admin_token_exists" || got["message"] != setupRefusal {
		t.Errorf("%s: %d %s, want 403 and how to create the first admin token", request, status, body)
	}
}

// TestAuthzMatrix_BeforeSetup runs every case of the authorization matrix
// without any token: only the setup is open to the bunny.net key, and nobody
// else learns that the setup has not been done.
func TestAuthzMatrix_BeforeSetup(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey) // read by mockbunny.New
	configured := newMatrixEnv(t)
	var e *matrixEnv
	changed := true
	for _, c := range matrixCases() {
		if changed {
			e, changed = newMatrixEnvBeforeSetup(t, nil), false
		}
		t.Run(c.route+"/"+c.name, func(t *testing.T) {
			method, path, body := c.req(e)
			for _, role := range []string{roleNoKey, roleInvalid} {
				status, got := e.do(role, method, path, body)
				wantStatus, want := configured.do(role, method, path, body)
				if status != wantStatus || string(got) != string(want) || status != c.expected(role) {
					t.Errorf("%s: %d %s, want %d %s as after the setup", role, status, got, wantStatus, want)
				}
			}

			status := checkCase(t, e, c, roleSetup)
			if c.expected(roleSetup) == http.StatusForbidden {
				status, got := e.do(roleSetup, method, path, body)
				checkSetupRefusal(t, method+" "+path, status, got)
			}
			ids := e.adminIDs(t)
			changed = len(ids) > 0
			if changed != (status == http.StatusCreated) {
				t.Errorf("answer %d, and admin tokens %v", status, ids)
			}
		})
	}
}

// TestSetupKey_NewRoute: a route that someone adds later is closed to the
// bunny.net key, without anyone thinking of it. The same for other methods and
// spellings of the two open routes, and for paths that do not exist.
func TestSetupKey_NewRoute(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newMatrixEnvBeforeSetup(t, nil)
	reached := false
	add := func(router chi.Router, routes ...string) {
		for _, route := range routes {
			method, path, _ := strings.Cut(route, " ")
			router.MethodFunc(method, path, func(w http.ResponseWriter, _ *http.Request) {
				reached = true
				w.WriteHeader(http.StatusNoContent)
			})
		}
	}
	add(subRouter(t, e.handler.(*chi.Mux), "/*"), "GET /new", "POST /dnszone/new", "GET /whoami", "POST /tokens")
	add(subRouter(t, subRouter(t, e.handler.(*chi.Mux), "/admin/*"), "/api/*"),
		"GET /new", "POST /tokens/new", "PUT /tokens", "POST /whoami", "GET /whoami/", "POST /tokens/", "GET /who%61mi", "GET /*")

	for _, request := range []string{
		"GET /new", "POST /dnszone/new", "GET /whoami", "POST /tokens",
		"GET /admin/api/new", "POST /admin/api/tokens/new", "PUT /admin/api/tokens", "POST /admin/api/whoami",
		"GET /admin/api/whoami/", "POST /admin/api/tokens/", "GET /admin/api/who%61mi",
		"GET /admin/api//whoami", "GET /admin/api/x/../whoami", "GET /admin/api/",
		"HEAD /admin/api/whoami", "GET /does-not-exist", "POST /admin/api/does-not-exist",
	} {
		method, path, _ := strings.Cut(request, " ")
		status, body := e.do(roleSetup, method, path, "")
		if checkSetupRefusal(t, request, status, body); reached {
			t.Fatalf("%s reached a handler", request)
		}
	}

	// The new routes do work, or this test shows nothing.
	e.tokens[roleAdmin] = e.createToken(t, matrixMasterKey, newAdminBody).Token
	for _, request := range []string{"GET /new", "POST /tokens", "GET /admin/api/new", "GET /admin/api/who%61mi", "GET /admin/api//whoami"} {
		reached = false
		method, path, _ := strings.Cut(request, " ")
		if status, body := e.do(roleAdmin, method, path, ""); !reached {
			t.Errorf("admin: %s: %d %s, want the new route", request, status, body)
		}
	}
}

// subRouter returns the router that is mounted at pattern.
func subRouter(t *testing.T, router chi.Routes, pattern string) *chi.Mux {
	t.Helper()
	for _, route := range router.Routes() {
		if route.Pattern == pattern && route.SubRoutes != nil {
			return route.SubRoutes.(*chi.Mux)
		}
	}
	t.Fatalf("no router at %s", pattern)
	return nil
}

// TestSetupKey_Log: a refused request with the bunny.net key is in the log.
func TestSetupKey_Log(t *testing.T) {
	logs := captureStdout(t)
	c, err := initializeComponents(&config.Config{LogLevel: "info", DatabasePath: t.TempDir() + "/proxy.db", BunnyAPIKey: matrixMasterKey})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.store.Close() })
	e := &matrixEnv{handler: c.mainRouter, tokens: map[string]string{roleSetup: matrixMasterKey}}
	for _, path := range []string{"/dnszone", "/admin/api/tokens"} {
		before := len(logs())
		e.do(roleSetup, http.MethodGet, path, "")
		lines := map[string]map[string]any{}
		for _, entry := range parseLog(t, logs()[before:]) {
			lines[fmt.Sprint(entry["msg"])] = entry
		}
		wantLine(t, lines, "bunny.net key used for something other than the first setup",
			map[string]any{"level": "WARN", "reason": "permission_denied", "master_key": true, "method": "GET", "path": path})
	}
}

// TestDeploymentGuideSetup runs the steps under "Initial Setup" in
// docs/DEPLOYMENT.md as written, with the values of each answer filled in.
func TestDeploymentGuideSetup(t *testing.T) {
	requireTools(t, "bash", "curl", "jq")
	proxyURL, mock := startDocsProxy(t)
	var zoneID int64
	for id, zone := range mock.GetState() {
		if zone.Domain == docsZone {
			zoneID = id
		}
	}
	raw, err := os.ReadFile("../../docs/DEPLOYMENT.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(raw), "\n## Initial Setup\n")
	section, _, _ = strings.Cut(section, "\n## ")
	blocks := strings.Split(section, "```bash\n")[1:]
	if len(blocks) != 3 {
		t.Fatalf("%d steps, want 3", len(blocks))
	}
	values := append(make([]string, 0, 12), // placeholder, value, ...
		docsBaseURL, proxyURL, "your-bunny-net-api-key", matrixMasterKey, "123456", fmt.Sprint(zoneID))
	run := func(block string) string {
		script, _, _ := strings.Cut(block, "```")
		script = strings.NewReplacer(values...).Replace(script)
		out, err := exec.Command("bash", "-euo", "pipefail", "-c", script).Output()
		if err != nil {
			t.Fatalf("%v\n%s\n%s", err, script, out)
		}
		return string(out)
	}
	for i, placeholder := range []string{"generated-admin-token", "scoped-token-value"} {
		var created createdToken
		if out := run(blocks[i]); json.Unmarshal([]byte(out), &created) != nil || created.Token == "" {
			t.Fatalf("step %d: %s", i+1, out)
		}
		values = append(values, placeholder, created.Token)
	}
	// Step 3 ends with deleting the record that it adds; its ID is in the answer.
	add, remove, ok := strings.Cut(blocks[2], "# Delete the test record when done\n")
	if !ok {
		t.Fatal("step 3 does not delete the record")
	}
	if out := run(add); !strings.Contains(out, docsZone) || !strings.Contains(out, "validation-token") {
		t.Errorf("step 3: %s", out)
	}
	for _, record := range mock.GetZone(zoneID).Records {
		values = append(values, "record-id", fmt.Sprint(record.ID))
	}
	if out := run(remove); out != "" || len(mock.GetZone(zoneID).Records) != 0 {
		t.Errorf("the record is still there: %s", out)
	}
}

// TestSetupKey_Hint: the place that the answer names is there.
func TestSetupKey_Hint(t *testing.T) {
	readme, err := os.ReadFile(readmeFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readme), "\n## Quick Start\n") {
		t.Error("the README has no section Quick Start")
	}
}
