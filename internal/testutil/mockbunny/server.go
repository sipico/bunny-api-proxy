package mockbunny

import (
	"log/slog"
	"net/http/httptest"
	"os"
	"time"

	"github.com/go-chi/chi/v5"
)

// Server represents a mock bunny.net server for testing.
// It wraps httptest.Server and maintains internal state for zones and records.
type Server struct {
	*httptest.Server
	state  *State
	router chi.Router
	logger *slog.Logger
	apiKey string // Expected API key for authentication
}

// New creates a new mock bunny.net server for testing.
// It initializes the server with placeholder routes that return 501 Not Implemented.
// The state is initialized with empty zones and auto-incrementing IDs.
// If DEBUG environment variable is set to "true", HTTP request/response logging is enabled.
// If BUNNY_API_KEY is set, API key authentication is required for DNS API endpoints.
// AddScopedKey registers further keys with limited access.
func New() *Server {
	state := NewState()

	r := chi.NewRouter()

	// Read expected API key from environment (optional)
	apiKey := os.Getenv("BUNNY_API_KEY")

	// Create logger if DEBUG=true
	var logger *slog.Logger
	if os.Getenv("DEBUG") == "true" {
		logger = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
			Level: slog.LevelDebug,
		}))
		if apiKey != "" {
			logger.Info("mockbunny initialized with API key authentication")
		}
	}

	ts := httptest.NewServer(r)

	server := &Server{
		Server: ts,
		state:  state,
		router: r,
		logger: logger,
		apiKey: apiKey,
	}

	// Apply logging middleware if logger present
	if logger != nil {
		r.Use(LoggingMiddleware(logger))
	}

	// Apply Vary: Accept-Encoding header middleware to GET responses
	r.Use(VaryAcceptEncodingMiddleware)

	// Apply failure injection middleware
	r.Use(FailureInjectionMiddleware(state))

	// Wire up DNS API handlers with authentication (if an API key is configured
	// or a scoped key is registered)
	r.Group(func(r chi.Router) {
		r.Use(server.authMiddleware)
		r.Get("/dnszone", server.handleListZones)
		r.Post("/dnszone", server.handleCreateZone)
		r.Post("/dnszone/checkavailability", server.handleCheckAvailability)
		r.Get("/dnszone/{id}", server.handleGetZone)
		r.Delete("/dnszone/{id}", server.handleDeleteZone)
		r.Post("/dnszone/{id}/import", server.handleImportRecords)
		r.Get("/dnszone/{id}/export", server.handleExportRecords)
		r.Post("/dnszone/{id}/dnssec", server.handleEnableDNSSEC)
		r.Delete("/dnszone/{id}/dnssec", server.handleDisableDNSSEC)
		r.Post("/dnszone/{id}/certificate/issue", server.handleIssueCertificate)
		r.Get("/dnszone/{id}/statistics", server.handleGetStatistics)
		r.Post("/dnszone/records/scan", server.handleTriggerScan)
		r.Get("/dnszone/{id}/records/scan", server.handleGetScanResult)
		r.Post("/dnszone/{id}", server.handleUpdateZone)
		r.Get("/dnszone/{zoneId}/records", server.handleListRecords)
		r.Get("/pullzone", server.handleListPullZones)
		r.Put("/dnszone/{zoneId}/records", server.handleAddRecord)
		r.Post("/dnszone/{zoneId}/records/{id}", server.handleUpdateRecord)
		r.Delete("/dnszone/{zoneId}/records/{id}", server.handleDeleteRecord)

		// Account key only: these routes are not in scopedPermissions.
		r.Get("/apikey/scoped/permissions", server.handleScopedKeyPermissions)
		r.Get("/apikey/scoped", server.handleListScopedKeys)
		r.Post("/apikey/scoped", server.handleCreateScopedKey)
		r.Delete("/apikey/scoped/{id}", server.handleDeleteScopedKey)
	})

	// Admin endpoints for test seeding (no authentication required)
	r.Route("/admin", func(r chi.Router) {
		r.Post("/zones", server.handleAdminCreateZone)
		r.Post("/zones/{zoneId}/records", server.handleAdminCreateRecord)
		r.Post("/zones/{zoneId}/delegated", server.handleAdminSetDelegated)
		r.Post("/zones/{zoneId}/failure", server.handleAdminSetZoneFailure)
		r.Delete("/reset", server.handleAdminReset)
		r.Get("/state", server.handleAdminState)
	})

	return server
}

// URL returns the base URL of the mock server.
func (s *Server) URL() string {
	return s.Server.URL
}

// AddZone adds a zone with sensible defaults and returns its ID.
// This method is thread-safe and commonly used for test setup.
func (s *Server) AddZone(domain string) int64 {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	id := s.state.nextZoneID
	s.state.nextZoneID++

	now := MockBunnyTime{Time: time.Now().UTC()}
	zone := &Zone{
		ID:                       id,
		Domain:                   domain,
		Records:                  []Record{},
		DateCreated:              now,
		DateModified:             now,
		NameserversDetected:      true,
		CustomNameserversEnabled: false,
		Nameserver1:              "kiki.bunny.net",
		Nameserver2:              "coco.bunny.net",
		NameserversNextCheck:     MockBunnyTime{Time: time.Now().Add(5 * time.Minute)},
		SoaEmail:                 "hostmaster@bunny.net",
		LoggingEnabled:           false,
		LoggingIPAnonymization:   true,
		LogAnonymizationType:     0, // 0 = OneDigit (default)
		DnsSecEnabled:            false,
		CertificateKeyType:       0, // 0 = Ecdsa (default)
	}

	s.state.zones[id] = zone
	return id
}

// AddZoneWithRecords adds a zone with the given pre-populated records.
// Returns the zone ID. The records get their IDs in the given order, also in
// the caller's slice, and a shared TTL (see useSharedTTL). Their names are not
// checked or changed, except "@". This method is thread-safe.
func (s *Server) AddZoneWithRecords(domain string, records []Record) int64 {
	id := s.AddZone(domain)

	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	zone := s.state.zones[id]
	for i := range records {
		records[i].ID = s.state.nextRecordID
		s.state.nextRecordID++
		// Set defaults for new fields added to match real API behavior
		if records[i].EnviromentalVariables == nil {
			records[i].EnviromentalVariables = []RecordVariable{}
		}
		// AutoSslIssuance always defaults to true in real API
		records[i].AutoSslIssuance = true
		records[i].setGeolocationInfo()
		if records[i].Name == "@" {
			records[i].Name = ""
		}
		records[i].useSharedTTL(records[:i])
	}
	zone.insertRecords(records...)
	zone.DateModified = MockBunnyTime{Time: time.Now().UTC()}

	return id
}

// SetDelegated says whether the zone's domain is delegated to bunny.net's
// nameservers. Only then a certificate can be issued. New zones are not
// delegated. It reports whether the zone exists. This method is thread-safe.
func (s *Server) SetDelegated(id int64, delegated bool) bool {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	zone, ok := s.state.zones[id]
	if ok {
		zone.delegated = delegated
	}
	return ok
}

// SetZoneFailure makes every request for this zone fail with the given status,
// for example 429 or 503, until it is called again with 0. Other zones still
// work, so it can be used while other clients are busy. It reports whether the
// zone exists. This method is thread-safe.
func (s *Server) SetZoneFailure(id int64, status int) bool {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	zone, ok := s.state.zones[id]
	if ok {
		zone.failStatus = status
	}
	return ok
}

// SetStatistics sets the statistics of a zone, which has no queries otherwise.
// It reports whether the zone exists. This method is thread-safe.
func (s *Server) SetStatistics(id int64, statistics ZoneStatistics) bool {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	zone, ok := s.state.zones[id]
	if ok {
		zone.statistics = statistics
	}
	return ok
}

// GetZone returns a copy of a zone by ID, or nil if not found.
// The returned copy is safe to modify without affecting internal state.
// This method is thread-safe.
func (s *Server) GetZone(id int64) *Zone {
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()

	zone, ok := s.state.zones[id]
	if !ok {
		return nil
	}

	// Return a copy to prevent test code from modifying state
	copy := *zone
	copy.Records = make([]Record, len(zone.Records))
	for i, r := range zone.Records {
		copy.Records[i] = r
	}
	return &copy
}

// GetState returns a snapshot of all zones for debugging.
// The returned map contains copies of zones, safe to inspect without affecting state.
// This method is thread-safe.
func (s *Server) GetState() map[int64]Zone {
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()

	result := make(map[int64]Zone)
	for id, zone := range s.state.zones {
		copy := *zone
		copy.Records = make([]Record, len(zone.Records))
		for i, r := range zone.Records {
			copy.Records[i] = r
		}
		result[id] = copy
	}
	return result
}

// Handler returns the HTTP handler for use with a standalone server.
// This allows running mockbunny outside of httptest.
func (s *Server) Handler() chi.Router {
	return s.router
}

// SetNextError schedules the next N requests to fail with the given status code and message.
// This method is thread-safe.
func (s *Server) SetNextError(statusCode int, message string, count int) {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	s.state.failureInjection.nextErrorStatus = statusCode
	s.state.failureInjection.nextErrorMessage = message
	s.state.failureInjection.nextErrorCount = count
	s.state.failureInjection.nextErrorRemaining = count
}

// SetLatency schedules the next N requests to have the given delay.
// This method is thread-safe.
func (s *Server) SetLatency(duration time.Duration, count int) {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	s.state.failureInjection.latencyDuration = duration
	s.state.failureInjection.latencyCount = count
	s.state.failureInjection.latencyRemaining = count
}

// SetRateLimit schedules rate limiting: after the given number of successful requests,
// all subsequent requests will return 429 Too Many Requests.
// Setting afterRequests to 0 means immediate rate limiting.
// This method is thread-safe.
func (s *Server) SetRateLimit(afterRequests int) {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	s.state.failureInjection.rateLimitAfter = afterRequests
	s.state.failureInjection.rateLimitCounter = 0
}

// SetMalformedResponse schedules the next N responses to return invalid JSON.
// This method is thread-safe.
func (s *Server) SetMalformedResponse(count int) {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()

	s.state.failureInjection.malformedCount = count
	s.state.failureInjection.malformedRemaining = count
}

// newRecord creates a Record with all default field values set consistently.
// This ensures records created via different API paths have identical structure.
// Caller must hold the state lock if accessing/modifying state concurrently.
func (s *Server) newRecord(req addRecordRequestInput) Record {
	return Record{
		ID:                    s.state.nextRecordID,
		Type:                  req.Type,
		Name:                  req.Name,
		Value:                 req.Value,
		TTL:                   req.TTL,
		Priority:              req.Priority,
		Weight:                req.Weight,
		Port:                  req.Port,
		Flags:                 req.Flags,
		Tag:                   req.Tag,
		LinkName:              "",
		IPGeoLocationInfo:     nil,
		GeolocationInfo:       nil,
		MonitorStatus:         0, // 0 = Unknown
		MonitorType:           0, // 0 = None
		EnviromentalVariables: []RecordVariable{},
		SmartRoutingType:      0, // 0 = None
		AutoSslIssuance:       true,
		AccelerationStatus:    0,
	}
}

// addRecordRequestInput has the fields of a new record that an import and the
// admin API can set.
type addRecordRequestInput struct {
	Type     int
	Name     string
	Value    string
	TTL      int32
	Priority int32
	Weight   int32
	Port     int32
	Flags    int
	Tag      string
}
