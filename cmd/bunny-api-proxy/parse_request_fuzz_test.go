package main

import (
	"bufio"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/proxy"
)

// routeActions is what auth.ParseRequest must find for each route of the DNS
// API.
var routeActions = map[string]auth.Action{
	"GET /dnszone":                                auth.ActionListZones,
	"POST /dnszone":                               auth.ActionCreateZone,
	"POST /dnszone/checkavailability":             auth.ActionCheckAvailability,
	"GET /dnszone/{zoneID}":                       auth.ActionGetZone,
	"POST /dnszone/{zoneID}":                      auth.ActionUpdateZone,
	"DELETE /dnszone/{zoneID}":                    auth.ActionDeleteZone,
	"POST /dnszone/{zoneID}/import":               auth.ActionImportRecords,
	"GET /dnszone/{zoneID}/export":                auth.ActionExportRecords,
	"POST /dnszone/{zoneID}/dnssec":               auth.ActionEnableDNSSEC,
	"DELETE /dnszone/{zoneID}/dnssec":             auth.ActionDisableDNSSEC,
	"POST /dnszone/{zoneID}/certificate/issue":    auth.ActionIssueCertificate,
	"GET /dnszone/{zoneID}/statistics":            auth.ActionGetStatistics,
	"POST /dnszone/records/scan":                  auth.ActionTriggerDNSScan,
	"GET /dnszone/{zoneID}/records/scan":          auth.ActionGetDNSScanResult,
	"GET /dnszone/{zoneID}/records":               auth.ActionListRecords,
	"PUT /dnszone/{zoneID}/records":               auth.ActionAddRecord,
	"POST /dnszone/{zoneID}/records":              auth.ActionAddRecord,
	"POST /dnszone/{zoneID}/records/{recordID}":   auth.ActionUpdateRecord,
	"DELETE /dnszone/{zoneID}/records/{recordID}": auth.ActionDeleteRecord,
}

// FuzzParseRequest checks that the permission check and the handlers look at
// the same thing. The auth middleware reads the path of a request with
// auth.ParseRequest, the router reads it again to choose the handler and its
// IDs: if the two disagree, a permission for one zone could open another.
//
// ParseRequest does not return the ID of the record; the handlers check that
// the record is in the zone.
//
// Run it with: go test -fuzz FuzzParseRequest ./cmd/bunny-api-proxy
func FuzzParseRequest(f *testing.F) {
	// The routes of the proxy, mounted as in production. The handlers only
	// write down what the router matched.
	discard := slog.New(slog.DiscardHandler)
	routes, ok := proxy.NewRouter(proxy.NewHandler(nil, discard), func(next http.Handler) http.Handler { return next }, discard).(chi.Routes)
	if !ok {
		f.Fatal("the proxy's router does not list its routes")
	}
	type match struct{ route, zoneID, recordID string }
	var matched *match
	sub := chi.NewRouter()
	if err := chi.Walk(routes, func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route := method + " " + pattern
		if routeActions[route] == "" {
			f.Errorf("route %s has no action in routeActions", route)
		}
		sub.MethodFunc(method, pattern, func(_ http.ResponseWriter, r *http.Request) {
			matched = &match{route, chi.URLParam(r, "zoneID"), chi.URLParam(r, "recordID")}
		})
		return nil
	}); err != nil {
		f.Fatal(err)
	}
	router := chi.NewRouter()
	router.Mount("/", sub)

	ids := &matrixEnv{allowedZone: 1, otherZone: 2, txtRecord: 10, aRecord: 11, otherTXTRecord: 20}
	for _, c := range matrixCases() {
		if strings.Contains(c.route, " /dnszone") {
			method, path, _ := c.req(ids)
			f.Add(method, path)
		}
	}
	for _, path := range []string{
		"/dnszone/", "/dnszone/1/", "/dnszone//1", "//dnszone/1", "/dnszone/01", "/dnszone/12/records/345", "/dnszone/+1", "/dnszone/-1", "/dnszone/1/../2",
		"/dnszone/%31", "/dnszone/1%2F", "/dnszone/1%2Frecords", "/dnszone/1/records%2F10", "/dnszone/1/records/1%30", "/dnszone/1%0A",
		"/dnszone/1%3Fx", "/dnszone/1?zoneID=2", "/dnszone/1;2", "/dnszone/99999999999999999999", "/dnszone/records", "/dnszone/records/scan/",
		"/dnszone/1/records/scan", "/dnszone/1/records/10/", "http://proxy.example/dnszone/1", "/%64nszone/1", "*",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
			f.Add(method, path)
		}
	}

	f.Fuzz(func(t *testing.T, method, target string) {
		// Read as the server does, which decides what is path and RawPath.
		r, err := http.ReadRequest(bufio.NewReader(strings.NewReader(method + " " + target + " HTTP/1.1\r\nHost: proxy.example\r\n\r\n")))
		if err != nil {
			t.Skip("not an HTTP request")
		}
		r.Body = io.NopCloser(strings.NewReader(`{"Type":3}`))

		matched = nil
		router.ServeHTTP(httptest.NewRecorder(), r)
		if matched == nil {
			return // 404 or 405, whatever ParseRequest finds
		}
		// The handlers read the IDs like this, and answer 400 if they cannot.
		var zoneID int64
		canonical := true
		for name, param := range map[string]string{"zoneID": matched.zoneID, "recordID": matched.recordID} {
			if !strings.Contains(matched.route, "{"+name+"}") {
				continue
			}
			id, err := strconv.ParseInt(param, 10, 64)
			if err != nil {
				return
			}
			canonical = canonical && id >= 0 && strconv.FormatInt(id, 10) == param
			if name == "zoneID" {
				zoneID = id
			}
		}

		got, err := auth.ParseRequest(r)
		if err != nil {
			if canonical {
				t.Errorf("%s %q: the router matches %+v, ParseRequest refuses it: %v", method, target, *matched, err)
			}
			return // refused: at most the client's problem
		}
		if got.Action != routeActions[matched.route] || got.ZoneID != zoneID {
			t.Errorf("%s %q: the router matches %+v, ParseRequest finds %s of zone %d", method, target, *matched, got.Action, got.ZoneID)
		}
	})
}
