package proxy

import (
	"context"
	"errors"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/middleware"
)

// pageBounds returns the slice bounds of a page (from 1) in a list of total
// items. A page past the end is empty. It compares before it multiplies,
// because (page-1)*perPage overflows for very large page numbers.
func pageBounds(page, perPage, total int) (from, to int) {
	from = total
	if page-1 <= total/perPage {
		from = min((page-1)*perPage, total)
	}
	return from, min(from+perPage, total)
}

const (
	// zonesMaxPerPage is bunny.net's default and maximum for GET /dnszone.
	zonesMaxPerPage = 1000
	// zonesAtOnce is how many zones one request reads at the same time.
	zonesAtOnce = 5
)

// listNamedZones answers GET /dnszone for a scoped token. It reads the zones
// of its permissions by ID, because bunny.net's list has pages, and a
// bunny.net key limited to selected zones may not list at all. Search, order
// and paging work like at bunny.net, but only over the zones and records the
// token may see.
func (h *Handler) listNamedZones(ctx context.Context, keyInfo *auth.KeyInfo, opts *bunny.ListZonesOptions) (*bunny.ListZonesResponse, error) {
	ids := auth.GetPermittedZoneIDs(keyInfo)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	fetched, err := h.fetchZones(ctx, ids)
	if err != nil {
		return nil, err
	}

	search := strings.ToLower(opts.Search)
	zones := []bunny.Zone{} // Items is always a list, never null
	for i, zone := range fetched {
		if zone != nil && strings.Contains(strings.ToLower(zone.Domain), search) {
			zone.Records = filterRecordsByPermission(zone.Records, keyInfo, ids[i])
			zones = append(zones, *zone)
		}
	}

	// Values below 1 count as not given, as for the other tokens.
	page, perPage := max(opts.Page, 1), zonesMaxPerPage
	if opts.PerPage > 0 {
		perPage = min(opts.PerPage, zonesMaxPerPage)
	}
	from, to := pageBounds(page, perPage, len(zones))
	return &bunny.ListZonesResponse{
		CurrentPage:  page,
		TotalItems:   len(zones),
		HasMoreItems: to < len(zones),
		Items:        zones[from:to],
	}, nil
}

// fetchZones reads zones by ID, a few at a time. The result has one entry per
// ID: nil for a zone that is deleted at bunny.net, or that the proxy's
// bunny.net key may not use. If no zone could be read and the key was refused
// for at least one, or if a zone cannot be read for any other reason, it
// returns an error, so that an incomplete list never looks complete. A
// failure of the second kind also stops the remaining reads.
// All its goroutines have ended when it returns.
func (h *Handler) fetchZones(ctx context.Context, ids []int64) ([]*bunny.Zone, error) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	var (
		wg      sync.WaitGroup
		next    atomic.Int64
		read    atomic.Bool // at least one zone
		zones   = make([]*bunny.Zone, len(ids))
		refused = make([]error, len(ids))

		failOnce, panicOnce sync.Once
		failure             error // the first; later ones may come from stop
		panicked            any
	)
	for range min(zonesAtOnce, len(ids)) {
		wg.Go(func() {
			// A panic in a goroutine would end the whole proxy: hand it to
			// the goroutine of the request, where the middleware handles it.
			defer func() {
				if value := recover(); value != nil {
					h.log(ctx).Error("Panic while reading a zone", "stack", string(debug.Stack()))
					panicOnce.Do(func() { panicked = value })
					stop()
				}
			}()
			for ctx.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= len(ids) {
					return
				}
				zone, err := h.getZone(ctx, ids[i])
				switch {
				case err == nil:
					zones[i] = zone
					read.Store(true)
				case errors.Is(err, bunny.ErrNotFound):
				case bunny.IsKeyRefusal(err):
					refused[i] = err
				default:
					failOnce.Do(func() { failure = err })
					stop()
				}
			}
		})
	}
	wg.Wait()
	if panicked != nil {
		panic(panicked)
	}
	if failure != nil {
		return nil, failure
	}
	if err := ctx.Err(); err != nil { // the request ended between two zones
		return nil, err
	}

	var refusedIDs []int64
	var firstRefusal error
	for i, err := range refused {
		if err != nil {
			if firstRefusal == nil {
				firstRefusal = err
			}
			refusedIDs = append(refusedIDs, ids[i])
		}
	}
	if !read.Load() && firstRefusal != nil {
		return nil, &zonesRefusedError{firstRefusal, refusedIDs}
	}
	for _, id := range refusedIDs {
		h.log(ctx).Warn("zone left out of the zone list: the proxy's bunny.net key has no access to it", "zone_id", id)
	}
	return zones, nil
}

// HandleListZones lists the DNS zones the token may see, with optional
// filtering. Admins get bunny.net's own list.
func (h *Handler) HandleListZones(w http.ResponseWriter, r *http.Request) {
	opts := &bunny.ListZonesOptions{}

	// Parse optional query parameters
	if pageStr := r.URL.Query().Get("page"); pageStr != "" {
		page, err := strconv.Atoi(pageStr)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid page parameter")
			return
		}
		opts.Page = page
	}

	if perPageStr := r.URL.Query().Get("perPage"); perPageStr != "" {
		perPage, err := strconv.Atoi(perPageStr)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid perPage parameter")
			return
		}
		opts.PerPage = perPage
	}

	if search := r.URL.Query().Get("search"); search != "" {
		opts.Search = search
	}

	keyInfo := auth.GetKeyInfo(r.Context())
	var result *bunny.ListZonesResponse
	var err error
	if keyInfo != nil {
		result, err = h.listNamedZones(r.Context(), keyInfo, opts)
	} else {
		result, err = h.client.ListZones(r.Context(), opts)
	}
	if err != nil {
		handleBunnyError(w, r, err)
		return
	}

	// Log the request
	h.log(r.Context()).Info("list zones", "page", opts.Page, "per_page", opts.PerPage)

	// Return successful response
	writeJSON(w, r, http.StatusOK, result)
}

// HandleCreateZone creates a new DNS zone.
// POST /dnszone
// Body: {"Domain": "example.com"}
func (h *Handler) HandleCreateZone(w http.ResponseWriter, r *http.Request) {
	// Parse request body
	var req struct {
		Domain string `json:"Domain"`
	}
	if err := middleware.DecodeJSON(r, &req); err != nil {
		writeBodyError(w, r, err)
		return
	}

	if req.Domain == "" {
		writeError(w, http.StatusBadRequest, "missing domain")
		return
	}

	// Create zone via bunny client
	zone, err := h.client.CreateZone(r.Context(), req.Domain)
	if err != nil {
		handleBunnyError(w, r, err)
		return
	}

	// Log the request
	h.log(r.Context()).Info("create zone", "domain", req.Domain, "zone_id", zone.ID)

	// Return successful response
	writeJSON(w, r, http.StatusCreated, zone)
}

// HandleGetZone retrieves a single DNS zone by ID.
func (h *Handler) HandleGetZone(w http.ResponseWriter, r *http.Request) {
	zoneID, ok := parseID(w, r, "zone")
	if !ok {
		return
	}

	zone, err := h.getZone(r.Context(), zoneID)
	if err != nil {
		handleBunnyError(w, r, err)
		return
	}

	// Filter records if scoped key
	keyInfo := auth.GetKeyInfo(r.Context())
	zone.Records = filterRecordsByPermission(zone.Records, keyInfo, zoneID)

	// Log the request
	h.log(r.Context()).Info("get zone", "zone_id", zoneID)

	// Return successful response
	writeJSON(w, r, http.StatusOK, zone)
}

// HandleDeleteZone deletes a DNS zone by ID.
// DELETE /dnszone/{zoneID}
func (h *Handler) HandleDeleteZone(w http.ResponseWriter, r *http.Request) {
	zoneID, ok := parseID(w, r, "zone")
	if !ok {
		return
	}

	// Delete zone via bunny client
	if err := h.client.DeleteZone(r.Context(), zoneID); err != nil {
		handleBunnyError(w, r, err)
		return
	}

	// Log the request
	h.log(r.Context()).Info("delete zone", "zone_id", zoneID)

	// Return successful response (204 No Content)
	w.WriteHeader(http.StatusNoContent)
}

// HandleUpdateZone updates zone-level settings.
// POST /dnszone/{zoneID}
// Admin only — zone settings are sensitive operations.
func (h *Handler) HandleUpdateZone(w http.ResponseWriter, r *http.Request) {
	zoneID, ok := parseID(w, r, "zone")
	if !ok {
		return
	}

	var req bunny.UpdateZoneRequest
	if err := middleware.DecodeJSON(r, &req); err != nil {
		writeBodyError(w, r, err)
		return
	}

	zone, err := h.client.UpdateZone(r.Context(), zoneID, &req)
	if err != nil {
		handleBunnyError(w, r, err)
		return
	}

	h.log(r.Context()).Info("update zone", "zone_id", zoneID)
	writeJSON(w, r, http.StatusOK, zone)
}

// HandleCheckAvailability checks if a domain name is available to be added as a DNS zone.
// POST /dnszone/checkavailability
// Admin only — zone-less operation for zone creation workflows.
func (h *Handler) HandleCheckAvailability(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"Name"`
	}
	if err := middleware.DecodeJSON(r, &req); err != nil {
		writeBodyError(w, r, err)
		return
	}

	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "missing domain name")
		return
	}

	result, err := h.client.CheckZoneAvailability(r.Context(), req.Name)
	if err != nil {
		handleBunnyError(w, r, err)
		return
	}

	h.log(r.Context()).Info("check zone availability", "name", req.Name, "available", result.Available)

	writeJSON(w, r, http.StatusOK, result)
}
