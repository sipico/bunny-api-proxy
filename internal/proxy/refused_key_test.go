package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// routerRoutes returns every route of the proxy router, as "METHOD pattern".
func routerRoutes(t *testing.T) []string {
	t.Helper()
	router, ok := NewRouter(NewHandler(nil, nil), func(next http.Handler) http.Handler { return next }, nil).(chi.Routes)
	if !ok {
		t.Fatal("the router cannot list its routes")
	}
	var routes []string
	if err := chi.Walk(router, func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes = append(routes, method+" "+pattern)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return routes
}

// TestKeyPermissions_EveryRoute: the table has exactly the proxied routes.
func TestKeyPermissions_EveryRoute(t *testing.T) {
	routes := routerRoutes(t)
	for _, route := range routes {
		if len(keyPermissions[route]) == 0 {
			t.Errorf("%s is not in keyPermissions", route)
		}
	}
	for route := range keyPermissions {
		if !slices.Contains(routes, route) {
			t.Errorf("%s is in keyPermissions, but the router has no such route", route)
		}
	}
}

// TestKeyPermissions_MatchSpec compares the table with the permissions that
// bunny.net's spec names in the description of each endpoint. mockbunny has
// its own table and test, so that a mistake in one cannot hide in the other.
func TestKeyPermissions_MatchSpec(t *testing.T) {
	raw, err := os.ReadFile("../../docs/bunny-api-official-docs/openapi-v3.json")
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
	param, permission := regexp.MustCompile(`\{[^}]*\}`), regexp.MustCompile(`DnsZone\.\w+`)
	inSpec := map[string][]string{} // by route, all parameters named {}
	for path, operations := range spec.Paths {
		for method, op := range operations {
			inSpec[strings.ToUpper(method)+" "+param.ReplaceAllString(path, "{}")] = permission.FindAllString(op.Description, -1)
		}
	}

	for route, got := range keyPermissions {
		specRoute := param.ReplaceAllString(route, "{}")
		if route == "POST /dnszone/{zoneID}/records" { // the proxy's alias
			specRoute = "PUT /dnszone/{}/records"
		}
		want := slices.Clone(inSpec[specRoute])
		slices.Sort(want)
		sorted := slices.Sorted(slices.Values(got))
		if len(want) == 0 || !slices.Equal(sorted, want) {
			t.Errorf("%s: table says %v, the spec says %v", route, sorted, want)
		}
	}
}

// TestRefusedKey_Answers: an admin reads what the key needs, a scoped token
// does not. All routes are tested through the real stack in
// cmd/bunny-api-proxy (upstream_key_test.go).
func TestRefusedKey_Answers(t *testing.T) { // not parallel: replaces the default logger
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)

	forbidden := fmt.Errorf("bunny: %w", &bunny.APIError{StatusCode: http.StatusForbidden, ErrorKey: "scopedApiKey.forbidden"})
	client := &mockBunnyClient{
		listZonesFunc: func(context.Context, *bunny.ListZonesOptions) (*bunny.ListZonesResponse, error) {
			return nil, forbidden
		},
		getZoneFunc: func(context.Context, int64) (*bunny.Zone, error) { return nil, forbidden },
		triggerDNSScanFunc: func(context.Context, *bunny.DNSScanRequest) (*bunny.DNSScanTriggerResponse, error) {
			return nil, forbidden
		},
	}
	const general = keyNotAllowed + "Your own token is not the problem; ask the administrator of the proxy."
	const readFor = keyNotAllowed + "It needs DnsZone.Read or DnsZone.Update for "
	for _, tc := range []struct {
		admin              bool
		method, path, body string
		want, log          string
	}{
		{true, http.MethodGet, "/dnszone/12", "", readFor + "zone 12, and must be allowed from the proxy's IP address.",
			`"method":"GET","route":"/dnszone/{zoneID}","zone_id":12,"needs_any_of":"DnsZone.Read, DnsZone.Update"`},
		{true, http.MethodGet, "/dnszone", "", readFor + "all zones, and must be allowed from the proxy's IP address. " +
			"A key limited to selected zones cannot list zones, but its zones can still be opened by ID (GET /dnszone/{id}).",
			`"route":"/dnszone","needs_any_of"`},
		{true, http.MethodPost, "/dnszone/records/scan", `{"Domain":"a.example"}`,
			keyNotAllowed + "It needs DnsZone.Update or DnsZone.Create for the zone of this domain, and must be allowed from the proxy's IP address.",
			`"route":"/dnszone/records/scan","needs_any_of"`},
		{false, http.MethodGet, "/dnszone/12", "", general, `"zone_id":12`},
		{false, http.MethodGet, "/dnszone", "", general, `"route":"/dnszone","zone_ids":[12,34]`},
	} {
		logs.Reset()
		login := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := auth.WithAdmin(r.Context(), tc.admin)
				if !tc.admin {
					ctx = auth.WithPermissions(auth.WithToken(ctx, &storage.Token{ID: 1}), []*storage.Permission{{ZoneID: 34}, {ZoneID: 12}})
				}
				next.ServeHTTP(w, r.WithContext(ctx))
			})
		}
		w := httptest.NewRecorder()
		NewRouter(NewHandler(client, slog.New(slog.DiscardHandler)), login, slog.New(slog.DiscardHandler)).
			ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		var answer struct{ Error string }
		if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || w.Code != http.StatusBadGateway || answer.Error != tc.want {
			t.Errorf("admin %v: %s %s = %d %s, want 502 %q", tc.admin, tc.method, tc.path, w.Code, w.Body, tc.want)
		}
		if !strings.Contains(logs.String(), tc.log) || strings.Count(logs.String(), "\n") != 1 {
			t.Errorf("admin %v: %s %s: log %s, want one line with %s", tc.admin, tc.method, tc.path, logs.String(), tc.log)
		}
	}
}

// TestRefusedKey_OtherCause: a 403 that does not name the key, for example
// from a gateway, is a 502 too. The admin's answer and the log do not claim
// that the key is the cause; a scoped token gets the same text as always.
func TestRefusedKey_OtherCause(t *testing.T) { // not parallel: replaces the default logger
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)
	for admin, want := range map[bool]string{
		true: "bunny.net refused this request (HTTP 403), but did not say that the proxy's key is the cause. " +
			"The key may not be allowed from the proxy's IP address, or something between the proxy and bunny.net refused the request. See the proxy's log.",
		false: keyNotAllowed + "Your own token is not the problem; ask the administrator of the proxy.",
	} {
		logs.Reset()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/dnszone", nil)
		handleBunnyError(w, r.WithContext(auth.WithAdmin(r.Context(), admin)), &bunny.APIError{StatusCode: http.StatusForbidden})
		var answer struct{ Error string }
		if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || w.Code != http.StatusBadGateway || answer.Error != want {
			t.Errorf("admin %v: %d %s, want 502 %q", admin, w.Code, w.Body, want)
		}
		if !strings.Contains(logs.String(), "without naming the proxy's API key") || strings.Contains(logs.String(), "needs_any_of") {
			t.Errorf("admin %v: log %s", admin, logs.String())
		}
	}
}

// TestRefusedKey_ZoneList: one zone of the token is deleted and the other
// refused. The only log line names the refused zone.
func TestRefusedKey_ZoneList(t *testing.T) { // not parallel: replaces the default logger
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)
	client := &mockBunnyClient{getZoneFunc: func(_ context.Context, id int64) (*bunny.Zone, error) {
		if id == 1 {
			return nil, bunny.ErrNotFound
		}
		return nil, &bunny.APIError{StatusCode: http.StatusForbidden, ErrorKey: "scopedApiKey.forbidden"}
	}}
	if w := listZonesAs(client, &logs, 1, 2); w.Code != http.StatusBadGateway {
		t.Errorf("answer %d %s, want 502", w.Code, w.Body)
	}
	if !strings.Contains(logs.String(), `"zone_ids":[2]`) || strings.Count(logs.String(), "\n") != 1 {
		t.Errorf("log %s, want one line with zone 2", logs.String())
	}
}
