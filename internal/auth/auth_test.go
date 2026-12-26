package auth

import (
	"errors"
	"slices"
	"testing"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// TestGetPermittedZoneIDs_SpecificZones tests extracting specific zone IDs.
func TestGetPermittedZoneIDs_SpecificZones(t *testing.T) {
	t.Parallel()
	keyInfo := &KeyInfo{
		KeyID:   1,
		KeyName: "test-key",
		Permissions: []*storage.Permission{
			{ID: 1, TokenID: 1, ZoneID: 10},
			{ID: 2, TokenID: 1, ZoneID: 20},
			{ID: 3, TokenID: 1, ZoneID: 30},
		},
	}

	zones := GetPermittedZoneIDs(keyInfo)

	if zones == nil {
		t.Fatalf("expected non-nil zones, got nil")
	}

	if len(zones) != 3 {
		t.Errorf("expected 3 zone IDs, got %d", len(zones))
	}

	// Check that all expected zones are present
	zoneMap := make(map[int64]bool)
	for _, z := range zones {
		zoneMap[z] = true
	}

	expectedZones := []int64{10, 20, 30}
	for _, expected := range expectedZones {
		if !zoneMap[expected] {
			t.Errorf("expected zone ID %d in result", expected)
		}
	}
}

// TestGetPermittedZoneIDs_ZoneZero: a permission for zone 0 is not one for
// all zones.
func TestGetPermittedZoneIDs_ZoneZero(t *testing.T) {
	t.Parallel()
	keyInfo := &KeyInfo{Permissions: []*storage.Permission{{ZoneID: 0}, {ZoneID: 10}}}
	if zones := GetPermittedZoneIDs(keyInfo); !slices.Equal(zones, []int64{10}) {
		t.Errorf("zones %v, want only 10", zones)
	}
}

// TestGetPermittedZoneIDs_NilKeyInfo tests handling of nil KeyInfo.
func TestGetPermittedZoneIDs_NilKeyInfo(t *testing.T) {
	t.Parallel()
	zones := GetPermittedZoneIDs(nil)

	if zones != nil {
		t.Errorf("expected nil for nil KeyInfo, got %v", zones)
	}
}

// TestGetPermittedZoneIDs_EmptyPermissions tests empty permissions list.
func TestGetPermittedZoneIDs_EmptyPermissions(t *testing.T) {
	t.Parallel()
	keyInfo := &KeyInfo{
		KeyID:       1,
		KeyName:     "test-key",
		Permissions: []*storage.Permission{},
	}

	zones := GetPermittedZoneIDs(keyInfo)

	if zones == nil {
		t.Errorf("expected empty slice, got nil")
	}

	if len(zones) != 0 {
		t.Errorf("expected 0 zone IDs, got %d", len(zones))
	}
}

// permittedTypes returns the names of the record types that the key may use,
// for records with any name.
func permittedTypes(keyInfo *KeyInfo, zoneID int64) (types []string, all bool) {
	for typ := -1; typ <= 16; typ++ { // -1 and 16 are unknown types
		if RecordRefusal(keyInfo, zoneID, &bunny.Record{Type: typ, Name: new("www")}) == "" {
			types = append(types, MapRecordTypeToString(typ))
		}
	}
	return types, len(types) == 18
}

// TestRecordRefusal_Types: only an admin (no KeyInfo) is unrestricted.
// Without a permission for the zone, or with one without types, nothing is
// permitted.
func TestRecordRefusal_Types(t *testing.T) {
	t.Parallel()
	key := func(perms ...*storage.Permission) *KeyInfo { return &KeyInfo{KeyID: 1, Permissions: perms} }
	for _, tc := range []struct {
		name         string
		keyInfo      *KeyInfo
		zoneID       int64
		types        []string
		unrestricted bool
	}{
		{"admin", nil, 10, nil, true},
		{"the types of the zone", key(&storage.Permission{ZoneID: 9, RecordTypes: []string{"MX"}},
			&storage.Permission{ZoneID: 10, RecordTypes: []string{"A", "TXT"}}), 10, []string{"A", "TXT"}, false},
		{"no permission", key(), 10, nil, false},
		{"no permission for the zone", key(&storage.Permission{ZoneID: 10, RecordTypes: []string{"A"}}), 999, nil, false},
		{"empty types", key(&storage.Permission{ZoneID: 10, RecordTypes: []string{}}), 10, nil, false},
		{"zone 0 does not mean all zones", key(&storage.Permission{ZoneID: 0, RecordTypes: []string{"A"}}), 10, nil, false},
		{"zone 0 is not a zone", key(&storage.Permission{ZoneID: 0, RecordTypes: []string{"A"}}), 0, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			types, unrestricted := permittedTypes(tc.keyInfo, tc.zoneID)
			if !unrestricted && !slices.Equal(types, tc.types) || unrestricted != tc.unrestricted {
				t.Errorf("types %v, unrestricted %v; want %v, %v", types, unrestricted, tc.types, tc.unrestricted)
			}
		})
	}
}

// TestValidateActions verifies that only actions a scoped token can use are
// accepted when permissions are created (issue #392).
func TestValidateActions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		actions []string
		want    string
		ok      bool
	}{
		{"empty", nil, "", true},
		{"all scoped actions", []string{"list_zones", "get_zone", "list_records", "add_record", "update_record", "delete_record"}, "", true},
		{"empty string", []string{"", "bogus"}, "", false},
		{"misspelled", []string{"list_records", "add_records"}, "add_records", false},
		{"wrong case", []string{"List_Records"}, "List_Records", false},
		{"admin-only action", []string{"delete_zone"}, "delete_zone", false},
		{"first invalid is reported", []string{"bogus1", "bogus2"}, "bogus1", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got, ok := ValidateActions(tt.actions); got != tt.want || ok != tt.ok {
				t.Errorf("ValidateActions(%q) = %q, %v, want %q, %v", tt.actions, got, ok, tt.want, tt.ok)
			}
		})
	}
}

// TestValidateRecordTypes verifies record types against the names the
// permission check compares with (MapRecordTypeToString), case-sensitively.
func TestValidateRecordTypes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		types []string
		want  string
		ok    bool
	}{
		{"empty", nil, "", true},
		{"empty string", []string{"", "SOA"}, "", false},
		{"misspelled", []string{"TXT", "TXXT"}, "TXXT", false},
		{"wrong case", []string{"txt"}, "txt", false},
		{"unknown", []string{"SOA"}, "SOA", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got, ok := ValidateRecordTypes(tt.types); got != tt.want || ok != tt.ok {
				t.Errorf("ValidateRecordTypes(%q) = %q, %v, want %q, %v", tt.types, got, ok, tt.want, tt.ok)
			}
		})
	}

	// Every name the permission check can produce must be accepted.
	for i := 0; i <= 12; i++ {
		name := MapRecordTypeToString(i)
		if _, ok := ValidateRecordTypes([]string{name}); !ok {
			t.Errorf("record type %q (bunny type %d) rejected", name, i)
		}
	}
}

// TestValidListsSorted verifies the lists used in error hints are complete and sorted.
func TestValidListsSorted(t *testing.T) {
	t.Parallel()
	actions := ValidActionsList()
	if len(actions) != len(ValidActions) || !slices.IsSorted(actions) {
		t.Errorf("ValidActionsList() = %v, want all %d actions sorted", actions, len(ValidActions))
	}
	types := ValidRecordTypesList()
	if len(types) != len(ValidRecordTypes) || !slices.IsSorted(types) {
		t.Errorf("ValidRecordTypesList() = %v, want all %d record types sorted", types, len(ValidRecordTypes))
	}
}

// TestEmptyRecordTypeMatchesNothing: an empty record type, which older
// versions stored, is not the name of a type that the proxy does not know.
func TestEmptyRecordTypeMatchesNothing(t *testing.T) {
	t.Parallel()
	key := func(types ...string) *KeyInfo {
		return &KeyInfo{Permissions: []*storage.Permission{{
			ZoneID: 1, AllowedActions: []string{"add_record", "update_record"}, RecordTypes: types,
		}}}
	}
	unknown := MapRecordTypeToString(99)
	for _, req := range []*Request{
		{Action: ActionAddRecord, ZoneID: 1, RecordType: unknown},
		{Action: ActionUpdateRecord, ZoneID: 1, RecordType: unknown},
		{Action: ActionUpdateRecord, ZoneID: 1, NoRecordType: true},
	} {
		if err := CheckPermission(key(""), req); !errors.Is(err, ErrForbidden) {
			t.Errorf("CheckPermission(%+v) = %v, want ErrForbidden", *req, err)
		}
	}
	if types, unrestricted := permittedTypes(key("", "TXT"), 1); unrestricted || !slices.Equal(types, []string{"TXT"}) {
		t.Errorf("permitted types = %q, %v, want only TXT", types, unrestricted)
	}
}

func TestPermittedRecordTypes(t *testing.T) {
	t.Parallel()
	key := &KeyInfo{KeyID: 1, Permissions: []*storage.Permission{
		{ZoneID: 1, RecordTypes: []string{"TXT", "A"}},
		{ZoneID: 2, RecordTypes: []string{"SPF", ""}}, // no longer a type, and an empty one
	}}
	for _, tc := range []struct {
		name string
		key  *KeyInfo
		zone int64
		want []int
	}{
		{"types of the zone", key, 1, []int{0, 3}},
		{"no usable type", key, 2, nil},
		{"zone without permission", key, 3, nil},
		{"admin", nil, 1, nil},
	} {
		if got := PermittedRecordTypes(tc.key, tc.zone); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
