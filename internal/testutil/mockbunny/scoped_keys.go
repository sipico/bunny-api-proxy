package mockbunny

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// Permissions a scoped bunny.net API key can have for DNS zones.
const (
	PermissionRead       = "DnsZone.Read"
	PermissionUpdate     = "DnsZone.Update"
	PermissionCreate     = "DnsZone.Create"
	PermissionDelete     = "DnsZone.Delete"
	PermissionStatistics = "DnsZone.Statistics"
)

// ScopedKey is a scoped API key, as bunny.net issues them:
// https://bunny.net/docs/api-reference/scoped-api-keys.md
type ScopedKey struct {
	Key         string
	Permissions []string
	ZoneIDs     []int64   // the only zones the key may use; empty = all zones
	ExpiresAt   time.Time // zero = never

	// Set for keys made through POST /apikey/scoped.
	id, name  string
	resources map[string][]string
	noZones   bool // Resources has no DNS zone: the key covers none
}

// scopedPermissions lists, per route, the permissions bunny.net accepts from
// a scoped key (any one is enough). A route that is not listed does not
// accept scoped keys. TestScopedPermissionsMatchSpec compares the /dnszone
// routes with bunny.net's spec.
var scopedPermissions = map[string][]string{
	"GET /dnszone":                          {PermissionRead, PermissionUpdate},
	"POST /dnszone":                         {PermissionCreate},
	"POST /dnszone/checkavailability":       {PermissionRead, PermissionUpdate, PermissionCreate},
	"GET /dnszone/{id}":                     {PermissionRead, PermissionUpdate},
	"POST /dnszone/{id}":                    {PermissionUpdate},
	"DELETE /dnszone/{id}":                  {PermissionDelete},
	"POST /dnszone/{id}/import":             {PermissionUpdate},
	"GET /dnszone/{id}/export":              {PermissionRead, PermissionUpdate},
	"POST /dnszone/{id}/dnssec":             {PermissionUpdate},
	"DELETE /dnszone/{id}/dnssec":           {PermissionUpdate},
	"POST /dnszone/{id}/certificate/issue":  {PermissionUpdate},
	"GET /dnszone/{id}/statistics":          {PermissionStatistics},
	"POST /dnszone/records/scan":            {PermissionUpdate, PermissionCreate},
	"GET /dnszone/{id}/records/scan":        {PermissionRead, PermissionUpdate},
	"GET /dnszone/{zoneId}/records":         {PermissionRead, PermissionUpdate},
	"PUT /dnszone/{zoneId}/records":         {PermissionUpdate},
	"POST /dnszone/{zoneId}/records/{id}":   {PermissionUpdate},
	"DELETE /dnszone/{zoneId}/records/{id}": {PermissionUpdate},
	"GET /pullzone":                         {"PullZone.Read", "PullZone.Update"},
}

// AddScopedKey registers a scoped API key. From then on the server requires
// a known key, also when BUNNY_API_KEY is not set. This method is thread-safe.
func (s *Server) AddScopedKey(key ScopedKey) {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	s.state.scopedKeys[key.Key] = &key
}

// RevokeScopedKey makes a scoped API key invalid, like deleting it at
// bunny.net. This method is thread-safe.
func (s *Server) RevokeScopedKey(key string) {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	// The entry stays, so that revoking the last key does not turn off
	// authentication.
	s.state.scopedKeys[key] = nil
}

// authMiddleware imitates bunny.net's authentication. The BUNNY_API_KEY is an
// account key with full access; scoped keys are limited to their permissions
// and zones. Without either, authentication is off.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accessKey := r.Header.Get("AccessKey")

		s.state.mu.RLock()
		authRequired := s.apiKey != "" || len(s.state.scopedKeys) > 0
		scoped := s.state.scopedKeys[accessKey]
		s.state.mu.RUnlock()

		if !authRequired || (s.apiKey != "" && accessKey == s.apiKey) {
			next.ServeHTTP(w, r)
			return
		}
		if scoped == nil || (!scoped.ExpiresAt.IsZero() && !time.Now().Before(scoped.ExpiresAt)) {
			writeUnauthorized(w)
			return
		}
		accepted := scopedPermissions[r.Method+" "+chi.RouteContext(r.Context()).RoutePattern()]
		if len(accepted) == 0 {
			writeUnauthorized(w)
			return
		}
		if !scoped.hasAnyPermission(accepted) || !scoped.coversZone(s.requestZoneID(r)) {
			writeForbidden(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// writeForbidden refuses a scoped key like the real API (measured on
// 2026-12-25 with cmd/scopedkeys): the fields start with a capital on some
// endpoints and with a small letter on the others.
func writeForbidden(w http.ResponseWriter, r *http.Request) {
	const message = "The scoped API key does not have permission to perform this action."
	body := `{"errorKey":"scopedApiKey.forbidden","message":"` + message + `","field":"ScopedApiKey"}`
	for _, end := range []string{"/dnssec", "/statistics", "/records/scan"} {
		if strings.HasSuffix(r.URL.Path, end) {
			body = `{"ErrorKey":"scopedApiKey.forbidden","Field":"ScopedApiKey","Message":"` + message + `"}`
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	//nolint:errcheck // Error responses are best effort
	w.Write([]byte(body))
}

func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	//nolint:errcheck // Error responses are best effort
	w.Write([]byte(`{"ErrorKey":"unauthorized","Message":"The request authorization header is not valid.\r"}`))
}

func (k *ScopedKey) hasAnyPermission(accepted []string) bool {
	return slices.ContainsFunc(accepted, func(p string) bool { return slices.Contains(k.Permissions, p) })
}

// coversZone reports whether the key may use the zone. Zone 0 stands for a
// request without a zone ID (list, create, check availability), which
// bunny.net always counts as a request for all zones.
func (k *ScopedKey) coversZone(id int64) bool {
	return !k.noZones && len(k.ZoneIDs) == 0 || slices.Contains(k.ZoneIDs, id)
}

// requestZoneID returns the ID of the zone a request is about, or 0.
func (s *Server) requestZoneID(r *http.Request) int64 {
	param := chi.URLParam(r, "zoneId")
	if param == "" {
		param = chi.URLParam(r, "id")
	}
	if param != "" {
		id, err := strconv.ParseInt(param, 10, 64)
		if err != nil {
			return 0
		}
		return id
	}
	if chi.RouteContext(r.Context()).RoutePattern() == "/dnszone/records/scan" {
		return s.scanZoneID(r)
	}
	return 0
}

// scanZoneID returns the zone of a POST /dnszone/records/scan, or 0. A scan
// names a zone ID or a domain; like the real API, a domain counts as the zone
// with that domain. That a domain without a zone needs a key for all zones is
// our assumption; cmd/scopedkeys checks it. That invalid JSON and an empty
// body count as a request without a zone, so that a key limited to zones gets
// 403 and not 400, is also an assumption, and nothing checks that one.
func (s *Server) scanZoneID(r *http.Request) int64 {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return 0
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var req struct {
		ZoneID int64 `json:"ZoneId"`
		Domain string
	}
	if json.Unmarshal(body, &req) != nil {
		return 0
	}
	if req.ZoneID != 0 {
		return req.ZoneID
	}
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()
	for id, zone := range s.state.zones {
		if strings.EqualFold(zone.Domain, req.Domain) {
			return id
		}
	}
	return 0
}
