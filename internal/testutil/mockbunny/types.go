// Package mockbunny provides types and utilities for a mock bunny.net server
// used in testing the bunny-api-proxy.
package mockbunny

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// MockBunnyTime wraps time.Time to serialize in bunny.net's format
// (with sub-second precision and Z suffix, matching real API behavior).
//
//nolint:revive // MockBunnyTime is descriptive and distinguishes from time.Time
type MockBunnyTime struct {
	time.Time
}

// MarshalJSON implements json.Marshaler for MockBunnyTime.
// It returns timestamps in "2006-01-02T15:04:05.0000000Z" format (with sub-second precision and Z suffix),
// matching bunny.net's actual API creation endpoint.
func (t MockBunnyTime) MarshalJSON() ([]byte, error) {
	if t.IsZero() {
		return []byte("null"), nil
	}
	// Format with sub-second precision and Z suffix to match real bunny.net API creation endpoint
	formatted := `"` + t.UTC().Format("2006-01-02T15:04:05.0000000") + `Z"`
	return []byte(formatted), nil
}

// MockBunnyTimeShort wraps time.Time to serialize in bunny.net's short format
// (without sub-second precision, no Z suffix, matching list/get endpoints).
//
//nolint:revive // MockBunnyTimeShort is descriptive and distinguishes from MockBunnyTime
type MockBunnyTimeShort struct {
	time.Time
}

// MarshalJSON implements json.Marshaler for MockBunnyTimeShort.
// It returns timestamps in "2006-01-02T15:04:05" format (without sub-second precision or Z suffix),
// matching bunny.net's actual API behavior on GET/list endpoints.
func (t MockBunnyTimeShort) MarshalJSON() ([]byte, error) {
	if t.IsZero() {
		return []byte("null"), nil
	}
	// Format without sub-second precision or Z suffix to match real bunny.net API GET/list endpoints
	formatted := `"` + t.UTC().Format("2006-01-02T15:04:05") + `"`
	return []byte(formatted), nil
}

// UnmarshalJSON implements json.Unmarshaler for MockBunnyTimeShort.
// It handles both RFC3339 format (with timezone) and bunny.net's format without timezone.
func (t *MockBunnyTimeShort) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "null" || s == "" {
		return nil
	}

	// Try RFC3339 first (with timezone like "2006-01-02T15:04:05Z")
	if parsed, err := time.Parse(time.RFC3339, s); err == nil {
		t.Time = parsed
		return nil
	}

	// No timezone suffix - treat as UTC by appending "Z"
	if parsed, err := time.Parse(time.RFC3339, s+"Z"); err == nil {
		t.Time = parsed
		return nil
	}

	return fmt.Errorf("invalid timestamp format: %s", s)
}

// UnmarshalJSON implements json.Unmarshaler for MockBunnyTime.
// It handles both RFC3339 format (with timezone) and bunny.net's
// format without timezone (treated as UTC).
func (t *MockBunnyTime) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "null" || s == "" {
		return nil
	}

	// Try RFC3339 first (with timezone like "2006-01-02T15:04:05Z")
	if parsed, err := time.Parse(time.RFC3339, s); err == nil {
		t.Time = parsed
		return nil
	}

	// No timezone suffix - treat as UTC by appending "Z"
	if parsed, err := time.Parse(time.RFC3339, s+"Z"); err == nil {
		t.Time = parsed
		return nil
	}

	return fmt.Errorf("invalid timestamp format: %s", s)
}

// Record represents a DNS record within a zone.
//
// Two known differences from the real API are left as they are:
//   - GeolocationLatitude and GeolocationLongitude are 0 here and 0.0 there,
//     which is the same number in JSON.
//   - IPGeoLocationInfo is always null here. bunny.net looks up a public
//     address in its own database some time after the record was added (the
//     answer to the add still has null), for example
//     {"CountryCode":"SE","Country":"Sweden","ASN":0,"OrganizationName":null,"City":null}.
type Record struct {
	ID                    int64            `json:"Id"`
	Type                  int              `json:"Type"` // 0 = A, 1 = AAAA, 2 = CNAME, 3 = TXT, 4 = MX, 5 = Redirect, 6 = Flatten, 7 = PullZone, 8 = SRV, 9 = CAA, 10 = PTR, 11 = Script, 12 = NS, 13 = SVCB, 14 = HTTPS, 15 = TLSA
	TTL                   int32            `json:"Ttl"`
	Value                 string           `json:"Value"`
	Name                  string           `json:"Name"`
	Weight                int32            `json:"Weight"`
	Priority              int32            `json:"Priority"`
	Port                  int32            `json:"Port"`
	Flags                 int              `json:"Flags"`
	Tag                   string           `json:"Tag"`
	Accelerated           bool             `json:"Accelerated"`
	AcceleratedPullZoneID int64            `json:"AcceleratedPullZoneId"`
	LinkName              string           `json:"LinkName"`
	IPGeoLocationInfo     any              `json:"IPGeoLocationInfo"`
	GeolocationInfo       *GeolocationInfo `json:"GeolocationInfo"` // see setGeolocationInfo
	MonitorStatus         int              `json:"MonitorStatus"`   // 0 = Unknown, 1 = Online, 2 = Offline
	MonitorType           int              `json:"MonitorType"`     // 0 = None, 1 = Ping, 2 = Http, 3 = Monitor
	GeolocationLatitude   float64          `json:"GeolocationLatitude"`
	GeolocationLongitude  float64          `json:"GeolocationLongitude"`
	EnviromentalVariables []RecordVariable `json:"EnviromentalVariables"`
	LatencyZone           *string          `json:"LatencyZone"`
	SmartRoutingType      int              `json:"SmartRoutingType"` // 0 = None, 1 = Latency, 2 = Geolocation
	Disabled              bool             `json:"Disabled"`
	Comment               *string          `json:"Comment"`
	AutoSslIssuance       bool             `json:"AutoSslIssuance"`
	AccelerationStatus    int              `json:"AccelerationStatus"`
}

// RecordVariable is a setting for the edge script of a Script record.
type RecordVariable struct {
	Name  *string `json:"Name"`
	Value *string `json:"Value"`
}

// Zone represents a DNS zone.
type Zone struct {
	ID                       int64         `json:"Id"`
	Domain                   string        `json:"Domain"`
	Records                  []Record      `json:"Records"`
	DateModified             MockBunnyTime `json:"DateModified"`
	DateCreated              MockBunnyTime `json:"DateCreated"`
	NameserversDetected      bool          `json:"NameserversDetected"`
	CustomNameserversEnabled bool          `json:"CustomNameserversEnabled"`
	Nameserver1              string        `json:"Nameserver1"`
	Nameserver2              string        `json:"Nameserver2"`
	SoaEmail                 string        `json:"SoaEmail"`
	NameserversNextCheck     MockBunnyTime `json:"NameserversNextCheck"`
	LoggingEnabled           bool          `json:"LoggingEnabled"`
	LoggingIPAnonymization   bool          `json:"LoggingIPAnonymizationEnabled"`
	LogAnonymizationType     int           `json:"LogAnonymizationType"` // 0 = OneDigit, 1 = Drop
	DnsSecEnabled            bool          `json:"DnsSecEnabled"`
	CertificateKeyType       int           `json:"CertificateKeyType"` // 0 = Ecdsa, 1 = Rsa

	// Not part of the API's zone; see SetDelegated and SetStatistics.
	// delegated is not NameserversDetected: bunny.net sends that as true for
	// a new zone too, and still refuses the certificate.
	delegated  bool
	statistics ZoneStatistics
}

// ZoneStatistics is the answer of GET /dnszone/{id}/statistics. The keys of
// QueriesByTypeChart are DNS's own type numbers ("1" = A, "16" = TXT), not
// bunny.net's record types; the keys of the other charts are times
// ("2026-02-08T00:00:00Z").
type ZoneStatistics struct {
	TotalQueriesServed       int64            `json:"TotalQueriesServed"`
	QueriesServedChart       map[string]int64 `json:"QueriesServedChart"`
	NormalQueriesServedChart map[string]int64 `json:"NormalQueriesServedChart"`
	SmartQueriesServedChart  map[string]int64 `json:"SmartQueriesServedChart"`
	QueriesByTypeChart       map[string]int64 `json:"QueriesByTypeChart"`
}

// GeolocationInfo is the place of a record with geolocation routing
// (DnsRecordGeoLocationInfo in bunny.net's spec).
type GeolocationInfo struct {
	Country   string  `json:"Country"`
	City      string  `json:"City"`
	Latitude  float64 `json:"Latitude"`
	Longitude float64 `json:"Longitude"`
}

// setGeolocationInfo fills GeolocationInfo as the real API does (measured in CI
// runs 51879940128 and 51881562339): a record with geolocation routing has it,
// one with latency routing or without smart routing has null. The coordinates
// are those of the record. The country and the city are always the same example,
// the real answer for 52.5, 13.25: the mock does not look up the place.
// Assumed, not measured: null for a record that has coordinates but another
// SmartRoutingType, and new values after an update of the coordinates or of the
// SmartRoutingType.
func (r *Record) setGeolocationInfo() {
	r.GeolocationInfo = nil
	if r.SmartRoutingType == 2 {
		r.GeolocationInfo = &GeolocationInfo{Country: "DE", City: "Grunewald", Latitude: r.GeolocationLatitude, Longitude: r.GeolocationLongitude}
	}
}

// insertRecords adds records and keeps the zone in order.
func (z *Zone) insertRecords(records ...Record) {
	z.Records = append(z.Records, records...)
	z.sortRecords()
}

// cnameConflict reports whether the real API refuses a new record, because a
// CNAME and a record of another type cannot have the same name. Measured in CI
// run 51936440710: a CNAME next to A, AAAA, TXT, MX, SRV, CAA and NS, and A,
// TXT and NS next to a CNAME; also that a CNAME for the zone itself is accepted
// next to an MX record.
//
// Assumed, not measured: the other types are the same, and so is a record that
// is disabled; for the zone itself nothing is refused; a second CNAME with the
// same name is accepted. An import does not check this.
func (z *Zone) cnameConflict(recordType int, name string) bool {
	const cname = 2
	return name != "" && slices.ContainsFunc(z.Records, func(r Record) bool {
		return r.Name == name && (r.Type == cname) != (recordType == cname)
	})
}

// sortRecords puts the records in the order in which the real API lists them:
// by type number (measured for every type the API probe can add), by name
// within a type, and equal names in the order of creation. The order of names
// was measured with 18 TXT records in a zone that begins with a digit (CI run
// 51928068420). It fits a comparison of the full names with the zone, in
// capitals, byte by byte: "full-dot" is before "full", and "_" after all
// letters. That this is the rule is a conclusion from this list.
func (z *Zone) sortRecords() {
	fullName := func(r Record) string {
		return strings.ToUpper(strings.TrimPrefix(r.Name+"."+z.Domain, "."))
	}
	slices.SortFunc(z.Records, func(a, b Record) int {
		return cmp.Or(cmp.Compare(a.Type, b.Type), cmp.Compare(fullName(a), fullName(b)), cmp.Compare(a.ID, b.ID))
	})
}

// recordName returns the name under which the real API stores a new record,
// relative to the zone, or false if it refuses the name. Measured in CI run
// 51922731871: "@" and the name of the zone become an empty name; upper case
// becomes lower case; spaces are removed, also inside; a dot at the end and
// the name of the zone at the end are removed; a name with an empty part is
// refused ("a..b"); punycode, letters such as u umlaut, and "*" in the middle
// stay as they are. Assumed: a dot at the start is refused too.
func recordName(name, domain string) (stored string, ok bool) {
	name = strings.ToLower(strings.ReplaceAll(name, " ", ""))
	if strings.HasPrefix(name, ".") || strings.Contains(name, "..") {
		return "", false
	}
	name = strings.TrimSuffix(name, ".")
	if name == "@" || name == strings.ToLower(domain) {
		return "", true
	}
	return strings.TrimSuffix(name, "."+strings.ToLower(domain)), true
}

// ZoneShortTime returns a copy of the zone with timestamps formatted using MockBunnyTimeShort
// (no sub-second precision, no Z suffix). Used for GET/list endpoint responses to match
// the real bunny.net API behavior.
func (z *Zone) ZoneShortTime() *ZoneShortTime {
	return &ZoneShortTime{
		ID:                       z.ID,
		Domain:                   z.Domain,
		Records:                  z.Records,
		DateModified:             MockBunnyTimeShort{Time: z.DateModified.Time},
		DateCreated:              MockBunnyTimeShort{Time: z.DateCreated.Time},
		NameserversDetected:      z.NameserversDetected,
		CustomNameserversEnabled: z.CustomNameserversEnabled,
		Nameserver1:              z.Nameserver1,
		Nameserver2:              z.Nameserver2,
		SoaEmail:                 z.SoaEmail,
		NameserversNextCheck:     MockBunnyTimeShort{Time: z.NameserversNextCheck.Time},
		LoggingEnabled:           z.LoggingEnabled,
		LoggingIPAnonymization:   z.LoggingIPAnonymization,
		LogAnonymizationType:     z.LogAnonymizationType,
		DnsSecEnabled:            z.DnsSecEnabled,
		CertificateKeyType:       z.CertificateKeyType,
	}
}

// ZoneShortTime is a variant of Zone that uses MockBunnyTimeShort for timestamps.
// Used for GET/list endpoint responses to match the real bunny.net API behavior.
type ZoneShortTime struct {
	ID                       int64              `json:"Id"`
	Domain                   string             `json:"Domain"`
	Records                  []Record           `json:"Records"`
	DateModified             MockBunnyTimeShort `json:"DateModified"`
	DateCreated              MockBunnyTimeShort `json:"DateCreated"`
	NameserversDetected      bool               `json:"NameserversDetected"`
	CustomNameserversEnabled bool               `json:"CustomNameserversEnabled"`
	Nameserver1              string             `json:"Nameserver1"`
	Nameserver2              string             `json:"Nameserver2"`
	SoaEmail                 string             `json:"SoaEmail"`
	NameserversNextCheck     MockBunnyTimeShort `json:"NameserversNextCheck"`
	LoggingEnabled           bool               `json:"LoggingEnabled"`
	LoggingIPAnonymization   bool               `json:"LoggingIPAnonymizationEnabled"`
	LogAnonymizationType     int                `json:"LogAnonymizationType"` // 0 = OneDigit, 1 = Drop
	DnsSecEnabled            bool               `json:"DnsSecEnabled"`
	CertificateKeyType       int                `json:"CertificateKeyType"` // 0 = Ecdsa, 1 = Rsa
}

// FailureInjection holds state for simulating failure modes.
type FailureInjection struct {
	// Error injection
	nextErrorStatus    int
	nextErrorMessage   string
	nextErrorCount     int
	nextErrorRemaining int

	// Latency injection
	latencyDuration  time.Duration
	latencyCount     int
	latencyRemaining int

	// Rate limiting
	// rateLimitAfter = -1 means disabled (default)
	// rateLimitAfter >= 0 means active
	rateLimitAfter   int // return 429 after this many successful requests (-1 = disabled)
	rateLimitCounter int // current count of successful requests

	// Malformed response
	malformedCount     int
	malformedRemaining int
}

// State holds the internal mock server state.
type State struct {
	mu               sync.RWMutex
	zones            map[int64]*Zone
	nextZoneID       int64
	nextRecordID     int64
	scans            map[int64]*scanJob    // the latest scan of each zone
	failureInjection FailureInjection      // holds failure injection state
	scopedKeys       map[string]*ScopedKey // by key; nil = revoked
	scopedKeyLimit   int                   // most keys POST /apikey/scoped makes; 0 = no limit
}

// NewState creates a new State instance for the mock server.
func NewState() *State {
	s := &State{
		zones:        make(map[int64]*Zone),
		nextZoneID:   1,
		nextRecordID: 1,
		scans:        make(map[int64]*scanJob),
		scopedKeys:   make(map[string]*ScopedKey),
		failureInjection: FailureInjection{
			rateLimitAfter: -1, // disabled by default
		},
	}
	_ = &s.mu // Mutex will be used by state management methods
	return s
}

// ListZonesResponse is a paginated response for the List Zones endpoint.
type ListZonesResponse struct {
	Items        []ZoneShortTime `json:"Items"`
	CurrentPage  int             `json:"CurrentPage"`
	TotalItems   int             `json:"TotalItems"`
	HasMoreItems bool            `json:"HasMoreItems"`
}

// ErrorResponse represents an error response from the API.
type ErrorResponse struct {
	ErrorKey string `json:"ErrorKey"`
	Field    string `json:"Field"`
	Message  string `json:"Message"`
}
