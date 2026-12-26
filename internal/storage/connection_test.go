package storage

// The SQLite settings belong to one connection, and database/sql replaces the
// connection when a query was interrupted. These tests force that.

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// currentPragmas returns the settings of the current connection.
func currentPragmas(t *testing.T, s *SQLiteStorage) map[string]int {
	t.Helper()
	got := map[string]int{}
	for _, name := range []string{"foreign_keys", "busy_timeout", "mmap_size"} {
		var v int
		err := s.db.QueryRow("PRAGMA " + name).Scan(&v)
		if name == "mmap_size" && errors.Is(err, sql.ErrNoRows) {
			continue // in-memory databases have no such setting
		}
		if err != nil {
			t.Fatalf("PRAGMA %s: %v", name, err)
		}
		got[name] = v
	}
	return got
}

func checkConnectionPragmas(t *testing.T, s *SQLiteStorage) {
	t.Helper()
	want := map[string]int{"foreign_keys": 1, "busy_timeout": 5000, "mmap_size": 0}
	for name, v := range currentPragmas(t, s) {
		if v != want[name] {
			t.Errorf("PRAGMA %s = %d, want %d", name, v, want[name])
		}
	}
}

// markConnection sets a harmless setting on the current connection, so that
// connectionReplaced can tell whether the next query runs on another one.
func markConnection(t *testing.T, s *SQLiteStorage) {
	t.Helper()
	if _, err := s.db.Exec("PRAGMA cache_size = 1234"); err != nil {
		t.Fatalf("mark connection: %v", err)
	}
}

func connectionReplaced(t *testing.T, s *SQLiteStorage) bool {
	t.Helper()
	var size int
	if err := s.db.QueryRow("PRAGMA cache_size").Scan(&size); err != nil {
		t.Fatalf("read mark: %v", err)
	}
	return size != 1234
}

// cancelRunningQuery interrupts a query that never ends by itself, as when a
// client disconnects during the token lookup. On a very slow machine the
// timeout can pass before the query runs; then it tries again.
func cancelRunningQuery(t *testing.T, s *SQLiteStorage) {
	t.Helper()
	for range 50 {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		var n int
		err := s.db.QueryRowContext(ctx,
			"WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n) SELECT count(*) FROM n").Scan(&n)
		cancel()
		if err == nil {
			t.Fatal("the endless query returned")
		}
		if connectionReplaced(t, s) {
			return
		}
	}
}

// dropConnection makes database/sql discard the connection, without timing.
func dropConnection(t *testing.T, s *SQLiteStorage) {
	t.Helper()
	conn, err := s.db.Conn(context.Background())
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	if err := conn.Raw(func(any) error { return driver.ErrBadConn }); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("Raw: %v", err)
	}
	_ = conn.Close()
}

// TestReplacedConnection verifies that a new connection has the same settings
// as the first one, and that deleting a token still removes its permissions.
func TestReplacedConnection(t *testing.T) {
	t.Parallel()
	for name, replace := range map[string]func(*testing.T, *SQLiteStorage){
		"cancelled query":    cancelRunningQuery,
		"dropped connection": dropConnection,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s, err := New(filepath.Join(t.TempDir(), "proxy.db"))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer func() { _ = s.Close() }()
			checkConnectionPragmas(t, s)
			token := addScopedToken(t, s, "acme")

			markConnection(t, s)
			replace(t, s)
			if !connectionReplaced(t, s) {
				t.Fatal("the connection was not replaced: this test does not test anything")
			}

			checkConnectionPragmas(t, s)
			var mode string
			if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
				t.Errorf("journal_mode = %q, %v, want wal", mode, err)
			}
			if err := s.DeleteToken(ctx, token); err != nil {
				t.Fatalf("DeleteToken: %v", err)
			}
			if n := countPermissions(t, s); n != 0 {
				t.Errorf("%d permissions left after deleting the only token", n)
			}
		})
	}
}

// TestDeleteToken_WithoutForeignKeys verifies that DeleteToken removes the
// permissions itself, and only those of that token.
func TestDeleteToken_WithoutForeignKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := New(filepath.Join(t.TempDir(), "proxy.db"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()
	first, second := addScopedToken(t, s, "first"), addScopedToken(t, s, "second")
	if _, err := s.db.Exec("PRAGMA foreign_keys = OFF"); err != nil {
		t.Fatalf("foreign_keys: %v", err)
	}

	if err := s.DeleteToken(ctx, first); err != nil {
		t.Fatalf("DeleteToken: %v", err)
	}
	perms, err := s.GetPermissionsForToken(ctx, first)
	if err != nil || len(perms) != 0 {
		t.Errorf("permissions of the deleted token: %d, %v", len(perms), err)
	}
	perms, err = s.GetPermissionsForToken(ctx, second)
	if err != nil || len(perms) != 1 {
		t.Errorf("permissions of the other token: %d, %v, want 1", len(perms), err)
	}
	if err := s.DeleteToken(ctx, first); !errors.Is(err, ErrNotFound) {
		t.Errorf("second DeleteToken: %v, want ErrNotFound", err)
	}
}

func addScopedToken(t *testing.T, s *SQLiteStorage, name string) int64 {
	t.Helper()
	tok, err := s.CreateToken(context.Background(), name, false, hashToken(name))
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}
	if _, err := s.AddPermissionForToken(context.Background(), tok.ID, &Permission{
		ZoneID: 1, AllowedActions: []string{"list_records"}, RecordTypes: []string{"TXT"},
	}); err != nil {
		t.Fatalf("AddPermissionForToken: %v", err)
	}
	return tok.ID
}

func countPermissions(t *testing.T, s *SQLiteStorage) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM permissions").Scan(&n); err != nil {
		t.Fatalf("count permissions: %v", err)
	}
	return n
}

// deleteTokenWithoutCascade deletes the token named fixture-acme (two permissions) the way a
// connection without foreign keys did.
func deleteTokenWithoutCascade(t *testing.T, path string) {
	t.Helper()
	db := openRaw(t, path)
	res, err := db.Exec("DELETE FROM tokens WHERE name = 'fixture-acme'") // foreign keys are off by default
	if err != nil {
		t.Fatalf("delete token: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("deleted %d tokens, want 1", n)
	}
	// A token that keeps its permission.
	if _, err := db.Exec(`INSERT INTO permissions (token_id, zone_id, allowed_actions, record_types)
		SELECT id, 777, '["list_records"]', '["TXT"]' FROM tokens WHERE name = 'fixture-admin'`); err != nil {
		t.Fatalf("insert permission: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestNew_RemovesPermissionsOfMissingTokens opens databases with permissions
// whose token is gone: an old schema (which must also migrate) and a current
// one. Not parallel: it captures the default logger.
func TestNew_RemovesPermissionsOfMissingTokens(t *testing.T) {
	for _, tc := range []struct {
		name       string
		prepare    func(t *testing.T) string
		wantBackup bool
	}{
		{"schema v2", func(t *testing.T) string { return copyFixture(t, fixtureV2) }, true},
		{"schema v3", func(t *testing.T) string { return copyFixture(t, fixtureV3) }, true},
		{"current schema", func(t *testing.T) string {
			path := copyFixture(t, fixtureV2)
			s, err := New(path)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_ = s.Close()
			for _, b := range backups(t, path) {
				_ = os.Remove(b)
			}
			return path
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.prepare(t)
			deleteTokenWithoutCascade(t, path)
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(previous)

			s, err := New(path)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if v := userVersion(t, s.db); v != SchemaVersion {
				t.Errorf("schema version %d, want %d", v, SchemaVersion)
			}
			if n := countPermissions(t, s); n != 1 {
				t.Errorf("%d permissions left, want only the one of the existing token", n)
			}
			admin, err := s.GetTokenByHash(context.Background(), hashToken("fixture-admin-secret"))
			if err != nil {
				t.Fatalf("admin token: %v", err)
			}
			if perms, err := s.GetPermissionsForToken(context.Background(), admin.ID); err != nil || len(perms) != 1 || perms[0].ZoneID != 777 {
				t.Errorf("permission of the existing token: %v, %v", perms, err)
			}
			if !strings.Contains(logs.String(), "count=2") {
				t.Errorf("the log does not say that 2 permissions were removed:\n%s", logs.String())
			}

			// The backup was made first: it still has all three permissions.
			files := backups(t, path)
			if (len(files) == 1) != tc.wantBackup || len(files) > 1 {
				t.Fatalf("backups: %v, want one: %v", files, tc.wantBackup)
			}
			for _, b := range files {
				var n int
				if err := openRaw(t, b).QueryRow("SELECT COUNT(*) FROM permissions").Scan(&n); err != nil || n != 3 {
					t.Errorf("permissions in the backup: %d, %v, want 3", n, err)
				}
			}

			// Nothing left to do or to log the next time.
			_ = s.Close()
			logs.Reset()
			s, err = New(path)
			if err != nil {
				t.Fatalf("second New: %v", err)
			}
			defer func() { _ = s.Close() }()
			if n := countPermissions(t, s); n != 1 || logs.Len() != 0 {
				t.Errorf("second start: %d permissions, log %q", n, logs.String())
			}
		})
	}
}

// TestNew_DatabasePaths verifies which file each kind of path opens, so that
// existing databases are still found, and that every connection to it has its
// settings.
func TestNew_DatabasePaths(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, path, file string }{
		{"plain", "%s/proxy.db", "proxy.db"},
		{"space", "%s/my proxy.db", "my proxy.db"},
		{"percent", "%s/a%%20b%%zz.db", "a%20b%zz.db"},
		{"hash", "%s/a#b.db", "a#b.db"},
		// The driver cuts a plain name at '?'.
		{"question mark", "%s/a?b.db", "a"},
		{"file URI", "file:%s/uri.db", "uri.db"},
		{"file URI with parameters", "file:%s/uri%%20p.db?mode=rwc&_pragma=foreign_keys(0)&_pragma=busy_timeout(1)", "uri p.db"},
		{"memory", ":memory:", ""},
		{"memory URI", "file:%s?mode=memory", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := strings.ReplaceAll(strings.ReplaceAll(tc.path, "%s", dir), "%%", "%")
			s, err := New(path)
			if err != nil {
				t.Fatalf("New(%q): %v", path, err)
			}
			defer func() { _ = s.Close() }()
			checkConnectionPragmas(t, s)
			if tc.file == "" {
				return
			}
			addScopedToken(t, s, "kept")
			dropConnection(t, s)
			checkConnectionPragmas(t, s)
			if n := countPermissions(t, s); n != 1 {
				t.Errorf("%d permissions on the new connection, want 1", n)
			}
			if _, err := os.Stat(filepath.Join(dir, tc.file)); err != nil {
				entries, _ := os.ReadDir(dir)
				t.Errorf("database file %q: %v (directory: %v)", tc.file, err, entries)
			}
		})
	}
}

// currentDatabase returns a file with the current schema, with or without
// permissions of a missing token.
func currentDatabase(t *testing.T, leftovers bool) string {
	t.Helper()
	path := copyFixture(t, fixtureV2)
	s, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_ = s.Close()
	if leftovers {
		deleteTokenWithoutCascade(t, path)
	}
	return path
}

// TestNew_LeftoversThatCannotBeRemoved: a database that cannot be written is
// no reason not to start, because leftovers grant nothing. Only a migration
// needs the clean-up. Not parallel: it captures the default logger.
func TestNew_LeftoversThatCannotBeRemoved(t *testing.T) {
	readOnly := func(path string) string { return "file:" + path + "?mode=ro" }
	refuseDelete := func(t *testing.T, path string) {
		if _, err := openRaw(t, path).Exec(`CREATE TRIGGER refuse BEFORE DELETE ON permissions
			BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name            string
		prepare         func(t *testing.T) string
		permissions     int
		warning, failed bool
	}{
		{"read-only", func(t *testing.T) string { return readOnly(currentDatabase(t, false)) }, 2, false, false},
		{"read-only with leftovers", func(t *testing.T) string { return readOnly(currentDatabase(t, true)) }, 3, true, false},
		{"delete fails", func(t *testing.T) string {
			path := currentDatabase(t, true)
			refuseDelete(t, path)
			return path
		}, 3, true, false},
		{"migration and delete fails", func(t *testing.T) string {
			path := copyFixture(t, fixtureV2)
			deleteTokenWithoutCascade(t, path)
			refuseDelete(t, path)
			return path
		}, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.prepare(t)
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(previous)

			s, err := New(path)
			if (err != nil) != tc.failed {
				t.Fatalf("New: %v, want an error: %v", err, tc.failed)
			}
			if err != nil {
				return
			}
			defer func() { _ = s.Close() }()
			if n := countPermissions(t, s); n != tc.permissions {
				t.Errorf("%d permissions, want %d", n, tc.permissions)
			}
			if got := strings.Contains(logs.String(), "level=WARN"); got != tc.warning || !tc.warning && logs.Len() != 0 {
				t.Errorf("log %q, want a warning: %v", logs.String(), tc.warning)
			}
			checkConnectionPragmas(t, s)
		})
	}
}

// TestMigrateDB_CleanUpCommitFails: with WAL, a full disk shows only at the
// commit. The clean-up is undone and the connection stays usable.
func TestMigrateDB_CleanUpCommitFails(t *testing.T) {
	db := openRaw(t, currentDatabase(t, true))
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	refuse := int32(1)
	if err := conn.Raw(func(c any) error {
		c.(sqlite.HookRegisterer).RegisterCommitHook(func() int32 { return refuse })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()

	if _, err := migrateDB(t.Context(), db, migrations, ""); err != nil {
		t.Fatalf("migrateDB: %v", err)
	}
	refuse = 0
	count := func() (n int) {
		if err := db.QueryRow("SELECT COUNT(*) FROM permissions").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(); n != 3 {
		t.Errorf("%d permissions after the failed clean-up, want 3", n)
	}
	if _, err := migrateDB(t.Context(), db, migrations, ""); err != nil {
		t.Fatalf("second migrateDB: %v", err)
	}
	if n := count(); n != 1 {
		t.Errorf("%d permissions after the next clean-up, want 1", n)
	}
}
