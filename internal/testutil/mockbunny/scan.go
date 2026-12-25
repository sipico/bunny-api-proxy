package mockbunny

import (
	"time"

	"github.com/google/uuid"
)

// Statuses of a scan job. The spec also has 3, Failed; the mock never fails.
const (
	scanPending = iota
	scanInProgress
	scanCompleted
)

// scanJob is the answer to GET /dnszone/{id}/records/scan
// (DnsZoneRecordScanJobResponse in bunny.net's spec). Domain is null, also
// when the scan was started with the domain of a zone (measured).
type scanJob struct {
	JobID       string             `json:"JobId"`
	ZoneID      int64              `json:"ZoneId"`
	Domain      *string            `json:"Domain"`
	AccountID   *string            `json:"AccountId"`
	Status      int                `json:"Status"`
	CreatedAt   string             `json:"CreatedAt"`
	CompletedAt *string            `json:"CompletedAt"`
	Records     []discoveredRecord `json:"Records"` // null until the scan is finished
	Error       *string            `json:"Error"`
}

// discoveredRecord is a record found by a scan (DnsZoneDiscoveredRecordModel
// in bunny.net's spec).
type discoveredRecord struct {
	Name      string `json:"Name"` // "@" is the zone itself
	Type      int    `json:"Type"`
	TTL       int32  `json:"Ttl"`
	Value     string `json:"Value"`
	Priority  *int32 `json:"Priority"`
	Weight    *int32 `json:"Weight"`
	Port      *int32 `json:"Port"`
	IsProxied bool   `json:"IsProxied"`
}

// StartScan starts a scan of a zone, like POST /dnszone/records/scan. Without
// one the zone has no scan result. This method is thread-safe.
func (s *Server) StartScan(zoneID int64) {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	s.state.startScan(zoneID)
}

// startScan makes a new scan job, which replaces the zone's earlier one. A
// scan of a domain that is not in the account has zone 0 and is not kept: no
// endpoint shows it. The caller holds the lock.
func (st *State) startScan(zoneID int64) *scanJob {
	job := &scanJob{JobID: uuid.NewString(), ZoneID: zoneID, CreatedAt: scanTime()}
	if zoneID != 0 {
		st.scans[zoneID] = job
	}
	return job
}

// discoveredRecords returns what a scan of the zone finds. bunny.net asks the
// public DNS; the mock has none, so it finds the zone's own records. Measured
// is only a scan that finds nothing: which fields are null for which record
// type is an assumption.
func discoveredRecords(zone *Zone) []discoveredRecord {
	found := make([]discoveredRecord, 0, len(zone.Records))
	for _, rec := range zone.Records {
		d := discoveredRecord{Name: rec.Name, Type: rec.Type, TTL: rec.TTL, Value: rec.Value}
		if d.Name == "" {
			d.Name = "@"
		}
		switch rec.Type {
		case 5, 6, 7, 11: // Redirect, Flatten, PullZone, Script: not in the DNS
			continue
		case 4: // MX
			d.Priority = new(rec.Priority)
		case 8: // SRV
			d.Priority, d.Weight, d.Port = new(rec.Priority), new(rec.Weight), new(rec.Port)
		}
		found = append(found, d)
	}
	return found
}

// scanTime returns the current time as bunny.net writes it in a scan job,
// for example 2026-12-25T22:10:46.2927635+00:00.
func scanTime() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.9999999-07:00")
}

// dnsSecDSRecord is the answer to switching DNSSEC on or off
// (DnsSecDsRecordModel in bunny.net's spec).
type dnsSecDSRecord struct {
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
