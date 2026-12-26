package main

// Request metrics through the real main router: the label values come from the
// routes and methods the proxy knows, never from what a client sends.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sipico/bunny-api-proxy/internal/config"
)

const (
	requestsTotalName = "bunny_proxy_requests_total"
	authFailuresName  = "bunny_proxy_auth_failures_total"
)

// requestSeries returns the value of every requests_total series, keyed by
// "method path status".
func requestSeries(t *testing.T) map[string]float64 {
	t.Helper()
	return metricSeries(t, requestsTotalName, "method", "path", "status")
}

// metricSeries returns the value of every series of a counter, keyed by the
// values of labelNames. The metrics live in the global registry, so tests
// compare before and after.
func metricSeries(t *testing.T, name string, labelNames ...string) map[string]float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	series := map[string]float64{}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			key := make([]string, len(labelNames))
			for i, l := range labelNames {
				key[i] = labels[l]
			}
			series[strings.Join(key, " ")] = m.GetCounter().GetValue()
		}
	}
	return series
}

// increased returns the series that grew between two snapshots, and by how much.
func increased(before, after map[string]float64) map[string]float64 {
	diff := map[string]float64{}
	for k, v := range after {
		if d := v - before[k]; d > 0 {
			diff[k] = d
		}
	}
	return diff
}

func abbreviated(series map[string]float64) string {
	var b strings.Builder
	n := 0
	for k, v := range series {
		if n++; n > 5 {
			fmt.Fprintf(&b, " ... (%d series in total)", len(series))
			break
		}
		if len(k) > 80 {
			k = fmt.Sprintf("%s...(%d bytes)", k[:80], len(k))
		}
		fmt.Fprintf(&b, "\n  %q = %v", k, v)
	}
	return b.String()
}

// TestMetrics_ClientsCannotCreateSeries sends what an unauthenticated client
// can vary and expects a handful of fixed series, with every request counted.
func TestMetrics_ClientsCannotCreateSeries(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	handler := newMatrixEnv(t).handler
	send := func(method, path string) {
		u, err := url.ParseRequestURI(path)
		if err != nil {
			t.Fatalf("parse path: %v", err)
		}
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Method, req.URL = method, u
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}

	before := requestSeries(t)
	sent := 0.0
	get := func(path string) { send(http.MethodGet, path); sent++ }

	for i := range 1000 {
		switch i % 4 {
		case 0:
			get(fmt.Sprintf("/random-%d", i))
		case 1:
			get(fmt.Sprintf("/dnszone/zone-%d/records", i))
		case 2:
			get(fmt.Sprintf("/admin/random-%d/x", i))
		case 3:
			get(fmt.Sprintf("/admin/api/tokens/token-%d", i))
		}
	}
	for i := range 100 {
		send(fmt.Sprintf("METHOD%d", i), "/health")
		sent++
	}
	get("/%ff")
	get("/dnszone/%ff")
	get("/" + strings.Repeat("a", 900_000))

	got := increased(before, requestSeries(t))
	want := map[string]float64{
		"GET unmatched 401":             250 + 2, // plus /%ff and the 900 KB path
		"GET /dnszone/:id/records 401":  250,
		"GET unmatched 404":             250,
		"GET /admin/api/tokens/:id 401": 250,
		"GET /dnszone/:id 401":          1,
		"other unmatched 405":           100,
	}
	total := 0.0
	for _, v := range got {
		total += v
	}
	if total != sent {
		t.Errorf("counted %v requests, sent %v", total, sent)
	}
	if len(got) != len(want) {
		t.Errorf("%d series for %v requests, want %d:%s", len(got), sent, len(want), abbreviated(got))
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("series %q = %v, want %v", k, got[k], v)
		}
	}
}

// TestMetrics_EveryRouteHasItsOwnLabel sends every matrix case (the matrix
// covers every route of the router, see TestAuthzMatrix_CoversEveryRoute) as
// an admin and without a key: both are counted under the label of the route,
// and no two routes of one method share a label.
func TestMetrics_EveryRouteHasItsOwnLabel(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	labelOf := map[string]string{} // "METHOD label" -> route
	for _, c := range matrixCases() {
		for _, role := range []string{roleAdmin, roleNoKey, roleScoped} {
			e := newMatrixEnv(t)
			method, path, body := c.req(e)
			before := requestSeries(t)
			status, _ := e.do(role, method, path, body)
			got := increased(before, requestSeries(t))

			routeMethod, pattern, _ := strings.Cut(c.route, " ")
			segments := strings.Split(pattern, "/")
			for i, s := range segments {
				if strings.HasPrefix(s, "{") {
					segments[i] = ":id"
				}
			}
			label := routeMethod + " " + strings.Join(segments, "/")
			if key := fmt.Sprint(label, " ", status); len(got) != 1 || got[key] != 1 {
				t.Errorf("%s as %s: series %v, want one request in %q", c.route, role, got, key)
			}
			if other, ok := labelOf[label]; ok && other != c.route {
				t.Errorf("routes %q and %q share the label %q", other, c.route, label)
			}
			labelOf[label] = c.route
		}
	}
	mux, ok := newMatrixEnv(t).handler.(*chi.Mux)
	if !ok {
		t.Fatal("main router is not a *chi.Mux")
	}
	routes := map[string]bool{}
	if err := chi.Walk(mux, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes[method+" "+route] = true
		return nil
	}); err != nil {
		t.Fatalf("walk: %v", err)
	}
	if len(labelOf) != len(routes) {
		t.Errorf("%d labels for %d routes", len(labelOf), len(routes))
	}
}

// TestMetrics_ErrorAnswersAreCounted: 401, 403 and 404 keep their own series.
func TestMetrics_ErrorAnswersAreCounted(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newMatrixEnv(t)
	zone := fmt.Sprintf("/dnszone/%d", e.otherZone)
	for _, tc := range []struct{ role, path, want string }{
		{roleInvalid, zone, "GET /dnszone/:id 401"},
		{roleScoped, zone, "GET /dnszone/:id 403"},
		{roleAdmin, "/dnszone/999999", "GET /dnszone/:id 404"},
		{roleScoped, "/admin/api/tokens", "GET /admin/api/tokens 403"},
		{roleAdmin, "/no/such/route", "GET unmatched 404"},
		{roleNoKey, "/no/such/route", "GET unmatched 401"},
	} {
		before := requestSeries(t)
		e.do(tc.role, http.MethodGet, tc.path, "")
		if got := increased(before, requestSeries(t)); len(got) != 1 || got[tc.want] != 1 {
			t.Errorf("GET %s as %s: series %v, want one request in %q", tc.path, tc.role, got, tc.want)
		}
	}
}

// TestServers_LimitHeaderSize: both servers refuse a request line and headers
// far above what any client of this API needs.
func TestServers_LimitHeaderSize(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	for name, server := range map[string]*http.Server{
		"main":    createServer(&config.Config{}, ok),
		"metrics": createMetricsServer(&config.Config{}, ok),
	} {
		t.Run(name, func(t *testing.T) {
			ts := httptest.NewUnstartedServer(nil)
			ts.Config = server
			ts.Start()
			defer ts.Close()
			for size, want := range map[int]int{
				8 << 10:  http.StatusOK,
				64 << 10: http.StatusRequestHeaderFieldsTooLarge,
			} {
				resp, err := http.Get(ts.URL + "/" + strings.Repeat("a", size))
				if err != nil {
					t.Fatalf("%d byte path: %v", size, err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != want {
					t.Errorf("%d byte path: status %d, want %d", size, resp.StatusCode, want)
				}
			}
		})
	}
}
