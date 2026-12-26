package admin

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
)

// zoneCheckTimeout is the time for all calls to bunny.net that check the
// zones of one new token or permission. It is much shorter than the deadline
// of the request, so that the token can always be created after it.
const zoneCheckTimeout = 5 * time.Second

// ZoneGetter reads a zone from bunny.net with the proxy's own key.
type ZoneGetter interface {
	GetZone(ctx context.Context, id int64) (*bunny.Zone, error)
}

// SetZoneGetter turns on the warning for a token or permission whose zone the
// proxy's bunny.net key cannot reach.
func (h *Handler) SetZoneGetter(z ZoneGetter) {
	h.zones = z
}

// zoneWarnings reads the zones at bunny.net, one after another, and returns a
// warning for each one that the proxy's key may not use or that does not
// exist, and for each of the record names that has the name of the zone in it:
// a new record cannot have such a name. When bunny.net does not answer normally
// or in time, it stops and returns the warnings it has. Call it before writing
// to the database: a client that disconnects during the check then leaves
// nothing behind.
func (h *Handler) zoneWarnings(ctx context.Context, zoneIDs []int64, names []string) []string {
	if h.zones == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, zoneCheckTimeout)
	defer cancel()

	var warnings []string
	zoneIDs = slices.Clone(zoneIDs)
	slices.Sort(zoneIDs)
	for _, id := range slices.Compact(zoneIDs) {
		zone, err := h.zones.GetZone(ctx, id)
		switch {
		case err == nil:
			for _, name := range names {
				if zone.Domain != "" && strings.Contains(strings.ToLower(name), strings.ToLower(zone.Domain)) {
					warnings = append(warnings, fmt.Sprintf("zone %d: the token cannot add a record for %q, because the name of the zone (%s) is in it. "+
						"Write names relative to the zone, for example \"www\".", id, name, zone.Domain))
				}
			}
		case errors.Is(err, bunny.ErrForbidden):
			warnings = append(warnings, fmt.Sprintf("zone %d: bunny.net does not let the proxy read this zone (HTTP 403), so the token does not work for it. "+
				"The proxy's bunny.net key needs DnsZone.Read or DnsZone.Update for this zone, and must be allowed from the proxy's IP address.", id))
		case errors.Is(err, bunny.ErrNotFound):
			warnings = append(warnings, fmt.Sprintf("zone %d: bunny.net has no zone with this ID. Check the ID.", id))
		default:
			h.log(ctx).Warn("could not check the zones of a new token or permission", "zone_id", id, "error", err)
			return warnings
		}
	}
	return warnings
}
