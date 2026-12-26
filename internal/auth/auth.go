// Package auth handles API key validation and permission checking.
package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"slices"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// HashToken computes the SHA256 hash of a token for storage lookup.
func HashToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

// Action represents an API operation.
type Action string

const (
	// ActionListZones lists all zones accessible to the key.
	ActionListZones Action = "list_zones"
	// ActionGetZone gets details for a specific zone.
	ActionGetZone Action = "get_zone"
	// ActionListRecords lists records in a zone.
	ActionListRecords Action = "list_records"
	// ActionAddRecord adds a record to a zone.
	ActionAddRecord Action = "add_record"
	// ActionUpdateRecord updates a record in a zone.
	ActionUpdateRecord Action = "update_record"
	// ActionDeleteRecord deletes a record from a zone.
	ActionDeleteRecord Action = "delete_record"
	// ActionCreateZone creates a new DNS zone (admin only).
	ActionCreateZone Action = "create_zone"
	// ActionUpdateZone updates zone-level settings (admin only).
	ActionUpdateZone Action = "update_zone"
	// ActionDeleteZone deletes a DNS zone (admin only).
	ActionDeleteZone Action = "delete_zone"
	// ActionCheckAvailability checks DNS zone availability (admin only).
	ActionCheckAvailability Action = "check_availability"
	// ActionImportRecords imports DNS records (admin only).
	ActionImportRecords Action = "import_records"
	// ActionExportRecords exports DNS records (admin only).
	ActionExportRecords Action = "export_records"
	// ActionEnableDNSSEC enables DNSSEC for a zone (admin only).
	ActionEnableDNSSEC Action = "enable_dnssec"
	// ActionDisableDNSSEC disables DNSSEC for a zone (admin only).
	ActionDisableDNSSEC Action = "disable_dnssec"
	// ActionIssueCertificate issues a wildcard SSL certificate (admin only).
	ActionIssueCertificate Action = "issue_certificate"
	// ActionGetStatistics retrieves DNS query statistics (admin only).
	ActionGetStatistics Action = "get_statistics"
	// ActionTriggerDNSScan triggers a DNS record scan (admin only).
	ActionTriggerDNSScan Action = "trigger_dns_scan"
	// ActionGetDNSScanResult retrieves DNS scan results (admin only).
	ActionGetDNSScanResult Action = "get_dns_scan_result"
)

// ValidActions is the set of actions that can be granted to scoped tokens.
// Admin-only actions are excluded: scoped tokens can never use them, so a
// permission listing one would silently do nothing (issue #392).
var ValidActions = map[string]bool{
	string(ActionListZones):    true,
	string(ActionGetZone):      true,
	string(ActionListRecords):  true,
	string(ActionAddRecord):    true,
	string(ActionUpdateRecord): true,
	string(ActionDeleteRecord): true,
}

// ValidRecordTypes is the set of DNS record type names that can be granted.
// They are exactly the names MapRecordTypeToString produces, which is what
// CheckPermission compares against (case-sensitive), and they follow the
// x-enumNames of DnsRecordTypes in bunny.net's OpenAPI spec.
var ValidRecordTypes = map[string]bool{
	"A":        true,
	"AAAA":     true,
	"CNAME":    true,
	"TXT":      true,
	"MX":       true,
	"Redirect": true,
	"Flatten":  true,
	"PullZone": true,
	"SRV":      true,
	"CAA":      true,
	"PTR":      true,
	"Script":   true,
	"NS":       true,
	"SVCB":     true,
	"HTTPS":    true,
	"TLSA":     true,
}

// DeprecatedRecordTypes are names that older versions accepted but that no
// longer exist in bunny.net's API, with the reason. They can no longer be
// granted. Permissions that still contain them keep them in storage but they
// match nothing (fail closed): there is no silent conversion, because that
// could grant more than the admin intended.
var DeprecatedRecordTypes = map[string]string{
	"SPF": `"SPF" has no effect anymore: bunny.net record type 5 is now "Redirect" (an HTTP redirect, ` +
		`served through an automatically created pull zone). SPF records are TXT records. ` +
		`Grant "TXT" for SPF records, or "Redirect" if redirects are really intended.`,
}

// DeprecatedRecordTypeWarnings returns one warning per deprecated record type
// in types, in the order they appear.
func DeprecatedRecordTypeWarnings(types []string) []string {
	var out []string
	for _, t := range types {
		if why, ok := DeprecatedRecordTypes[t]; ok {
			out = append(out, why)
		}
	}
	return out
}

// ValidateActions returns the first action that is not in ValidActions.
// ok is true if all are valid; the invalid one can be an empty string.
func ValidateActions(actions []string) (invalid string, ok bool) {
	for _, a := range actions {
		if !ValidActions[a] {
			return a, false
		}
	}
	return "", true
}

// ValidateRecordTypes returns the first record type that is not in
// ValidRecordTypes. ok is true if all are valid; the invalid one can be an
// empty string.
func ValidateRecordTypes(types []string) (invalid string, ok bool) {
	for _, t := range types {
		if !ValidRecordTypes[t] {
			return t, false
		}
	}
	return "", true
}

// ValidActionsList returns the valid actions, sorted, for error messages.
func ValidActionsList() []string {
	return slices.Sorted(maps.Keys(ValidActions))
}

// ValidRecordTypesList returns the valid record types, sorted, for error messages.
func ValidRecordTypesList() []string {
	return slices.Sorted(maps.Keys(ValidRecordTypes))
}

// Errors for authentication and authorization failures.
var (
	// ErrMissingKey indicates no API key was provided.
	ErrMissingKey = errors.New("auth: missing API key")
	// ErrInvalidKey indicates the API key is not valid.
	ErrInvalidKey = errors.New("auth: invalid API key")
	// ErrForbidden indicates the key lacks required permissions.
	ErrForbidden = errors.New("auth: permission denied")
)

// Request represents a parsed API request.
type Request struct {
	Action     Action
	ZoneID     int64  // 0 for list_zones
	RecordType string // Only for add_record and update_record

	// NoRecordType means that an update_record names no record type. A type
	// cannot change, so the type of the existing record decides. The handler
	// checks that one for every update, see authorizeExistingRecord.
	NoRecordType bool

	// RecordName is the name in an add_record or update_record, relative to
	// the zone; "" is the zone itself. nil means that there is none: a new
	// record is then for the zone itself. An update never changes the name at
	// bunny.net, but the name in it is checked all the same. The handler also
	// checks the name of the existing record, and this one against the domain
	// of the zone, see NewNameAllowed.
	RecordName *string

	// AdminOnlyFields are the fields in the body of an add_record or
	// update_record that a scoped token may not send with this value. For an
	// update the handler checks the rest, see ChangedAdminOnlyFields.
	AdminOnlyFields []string
}

// KeyInfo contains validated key information.
type KeyInfo struct {
	KeyID       int64
	KeyName     string
	Permissions []*storage.Permission
}

// CheckPermission verifies if the key has permission for the request.
func CheckPermission(keyInfo *KeyInfo, req *Request) error {
	// list_zones: always allowed if key is valid
	if req.Action == ActionListZones {
		return nil
	}

	zonePerm := findZonePermission(keyInfo, req.ZoneID)
	if zonePerm == nil {
		return ErrForbidden
	}

	// get_zone: allowed if any permission exists for zone
	if req.Action == ActionGetZone {
		return nil
	}

	// Check if action is in allowed actions
	actionAllowed := slices.Contains(zonePerm.AllowedActions, string(req.Action))

	if !actionAllowed {
		return ErrForbidden
	}

	// add_record and update_record: also check record type and name
	if req.Action == ActionAddRecord || req.Action == ActionUpdateRecord {
		types := usableRecordTypes(zonePerm)
		if req.NoRecordType {
			if len(types) == 0 {
				return ErrForbidden
			}
		} else if !slices.Contains(types, req.RecordType) {
			return ErrForbidden
		}
		name := req.RecordName
		if name == nil && req.Action == ActionAddRecord {
			name = new("")
		}
		if name != nil && !nameAllowed(zonePerm, *name) {
			return ErrForbidden
		}
	}

	return nil
}

// GetPermittedZoneIDs returns the zone IDs that the key has a permission for.
// It has no list for an admin (keyInfo nil, see GetKeyInfo), who may use every
// zone: callers check that first.
func GetPermittedZoneIDs(keyInfo *KeyInfo) []int64 {
	if keyInfo == nil {
		return nil
	}
	zoneIDs := make([]int64, 0, len(keyInfo.Permissions))
	for _, perm := range keyInfo.Permissions {
		if perm.ZoneID > 0 { // see findZonePermission
			zoneIDs = append(zoneIDs, perm.ZoneID)
		}
	}
	return zoneIDs
}

// findZonePermission returns the permission for a zone, or nil if there is
// none. A permission counts only for the zone it names. Zone 0 is not a zone:
// a permission for it, which only another program can have written into the
// database, allows nothing.
func findZonePermission(keyInfo *KeyInfo, zoneID int64) *storage.Permission {
	if zoneID <= 0 {
		return nil
	}
	for _, perm := range keyInfo.Permissions {
		if perm.ZoneID == zoneID {
			return perm
		}
	}
	return nil
}

// RecordRefusal answers the question "may this key use this record?" for a
// record that exists in a zone: it returns "" if it may, else the reason for
// the log. Both the type and the name must be allowed. An admin (keyInfo nil,
// see GetKeyInfo) may use all records.
func RecordRefusal(keyInfo *KeyInfo, zoneID int64, record *bunny.Record) string {
	if keyInfo == nil {
		return ""
	}
	perm := findZonePermission(keyInfo, zoneID)
	switch {
	case perm == nil || !slices.Contains(usableRecordTypes(perm), MapRecordTypeToString(record.Type)):
		return "record type not permitted for this token"
	case perm.RecordNames != nil && (record.Name == nil || !nameAllowed(perm, *record.Name)):
		return "record name not permitted for this token"
	}
	return ""
}

// PermittedRecordTypes returns the numbers of the record types that the key may
// use in a zone. It has no list for an admin (keyInfo nil), who may use all of
// them: callers check that first.
func PermittedRecordTypes(keyInfo *KeyInfo, zoneID int64) []int {
	if keyInfo == nil {
		return nil
	}
	perm := findZonePermission(keyInfo, zoneID)
	if perm == nil {
		return nil
	}
	names := usableRecordTypes(perm)
	var types []int
	for t := 0; MapRecordTypeToString(t) != ""; t++ {
		if slices.Contains(names, MapRecordTypeToString(t)) {
			types = append(types, t)
		}
	}
	return types
}

// usableRecordTypes returns the record types of a permission without empty
// ones, which versions up to 2026.11.1 accept. They must match nothing, but
// "" is also what MapRecordTypeToString returns for a type it does not know.
func usableRecordTypes(perm *storage.Permission) []string {
	types := make([]string, 0, len(perm.RecordTypes))
	for _, t := range perm.RecordTypes {
		if t != "" {
			types = append(types, t)
		}
	}
	return types
}
