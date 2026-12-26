package storage

import (
	"errors"
	"testing"
)

// TestByAdmin: a change is only made if the admin token that asks for it still
// exists. Without one (the first setup), nothing is checked.
func TestByAdmin(t *testing.T) {
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	admin, err := s.CreateToken(ctx, "admin", true, "h1")
	if err != nil {
		t.Fatal(err)
	}
	perm := func(zone int64) *Permission {
		return &Permission{ZoneID: zone, AllowedActions: []string{"add_record"}, RecordTypes: []string{"TXT"}}
	}
	scoped, err := s.CreateTokenWithPermissions(ctx, "scoped", false, "h2", nil, []*Permission{perm(1)})
	if err != nil {
		t.Fatal(err)
	}
	perms, err := s.GetPermissionsForToken(ctx, scoped.ID)
	if err != nil {
		t.Fatal(err)
	}

	for name, actor := range map[string]int64{"deleted": 99, "not an admin": scoped.ID} {
		by := ByAdmin(ctx, actor)
		_, createErr := s.CreateToken(by, "new", true, "h3")
		_, addErr := s.AddPermissionForToken(by, scoped.ID, perm(2))
		for change, err := range map[string]error{"create": createErr, "add permission": addErr,
			"remove permission": s.RemovePermissionForToken(by, scoped.ID, perms[0].ID), "delete": s.DeleteToken(by, scoped.ID)} {
			if !errors.Is(err, ErrActorGone) {
				t.Errorf("%s by a token that is %s: %v, want ErrActorGone", change, name, err)
			}
		}
	}
	tokens, err := s.ListTokens(ctx)
	left, permErr := s.GetPermissionsForToken(ctx, scoped.ID)
	if err != nil || permErr != nil || len(tokens) != 2 || len(left) != 1 {
		t.Errorf("%d tokens and %d permissions (%v, %v), want 2 and 1 as before", len(tokens), len(left), err, permErr)
	}

	by := ByAdmin(ctx, admin.ID)
	if _, err := s.AddPermissionForToken(by, scoped.ID, perm(2)); err != nil {
		t.Error(err)
	}
	if err := s.RemovePermissionForToken(by, scoped.ID, perms[0].ID); err != nil {
		t.Error(err)
	}
	if err := s.DeleteToken(by, scoped.ID); err != nil {
		t.Error(err)
	}
}
