package storage

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

// countAdminTokens returns the number of admin tokens in the database.
func countAdminTokens(t *testing.T, s *SQLiteStorage) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM tokens WHERE is_admin = TRUE").Scan(&n); err != nil {
		t.Fatalf("count admin tokens: %v", err)
	}
	return n
}

// openTwice opens one database file twice, as two processes would. One
// SQLiteStorage has only one connection, so its statements never overlap.
func openTwice(t *testing.T) [2]*SQLiteStorage {
	t.Helper()
	path := filepath.Join(t.TempDir(), "proxy.db")
	var stores [2]*SQLiteStorage
	for i := range stores {
		s, err := New(path)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		stores[i] = s
	}
	return stores
}

// atTheSameTime runs f for both storages together and returns their errors.
func atTheSameTime(stores [2]*SQLiteStorage, f func(i int, s *SQLiteStorage) error) [2]error {
	var errs [2]error
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, s := range stores {
		wg.Go(func() {
			<-start
			errs[i] = f(i, s)
		})
	}
	close(start)
	wg.Wait()
	return errs
}

// oneOf says whether one error is nil and the other one is want.
func oneOf(errs [2]error, want error) bool {
	return (errs[0] == nil && errors.Is(errs[1], want)) || (errs[1] == nil && errors.Is(errs[0], want))
}

// TestDeleteToken_LastAdmin: the last admin token stays, with its permissions.
func TestDeleteToken_LastAdmin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTwice(t)[0]
	addScopedToken(t, s, "scoped") // does not count
	perms := []*Permission{{ZoneID: 1, AllowedActions: []string{"add_record"}, RecordTypes: []string{"TXT"}}}
	first, err := s.CreateTokenWithPermissions(ctx, "first", true, "first", nil, perms)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteToken(ctx, first.ID); !errors.Is(err, ErrLastAdmin) {
		t.Errorf("only admin token: %v, want ErrLastAdmin", err)
	}
	if admins, perms := countAdminTokens(t, s), countPermissions(t, s); admins != 1 || perms != 2 {
		t.Errorf("%d admin tokens and %d permissions, want 1 and 2: nothing may be deleted", admins, perms)
	}
	if err := s.DeleteToken(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing token: %v, want ErrNotFound", err)
	}
	if _, err := s.CreateToken(ctx, "second", true, "second"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteToken(ctx, first.ID); err != nil {
		t.Errorf("one of two admin tokens: %v", err)
	}
	if admins, perms := countAdminTokens(t, s), countPermissions(t, s); admins != 1 || perms != 1 {
		t.Errorf("%d admin tokens and %d permissions, want 1 and 1", admins, perms)
	}
}

func TestDeleteToken_LastAdminsAtTheSameTime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stores := openTwice(t)
	for round := range 50 {
		var ids [2]int64
		for i := range ids {
			if round > 0 && i == 0 { // left from the round before
				if err := stores[0].db.QueryRow("SELECT id FROM tokens").Scan(&ids[0]); err != nil {
					t.Fatal(err)
				}
				continue
			}
			token, err := stores[0].CreateToken(ctx, "admin", true, fmt.Sprintf("%d-%d", round, i))
			if err != nil {
				t.Fatal(err)
			}
			ids[i] = token.ID
		}
		errs := atTheSameTime(stores, func(i int, s *SQLiteStorage) error { return s.DeleteToken(ctx, ids[i]) })
		if admins := countAdminTokens(t, stores[0]); !oneOf(errs, ErrLastAdmin) || admins != 1 {
			t.Fatalf("round %d: %v and %d admin tokens left, want one ErrLastAdmin and one token", round, errs, admins)
		}
	}
}

func TestCreateFirstAdminToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stores := openTwice(t)
	addScopedToken(t, stores[0], "scoped") // does not count
	if _, err := stores[0].CreateFirstAdminToken(ctx, "admin", hashToken("scoped")); !errors.Is(err, ErrDuplicate) {
		t.Errorf("hash of another token: %v, want ErrDuplicate", err)
	}
	for round := range 50 {
		var created [2]*Token
		errs := atTheSameTime(stores, func(i int, s *SQLiteStorage) (err error) {
			created[i], err = s.CreateFirstAdminToken(ctx, "admin", fmt.Sprintf("%d-%d", round, i))
			return err
		})
		if admins := countAdminTokens(t, stores[0]); !oneOf(errs, ErrAdminExists) || admins != 1 {
			t.Fatalf("round %d: %v and %d admin tokens, want one ErrAdminExists and one token", round, errs, admins)
		}
		for i, token := range created {
			if errs[i] != nil {
				continue
			}
			stored, err := stores[0].GetTokenByHash(ctx, fmt.Sprintf("%d-%d", round, i))
			if err != nil || stored.ID != token.ID || !stored.IsAdmin || !token.IsAdmin || stored.Name != "admin" || stored.ExpiresAt != nil {
				t.Errorf("round %d: stored %+v (%v), returned %+v", round, stored, err, token)
			}
		}
		if _, err := stores[0].db.Exec("DELETE FROM tokens WHERE is_admin = TRUE"); err != nil {
			t.Fatal(err)
		}
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := stores[0].CreateFirstAdminToken(cancelled, "admin", "x"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled context: %v", err)
	}
}

// TestCreateTokenWithPermissions_AllOrNothing: a permission that cannot be
// stored leaves no token and no other permission behind.
func TestCreateTokenWithPermissions_AllOrNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTwice(t)[0]
	perm := func(zone int64) *Permission {
		return &Permission{ZoneID: zone, AllowedActions: []string{"add_record"}, RecordTypes: []string{"TXT"}}
	}
	if _, err := s.CreateTokenWithPermissions(ctx, "new", false, "new", nil, []*Permission{perm(1), perm(2), perm(0)}); err == nil {
		t.Error("zone 0 was accepted")
	}
	if _, err := s.CreateTokenWithPermissions(ctx, "new", false, "new", nil, []*Permission{perm(1), perm(1)}); !errors.Is(err, ErrDuplicate) {
		t.Errorf("same zone twice: %v, want ErrDuplicate", err)
	}
	if tokens, err := s.ListTokens(ctx); err != nil || len(tokens) != 0 || countPermissions(t, s) != 0 {
		t.Errorf("%d tokens (%v) and %d permissions stored, want none", len(tokens), err, countPermissions(t, s))
	}
	token, err := s.CreateTokenWithPermissions(ctx, "new", false, "new", nil, []*Permission{perm(1), perm(2)})
	if err != nil {
		t.Fatal(err)
	}
	if perms, err := s.GetPermissionsForToken(ctx, token.ID); err != nil || len(perms) != 2 || perms[0].ZoneID != 1 || perms[1].ZoneID != 2 {
		t.Errorf("permissions %v (%v), want zones 1 and 2", perms, err)
	}
}
