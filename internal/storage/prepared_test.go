package storage

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

// lookUp does the reads that authenticate a request, with a token that exists,
// and returns the number of its permissions and whether there is an admin.
func lookUp(t *testing.T, s *SQLiteStorage, hash string) (permissions int, admin bool) {
	t.Helper()
	token, err := s.GetTokenByHash(t.Context(), hash)
	if err != nil {
		t.Fatalf("GetTokenByHash: %v", err)
	}
	perms, err := s.GetPermissionsForToken(t.Context(), token.ID)
	if err != nil {
		t.Fatalf("GetPermissionsForToken: %v", err)
	}
	admin, err = s.HasAnyAdminToken(t.Context())
	if err != nil {
		t.Fatalf("HasAnyAdminToken: %v", err)
	}
	return len(perms), admin
}

// TestPrepared_SeesEveryChange verifies that a statement that is used again
// gives the current state, also after a change by another process: a deleted
// token or permission must not work any longer.
func TestPrepared_SeesEveryChange(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "proxy.db")
	var stores [2]*SQLiteStorage // the second one is like another process
	for i := range stores {
		s, err := New(path)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = s.Close() }()
		stores[i] = s
	}
	reader := stores[0]
	perm := func() *Permission {
		return &Permission{ZoneID: 1, AllowedActions: []string{"list_records"}, RecordTypes: []string{"TXT"}}
	}
	for name, writer := range map[string]*SQLiteStorage{"same process": stores[0], "other process": stores[1]} {
		if _, err := writer.CreateToken(ctx, "kept", false, "kept "+name); err != nil {
			t.Fatalf("%s: CreateToken: %v", name, err)
		}
		if n, admin := lookUp(t, reader, "kept "+name); n != 0 || admin {
			t.Errorf("%s: %d permissions, admin %v, want none", name, n, admin)
		}
		token, err := writer.CreateToken(ctx, "acme", false, name)
		if err != nil {
			t.Fatalf("%s: CreateToken: %v", name, err)
		}
		added, err := writer.AddPermissionForToken(ctx, token.ID, perm())
		if err != nil {
			t.Fatalf("%s: AddPermissionForToken: %v", name, err)
		}
		if n, _ := lookUp(t, reader, name); n != 1 {
			t.Errorf("%s: %d permissions after adding one", name, n)
		}
		if err := writer.RemovePermissionForToken(ctx, token.ID, added.ID); err != nil {
			t.Fatalf("%s: RemovePermissionForToken: %v", name, err)
		}
		if n, _ := lookUp(t, reader, name); n != 0 {
			t.Errorf("%s: %d permissions after deleting the only one", name, n)
		}
		if err := writer.DeleteToken(ctx, token.ID); err != nil {
			t.Fatalf("%s: DeleteToken: %v", name, err)
		}
		if _, err := reader.GetTokenByHash(ctx, name); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: a deleted token gives %v, want ErrNotFound", name, err)
		}
	}
	if _, err := stores[1].CreateToken(ctx, "admin", true, "admin"); err != nil {
		t.Fatalf("CreateToken: %v", err)
	}
	if _, admin := lookUp(t, reader, "admin"); !admin {
		t.Error("the new admin token is not seen")
	}

	// A statement that was not reset would still read: SQLite could then never
	// empty the WAL file, which would grow without end.
	var busy, frames, moved int
	if err := stores[1].db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &moved); err != nil || busy != 0 {
		t.Errorf("wal_checkpoint: busy %d, %v: a read has not ended", busy, err)
	}
}

// TestPrepared_AfterFailure verifies that the statements work again after the
// connection was replaced, and after a call whose context had ended.
func TestPrepared_AfterFailure(t *testing.T) {
	t.Parallel()
	s, err := New(filepath.Join(t.TempDir(), "proxy.db"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.CreateToken(t.Context(), "admin", true, "admin"); err != nil {
		t.Fatalf("CreateToken: %v", err)
	}

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for range 20 { // it can also fail before, while it waits for its turn
		if _, err := s.GetTokenByHash(cancelled, "admin"); !errors.Is(err, context.Canceled) {
			t.Fatalf("GetTokenByHash with a context that has ended: %v", err)
		}
	}
	lookUp(t, s, "admin")
	for range 3 {
		markConnection(t, s)
		dropConnection(t, s)
		if !connectionReplaced(t, s) {
			t.Fatal("the connection was not replaced: this test does not test anything")
		}
		if _, admin := lookUp(t, s, "admin"); !admin {
			t.Error("no admin token after the connection was replaced")
		}
	}
	if n := len(s.statements); n != 3 {
		t.Errorf("%d statements kept, want 3", n)
	}
}

// BenchmarkLookUp measures the reads that authenticate a request.
func BenchmarkLookUp(b *testing.B) {
	s, err := New(filepath.Join(b.TempDir(), "proxy.db"))
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()
	token, err := s.CreateTokenWithPermissions(b.Context(), "acme", false, "hash", nil,
		[]*Permission{{ZoneID: 1, AllowedActions: []string{"list_records"}, RecordTypes: []string{"TXT"}}})
	if err != nil {
		b.Fatalf("CreateTokenWithPermissions: %v", err)
	}
	for b.Loop() {
		_, err1 := s.HasAnyAdminToken(b.Context())
		_, err2 := s.GetTokenByHash(b.Context(), "hash")
		_, err3 := s.GetPermissionsForToken(b.Context(), token.ID)
		if err := errors.Join(err1, err2, err3); err != nil {
			b.Fatal(err)
		}
	}
}
