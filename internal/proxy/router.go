// Package proxy implements the API proxy for bunny.net requests.
package proxy

import (
	"log/slog"
	"net/http"
	"runtime/debug"

	"github.com/go-chi/chi/v5"
	"github.com/sipico/bunny-api-proxy/internal/middleware"
)

const (
	// maxAtOnce is how many requests work at the same time. More do not make the
	// proxy faster: with thousands, it spends most of its time cleaning up memory.
	// If bunny.net needs 0.1 seconds per answer, this still allows 2,500 per second.
	maxAtOnce = 256
	// memoryPerRequest is the part of GOMEMLIMIT for each of them, so that there are
	// fewer with less than 256 MB. Most need much less, but some have large zones.
	memoryPerRequest = 1 << 20
)

// atOnce returns how many requests work at the same time.
func atOnce() int {
	limit := debug.SetMemoryLimit(-1) // only reads it
	return int(min(maxAtOnce, max(1, limit/memoryPerRequest)))
}

// NewRouter creates a Chi router with all proxy endpoints. The main router
// sets the request ID and handles panics.
// The authMiddleware parameter should be auth.Middleware(validator).
// The logger parameter is used for debug logging of requests before they are
// authenticated: method, path and size. Headers and bodies are logged by
// middleware.HTTPLogging, which belongs in authMiddleware, right after the
// authentication (see initializeComponents).
func NewRouter(handler *Handler, authMiddleware func(http.Handler) http.Handler, logger *slog.Logger) http.Handler {
	r := chi.NewRouter()

	// Apply middlewares in order
	r.Use(middleware.Turns(atOnce(), logger))
	r.Use(middleware.MaxBodySize(1 << 20))   // 1MB limit, before anything reads the body
	r.Use(middleware.RequestLogging(logger)) // Method, path and size only
	r.Use(authMiddleware)                    // Auth after logging

	// Wire handler methods to routes
	r.Get("/dnszone", handler.HandleListZones)
	r.With(requireAdmin).Post("/dnszone", handler.HandleCreateZone)
	r.With(requireAdmin).Post("/dnszone/checkavailability", handler.HandleCheckAvailability)
	r.With(requireAdmin).Post("/dnszone/{zoneID}/import", handler.HandleImportRecords)
	r.With(requireAdmin).Get("/dnszone/{zoneID}/export", handler.HandleExportRecords)
	r.With(requireAdmin).Post("/dnszone/{zoneID}/dnssec", handler.HandleEnableDNSSEC)
	r.With(requireAdmin).Delete("/dnszone/{zoneID}/dnssec", handler.HandleDisableDNSSEC)
	r.With(requireAdmin).Post("/dnszone/{zoneID}/certificate/issue", handler.HandleIssueCertificate)
	r.With(requireAdmin).Get("/dnszone/{zoneID}/statistics", handler.HandleGetStatistics)
	r.With(requireAdmin).Post("/dnszone/records/scan", handler.HandleTriggerScan)
	r.With(requireAdmin).Post("/dnszone/{zoneID}", handler.HandleUpdateZone)
	r.Get("/dnszone/{zoneID}", handler.HandleGetZone)
	r.With(requireAdmin).Delete("/dnszone/{zoneID}", handler.HandleDeleteZone)
	r.With(requireAdmin).Get("/dnszone/{zoneID}/records/scan", handler.HandleGetScanResult)
	r.Get("/dnszone/{zoneID}/records", handler.HandleListRecords)
	// bunny.net adds records with PUT; POST is kept for clients of older
	// proxy versions.
	r.Put("/dnszone/{zoneID}/records", handler.HandleAddRecord)
	r.Post("/dnszone/{zoneID}/records", handler.HandleAddRecord)
	r.Post("/dnszone/{zoneID}/records/{recordID}", handler.HandleUpdateRecord)
	r.Delete("/dnszone/{zoneID}/records/{recordID}", handler.HandleDeleteRecord)

	return r
}
