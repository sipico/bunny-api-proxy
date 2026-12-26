package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/proxy"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// TestAuthzLayers: the admin endpoints of the DNS API are closed to scoped
// tokens twice, by CheckPermissions in the auth middleware and by requireAdmin
// in the router. In the authorization matrix each of them hides that the other
// one is missing, so this test looks at them one by one. It uses all requests
// of the matrix to routes that never let a scoped token through.
//
// The token's permission even names the action of the request: no permission
// opens an admin endpoint.
func TestAuthzLayers(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey) // read by mockbunny.New
	e := newMatrixEnv(t)
	authenticator := auth.NewAuthenticator(e.store, auth.NewBootstrapService(e.store, matrixMasterKey))

	open := map[string]bool{} // routes that let a scoped token through in some case
	for _, c := range matrixCases() {
		if c.want[roleScoped] != http.StatusForbidden {
			open[c.route] = true
		}
	}
	tested := 0
	for i, c := range matrixCases() {
		if open[c.route] || !strings.Contains(c.route, " /dnszone") {
			continue
		}
		tested++
		method, path, body := c.req(e)
		newRequest := func() *http.Request {
			r := httptest.NewRequest(method, path, strings.NewReader(body))
			r.Header.Set("AccessKey", fmt.Sprintf("layers-%d", i))
			return r
		}
		parsed, err := auth.ParseRequest(newRequest())
		if err != nil {
			t.Fatalf("%s: %v", c.route, err)
		}
		token, err := e.store.CreateToken(t.Context(), "layers", false, auth.HashToken(fmt.Sprintf("layers-%d", i)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.AddPermissionForToken(t.Context(), token.ID, &storage.Permission{
			ZoneID: e.allowedZone, AllowedActions: []string{string(parsed.Action)}, RecordTypes: []string{"TXT"}}); err != nil {
			t.Fatal(err)
		}

		passed := false
		check := func(layer string, handler http.Handler) {
			passed = false
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, newRequest())
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "admin_required") || passed {
				t.Errorf("%s (%s): the %s alone answers %d %s, passed on %v; want 403 admin_required", c.route, c.name, layer, w.Code, w.Body.String(), passed)
			}
		}
		check("auth middleware", authenticator.Authenticate(authenticator.CheckPermissions(
			http.HandlerFunc(func(http.ResponseWriter, *http.Request) { passed = true }))))
		if c.route == "POST /dnszone" {
			continue // checked once, in the auth middleware
		}
		client := bunny.NewClient(matrixMasterKey, bunny.WithBaseURL(e.mock.URL()))
		check("router", proxy.NewRouter(proxy.NewHandler(client, slog.New(slog.DiscardHandler)), authenticator.Authenticate, slog.New(slog.DiscardHandler)))
	}
	if tested == 0 {
		t.Error("no admin endpoint was tested")
	}
}
