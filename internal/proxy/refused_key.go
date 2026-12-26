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
	"github.com/sipico/bunny-api-proxy/internal/logging"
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

// zonesRefusedError is returned when none of a token's zones could be read,
// because the proxy's bunny.net key may not use these (any others are deleted).
// It wraps bunny.net's answer for the first one.
type zonesRefusedError struct {
	error
	zoneIDs []int64
}

func (e *zonesRefusedError) Unwrap() error { return e.error }

// handleRefusedKey answers a request that bunny.net refused with a 403: the
// proxy's own key lacks the permission or zone, or may not be used from the
// proxy's IP address. The answer is a 502, not a 403: that would tell the client that its own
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
	if id, idErr := strconv.ParseInt(chi.URLParam(r, "zoneID"), 10, 64); idErr == nil {
		attrs = append(attrs, "zone_id", id)
		zone = fmt.Sprintf("zone %d", id)
	} else if refused, ok := errors.AsType[*zonesRefusedError](err); ok {
		attrs = append(attrs, "zone_ids", refused.zoneIDs)
	}
	keyNamed := bunny.IsKeyRefusal(err)
	msg := "bunny.net refused a request, without naming the proxy's API key as the cause"
	if keyNamed {
		msg = "bunny.net refused the proxy's API key"
		attrs = append(attrs, "needs_any_of", strings.Join(needs, ", "))
	}
	logging.FromContext(r.Context(), slog.Default()).Error(msg, append(attrs, "error_key", apiErr.ErrorKey, "error_message", apiErr.Message)...)

	if !auth.IsAdminFromContext(r.Context()) {
		writeError(w, http.StatusBadGateway,
			keyNotAllowed+"Your own token is not the problem; ask the administrator of the proxy.")
		return
	}
	if !keyNamed {
		writeError(w, http.StatusBadGateway, "bunny.net refused this request (HTTP 403), but did not say that the proxy's key is the cause. "+
			"The key may not be allowed from the proxy's IP address, or something between the proxy and bunny.net refused the request. See the proxy's log.")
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
