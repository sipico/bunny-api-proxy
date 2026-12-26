package storage

import (
	"reflect"
	"testing"
)

func namesPermission(zone int64, names []string) *Permission {
	return &Permission{ZoneID: zone, AllowedActions: []string{"add_record"}, RecordTypes: []string{"TXT"}, RecordNames: names}
}

// TestRecordNames_StoredAndRead: the limit is stored as given, both with a new
// token and with a permission that is added later. No limit is NULL.
func TestRecordNames_StoredAndRead(t *testing.T) {
	t.Parallel()
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	names := []string{"_acme-challenge", "_acme-challenge.*", "@"}
	token, err := s.CreateTokenWithPermissions(t.Context(), "names", false, "hash", nil,
		[]*Permission{namesPermission(1, names), namesPermission(2, nil)})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []*Permission{namesPermission(3, names), namesPermission(4, nil)} {
		if _, err := s.AddPermissionForToken(t.Context(), token.ID, p); err != nil {
			t.Fatal(err)
		}
	}
	perms, err := s.GetPermissionsForToken(t.Context(), token.ID)
	if err != nil || len(perms) != 4 {
		t.Fatalf("%d permissions, %v; want 4", len(perms), err)
	}
	for _, p := range perms {
		want := names
		if p.ZoneID%2 == 0 {
			want = nil
		}
		if !reflect.DeepEqual(p.RecordNames, want) {
			t.Errorf("zone %d: names %#v, want %#v", p.ZoneID, p.RecordNames, want)
		}
	}
	var null int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM permissions WHERE record_names IS NULL").Scan(&null); err != nil || null != 2 {
		t.Errorf("%d permissions with NULL (%v), want 2", null, err)
	}

	if _, err := s.AddPermissionForToken(t.Context(), token.ID, namesPermission(5, []string{})); err == nil {
		t.Error("an empty list was stored")
	}
}

// TestRecordNames_Unreadable: a value that another program wrote never turns
// into "no limit".
func TestRecordNames_Unreadable(t *testing.T) {
	t.Parallel()
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	token, err := s.CreateTokenWithPermissions(t.Context(), "names", false, "hash", nil, []*Permission{namesPermission(1, nil)})
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []any{"", "[]", "null", " null ", "{}", `"@"`, "[1]", `["@",1]`, `["@"`, "nonsense", 0, 1.5, []byte("x")} {
		if _, err := s.db.Exec("UPDATE permissions SET record_names = ?", value); err != nil {
			t.Fatal(err)
		}
		perms, err := s.GetPermissionsForToken(t.Context(), token.ID)
		if err != nil || len(perms) != 1 {
			t.Fatalf("%v: %d permissions, %v", value, len(perms), err)
		}
		if names := perms[0].RecordNames; names == nil || len(names) != 0 {
			t.Errorf("%v: names %#v, want an empty list", value, names)
		}
	}
}
