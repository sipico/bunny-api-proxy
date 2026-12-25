package proxy

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/bunny"
)

// Permissions a scoped bunny.net API key can have for DNS zones.
const (
	permissionRead       = "DnsZone.Read"
	permissionUpdate     = "DnsZone.Update"
	permissionCreate     = "DnsZone.Create"
	permissionDelete     = "DnsZone.Delete"
	permissionStatistics = "DnsZone.Statistics"
)

// keyPermissions lists, per route, the permissions bunny.net accepts from the
// proxy's own key; any one of them is enough. It is only used to explain a
// refusal: bunny.net decides. The tests compare it with bunny.net's spec and
// with the router.
var keyPermissions = map[string][]string{
	"GET /dnszone":                                {permissionRead, permissionUpdate},
	"POST /dnszone":                               {permissionCreate},
	"POST /dnszone/checkavailability":             {permissionRead, permissionUpdate, permissionCreate},
	"GET /dnszone/{zoneID}":                       {permissionRead, permissionUpdate},
	"POST /dnszone/{zoneID}":                      {permissionUpdate},
	"DELETE /dnszone/{zoneID}":                    {permissionDelete},
	"POST /dnszone/{zoneID}/import":               {permissionUpdate},
	"GET /dnszone/{zoneID}/export":                {permissionRead, permissionUpdate},
	"POST /dnszone/{zoneID}/dnssec":               {permissionUpdate},
	"DELETE /dnszone/{zoneID}/dnssec":             {permissionUpdate},
	"POST /dnszone/{zoneID}/certificate/issue":    {permissionUpdate},
	"GET /dnszone/{zoneID}/statistics":            {permissionStatistics},
	"POST /dnszone/records/scan":                  {permissionUpdate, permissionCreate},
	"GET /dnszone/{zoneID}/records/scan":          {permissionRead, permissionUpdate},
	"GET /dnszone/{zoneID}/records":               {permissionRead, permissionUpdate},
	"PUT /dnszone/{zoneID}/records":               {permissionUpdate},
	"POST /dnszone/{zoneID}/records":              {permissionUpdate}, // the proxy's alias for PUT
	"POST /dnszone/{zoneID}/records/{recordID}":   {permissionUpdate},
	"DELETE /dnszone/{zoneID}/records/{recordID}": {permissionUpdate},
}

const keyNotAllowed = "the proxy's bunny.net key is not allowed to do this. "

// allZonesRefusedError is returned when the proxy's bunny.net key may use
// none of a token's zones. It wraps bunny.net's answer for the first one.
type allZonesRefusedError struct {
	error
	zoneIDs []int64
}

func (e *allZonesRefusedError) Unwrap() error { return e.error }

// handleRefusedKey answers a request for which bunny.net refused the proxy's
// own key (a scoped key without the permission or zone, or a disallowed IP
// address). It is a 502, not a 403: that would tell the client that its own
// token lacks permission. The log and the answer to an admin say what the key
// needs. A scoped token must not learn how the key is set up.
func handleRefusedKey(w http.ResponseWriter, r *http.Request, err error) {
	route := r.Method
	if rctx := chi.RouteContext(r.Context()); rctx != nil {
		route += " " + rctx.RoutePattern()
	}
	needs := keyPermissions[route]

	var apiErr *bunny.APIError
	if !errors.As(err, &apiErr) {
		apiErr = &bunny.APIError{}
	}
	_, pattern, _ := strings.Cut(route, " ")
	attrs := []any{"method", r.Method, "route", pattern}
	zone := "all zones"
	var refused *allZonesRefusedError
	if id, idErr := strconv.ParseInt(chi.URLParam(r, "zoneID"), 10, 64); idErr == nil {
		attrs = append(attrs, "zone_id", id)
		zone = fmt.Sprintf("zone %d", id)
	} else if errors.As(err, &refused) {
		attrs = append(attrs, "zone_ids", refused.zoneIDs)
	}
	attrs = append(attrs, "needs_any_of", strings.Join(needs, ", "),
		"error_key", apiErr.ErrorKey, "error_message", apiErr.Message)
	slog.Default().Error("bunny.net refused the proxy's API key", attrs...)

	if len(needs) == 0 || !auth.IsAdminFromContext(r.Context()) {
		writeError(w, http.StatusBadGateway,
			keyNotAllowed+"Your own token is not the problem; ask the administrator of the proxy.")
		return
	}

	var note string
	switch route {
	case "GET /dnszone":
		note = " A key limited to selected zones cannot list zones, but its zones can still be opened by ID (GET /dnszone/{id})."
	case "POST /dnszone/records/scan":
		zone = "the zone of this domain"
	}
	writeError(w, http.StatusBadGateway, fmt.Sprintf(
		"%sIt needs %s for %s, and must be allowed from the proxy's IP address.%s",
		keyNotAllowed, strings.Join(needs, " or "), zone, note))
}
