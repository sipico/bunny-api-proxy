// Package bunny provides types and error handling for the bunny.net API client.
package bunny

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"strings"
	"time"
)

// BunnyTime handles bunny.net timestamps which may omit timezone suffix.
// When no timezone is present, treats the time as UTC.
//
//nolint:revive // BunnyTime is descriptive and distinguishes from time.Time
type BunnyTime struct {
	time.Time
}

// UnmarshalJSON implements json.Unmarshaler for BunnyTime.
// It handles both RFC3339 format (with timezone) and bunny.net's
// format without timezone (treated as UTC).
func (bt *BunnyTime) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "null" || s == "" {
		return nil
	}

	// Try RFC3339 first (with timezone like "2006-01-02T15:04:05Z")
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		bt.Time = t
		return nil
	}

	// No timezone suffix - treat as UTC by appending "Z"
	if t, err := time.Parse(time.RFC3339, s+"Z"); err == nil {
		bt.Time = t
		return nil
	}

	return fmt.Errorf("invalid timestamp format: %s", s)
}

// Record is a DNS record in a zone (DnsRecordModel in bunny.net's spec). The
// pointers are the fields that can be null.
//
// Keep the fields in the order of bunny.net's answers. acme.sh (dns_bunny_rm)
// finds its record with a text pattern that needs Id, Type, Value and Name in
// this order; otherwise it silently leaves the record in the zone.
type Record struct {
	ID                    int64              `json:"Id"`
	Type                  int                `json:"Type"` // 0 = A, 1 = AAAA, 2 = CNAME, 3 = TXT, 4 = MX, 5 = Redirect, 6 = Flatten, 7 = PullZone, 8 = SRV, 9 = CAA, 10 = PTR, 11 = Script, 12 = NS, 13 = SVCB, 14 = HTTPS, 15 = TLSA
	TTL                   int32              `json:"Ttl"`
	Value                 *string            `json:"Value"`
	Name                  *string            `json:"Name"`
	Weight                int32              `json:"Weight"`
	Priority              int32              `json:"Priority"`
	Port                  int32              `json:"Port"`
	Flags                 int                `json:"Flags"`
	Tag                   *string            `json:"Tag"`
	Accelerated           bool               `json:"Accelerated"`
	AcceleratedPullZoneID int64              `json:"AcceleratedPullZoneId"`
	LinkName              *string            `json:"LinkName"`
	IPGeoLocationInfo     *IPGeoLocation     `json:"IPGeoLocationInfo"`
	GeolocationInfo       *RecordGeolocation `json:"GeolocationInfo"`
	MonitorStatus         int                `json:"MonitorStatus"` // 0 = Unknown, 1 = Online, 2 = Offline
	MonitorType           int                `json:"MonitorType"`   // 0 = None, 1 = Ping, 2 = Http, 3 = Monitor
	GeolocationLatitude   float64            `json:"GeolocationLatitude"`
	GeolocationLongitude  float64            `json:"GeolocationLongitude"`
	EnviromentalVariables []RecordVariable   `json:"EnviromentalVariables"` // bunny.net's spelling
	LatencyZone           *string            `json:"LatencyZone"`
	SmartRoutingType      int                `json:"SmartRoutingType"` // 0 = None, 1 = Latency, 2 = Geolocation
	Disabled              bool               `json:"Disabled"`
	Comment               *string            `json:"Comment"`
	AutoSslIssuance       bool               `json:"AutoSslIssuance"`
	AccelerationStatus    int                `json:"AccelerationStatus"` // 0 = None, 1 = Pending, 2 = Processing, 3 = Completed, 4 = Failed
}

// UnmarshalJSONFrom implements jsonv2.UnmarshalerFrom for Record. A record
// without a type gets -1, which is no type: with Go's 0 it would be an A record,
// and a token for A records could see it.
//
// An UnmarshalJSON would get the text of the record, and read it a second and
// third time. This way, a record in a zone is read once, by the rules of the zone.
func (r *Record) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	type plain Record // without this method
	*r = Record{Type: -1}
	return jsonv2.UnmarshalDecode(dec, (*plain)(r))
}

// RecordVariable is a setting for the edge script of a Script record
// (DnsRecordEnviromentalVariableModel in bunny.net's spec).
type RecordVariable struct {
	Name  *string `json:"Name"`
	Value *string `json:"Value"`
}

// IPGeoLocation is what bunny.net knows about the address in a record
// (GeoDnsLocationModel in its spec).
type IPGeoLocation struct {
	CountryCode      *string `json:"CountryCode"`
	Country          *string `json:"Country"`
	ASN              int64   `json:"ASN"`
	OrganizationName *string `json:"OrganizationName"`
	City             *string `json:"City"`
}

// RecordGeolocation is the place for which a record is the answer
// (DnsRecordGeoLocationInfo in bunny.net's spec).
type RecordGeolocation struct {
	Country   *string `json:"Country"`
	City      *string `json:"City"`
	Latitude  float64 `json:"Latitude"`
	Longitude float64 `json:"Longitude"`
}

// AddRecordRequest is the body for adding or updating a record
// (AddDnsRecordModel and UpdateDnsRecordModel in bunny.net's spec). A field
// that is nil is not sent, so bunny.net can tell it from 0 or "".
type AddRecordRequest struct {
	Type                  *int              `json:"Type,omitempty"` // as in Record
	TTL                   *int32            `json:"Ttl,omitempty"`
	Value                 *string           `json:"Value,omitempty"`
	Name                  *string           `json:"Name,omitempty"`
	Weight                *int32            `json:"Weight,omitempty"`
	Priority              *int32            `json:"Priority,omitempty"`
	Flags                 *int              `json:"Flags,omitempty"`
	Tag                   *string           `json:"Tag,omitempty"`
	Port                  *int32            `json:"Port,omitempty"`
	PullZoneID            *int64            `json:"PullZoneId,omitempty"`
	ScriptID              *int64            `json:"ScriptId,omitempty"`
	Accelerated           *bool             `json:"Accelerated,omitempty"`
	MonitorType           *int              `json:"MonitorType,omitempty"`
	GeolocationLatitude   *float64          `json:"GeolocationLatitude,omitempty"`
	GeolocationLongitude  *float64          `json:"GeolocationLongitude,omitempty"`
	LatencyZone           *string           `json:"LatencyZone,omitempty"`
	SmartRoutingType      *int              `json:"SmartRoutingType,omitempty"`
	Disabled              *bool             `json:"Disabled,omitempty"`
	EnviromentalVariables *[]RecordVariable `json:"EnviromentalVariables,omitempty"` // a pointer, so that [] is sent
	Comment               *string           `json:"Comment,omitempty"`
	AutoSslIssuance       *bool             `json:"AutoSslIssuance,omitempty"`
}

// ParseRecordRequest reads the body of a request to add or update a record.
// The permission check and the handler both use it, so that the fields that
// were checked are the fields that are sent to bunny.net. Names match in any
// capitals, the last of two equal names counts, null counts as left out, and
// fields that are not in the spec are ignored.
func ParseRecordRequest(body []byte) (*AddRecordRequest, error) {
	var req AddRecordRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	return &req, nil
}

// Zone represents a DNS zone.
type Zone struct {
	ID                       int64     `json:"Id"`
	Domain                   string    `json:"Domain"`
	Records                  []Record  `json:"Records"`
	DateModified             BunnyTime `json:"DateModified"`
	DateCreated              BunnyTime `json:"DateCreated"`
	NameserversDetected      bool      `json:"NameserversDetected"`
	CustomNameserversEnabled bool      `json:"CustomNameserversEnabled"`
	Nameserver1              string    `json:"Nameserver1"`
	Nameserver2              string    `json:"Nameserver2"`
	SoaEmail                 string    `json:"SoaEmail"`
	NameserversNextCheck     BunnyTime `json:"NameserversNextCheck"`
	LoggingEnabled           bool      `json:"LoggingEnabled"`
	LoggingIPAnonymization   bool      `json:"LoggingIPAnonymizationEnabled"`
	LogAnonymizationType     int       `json:"LogAnonymizationType"` // 0 = OneDigit, 1 = Drop
	DnsSecEnabled            bool      `json:"DnsSecEnabled"`
	CertificateKeyType       int       `json:"CertificateKeyType"` // 0 = Ecdsa, 1 = Rsa
}

// zoneKeeping reads a Zone, but keeps only some of its records.
type zoneKeeping struct {
	*Zone
	Records recordsKeeping `json:"Records"` // instead of the one in Zone
}

// recordsKeeping is a list that gets the records for which keep returns true.
type recordsKeeping struct {
	list *[]Record
	keep func(*Record) bool
}

// UnmarshalJSONFrom implements jsonv2.UnmarshalerFrom. It reads each record as in
// a Zone, and decides at once if the list gets it.
func (r *recordsKeeping) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dec.PeekKind() != '[' { // null, or an error
		return jsonv2.UnmarshalDecode(dec, r.list)
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	*r.list = []Record{} // the last one counts if there are two lists
	var record Record    // Record.UnmarshalJSONFrom clears it for the next one
	for dec.PeekKind() != ']' {
		if err := jsonv2.UnmarshalDecode(dec, &record); err != nil {
			return err
		}
		if r.keep(&record) {
			*r.list = append(*r.list, record)
		}
	}
	_, err := dec.ReadToken()
	return err
}

// ListZonesResponse is a paginated response for the List Zones endpoint.
type ListZonesResponse struct {
	CurrentPage  int    `json:"CurrentPage"`
	TotalItems   int    `json:"TotalItems"`
	HasMoreItems bool   `json:"HasMoreItems"`
	Items        []Zone `json:"Items"`
}

// ListRecordsResponse is bunny.net's PaginationListModelOfDnsRecordModel,
// returned by GET /dnszone/{zoneId}/records.
type ListRecordsResponse struct {
	CurrentPage  int      `json:"CurrentPage"`
	TotalItems   int      `json:"TotalItems"`
	HasMoreItems bool     `json:"HasMoreItems"`
	Items        []Record `json:"Items"`
}

// ListRecordsOptions contains the optional query parameters of
// GET /dnszone/{zoneId}/records. Type nil means all record types.
type ListRecordsOptions struct {
	Page    int
	PerPage int
	Type    *int
	Search  string
}

// ListZonesOptions contains optional parameters for ListZones.
type ListZonesOptions struct {
	Page    int
	PerPage int
	Search  string
}

// CreateZoneRequest represents the request body for creating a new DNS zone.
type CreateZoneRequest struct {
	Domain string `json:"Domain"`
}

// UpdateZoneRequest represents the request body for updating a DNS zone.
type UpdateZoneRequest struct {
	CustomNameserversEnabled      *bool   `json:"CustomNameserversEnabled,omitempty"`
	Nameserver1                   *string `json:"Nameserver1,omitempty"`
	Nameserver2                   *string `json:"Nameserver2,omitempty"`
	SoaEmail                      *string `json:"SoaEmail,omitempty"`
	LoggingEnabled                *bool   `json:"LoggingEnabled,omitempty"`
	LogAnonymizationType          *int    `json:"LogAnonymizationType,omitempty"`
	CertificateKeyType            *int    `json:"CertificateKeyType,omitempty"`
	LoggingIPAnonymizationEnabled *bool   `json:"LoggingIPAnonymizationEnabled,omitempty"`
}

// CheckAvailabilityRequest represents the request body for checking zone availability.
type CheckAvailabilityRequest struct {
	Name string `json:"Name"`
}

// ExportRecordsResponse is an exported zone file. ContentDisposition is
// bunny.net's header with the file name, unchecked.
type ExportRecordsResponse struct {
	ZoneFile           []byte
	ContentDisposition string
}

// CheckAvailabilityResponse represents the response from the check availability endpoint.
type CheckAvailabilityResponse struct {
	Available bool `json:"Available"`
}

// ImportRecordsResponse represents the response from the import DNS records endpoint
// (DnsZoneImportResultModel in bunny.net's spec; the real API answers the same names).
type ImportRecordsResponse struct {
	RecordsSuccessful int `json:"RecordsSuccessful"`
	RecordsFailed     int `json:"RecordsFailed"`
	RecordsSkipped    int `json:"RecordsSkipped"`
}

// DNSSECResponse is the answer to switching DNSSEC on or off
// (DnsSecDsRecordModel in bunny.net's spec). After switching it off, the text
// fields are null.
type DNSSECResponse struct {
	Enabled      bool    `json:"Enabled"`
	DsRecord     *string `json:"DsRecord"`
	Digest       *string `json:"Digest"`
	DigestType   *string `json:"DigestType"`
	Algorithm    int     `json:"Algorithm"`
	PublicKey    *string `json:"PublicKey"`
	KeyTag       int     `json:"KeyTag"`
	Flags        int     `json:"Flags"`
	DsConfigured bool    `json:"DsConfigured"`
}

// ZoneStatisticsResponse represents DNS query statistics for a zone.
type ZoneStatisticsResponse struct {
	TotalQueriesServed       int64            `json:"TotalQueriesServed"`
	QueriesServedChart       map[string]int64 `json:"QueriesServedChart"`
	NormalQueriesServedChart map[string]int64 `json:"NormalQueriesServedChart"`
	SmartQueriesServedChart  map[string]int64 `json:"SmartQueriesServedChart"`
	QueriesByTypeChart       map[string]int64 `json:"QueriesByTypeChart"`
}

// DNSScanRequest is the body for starting a DNS record scan
// (TriggerDnsZoneRecordScanRequest in bunny.net's spec). bunny.net takes one
// of the two fields, not both.
type DNSScanRequest struct {
	ZoneID *int64  `json:"ZoneId,omitempty"`
	Domain *string `json:"Domain,omitempty"`
}

// DNSScanTriggerResponse is the answer to starting a DNS record scan
// (DnsZoneRecordScanTriggerResponse in bunny.net's spec).
// Status values: 0=Pending, 1=InProgress, 2=Completed, 3=Failed.
type DNSScanTriggerResponse struct {
	JobID  string `json:"JobId"`
	Status int    `json:"Status"`
}

// DNSScanResult is the latest DNS record scan of a zone
// (DnsZoneRecordScanJobResponse in bunny.net's spec). Records is null until
// the scan is finished; Error is for a failed scan. The times stay text, so
// that clients get them exactly as bunny.net wrote them.
type DNSScanResult struct {
	JobID       string          `json:"JobId"`
	ZoneID      *int64          `json:"ZoneId"`
	Domain      *string         `json:"Domain"`
	AccountID   *string         `json:"AccountId"`
	Status      int             `json:"Status"` // as in DNSScanTriggerResponse
	CreatedAt   string          `json:"CreatedAt"`
	CompletedAt *string         `json:"CompletedAt"`
	Records     []DNSScanRecord `json:"Records"`
	Error       *string         `json:"Error"`
}

// DNSScanRecord is a record found by a DNS record scan
// (DnsZoneDiscoveredRecordModel in bunny.net's spec).
type DNSScanRecord struct {
	Name      *string `json:"Name"`
	Type      *int    `json:"Type"`
	TTL       *int32  `json:"Ttl"`
	Value     *string `json:"Value"`
	Priority  *int32  `json:"Priority"`
	Weight    *int32  `json:"Weight"`
	Port      *int32  `json:"Port"`
	IsProxied bool    `json:"IsProxied"`
}
