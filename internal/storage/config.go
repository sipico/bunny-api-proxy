package storage

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// SQLiteStorage keeps tokens and permissions in a SQLite database.
type SQLiteStorage struct {
	db *sql.DB

	// Everything that uses db waits in one of these first. Ping has its own, so
	// that /ready does not wait behind all requests: at most one of them and one
	// Ping compete for the connection.
	turns, pings queue

	// The statements of prepared, by query. Only for whose turn it is.
	statements map[string]*sql.Stmt
}

// newStorage returns the storage for a database that is ready to use.
func newStorage(db *sql.DB) *SQLiteStorage {
	return &SQLiteStorage{db: db, turns: newQueue(), pings: newQueue(), statements: map[string]*sql.Stmt{}}
}

// New creates a new SQLiteStorage instance.
// The dbPath is the file path for the SQLite database (or ":memory:" for tests).
//
// The schema is migrated to SchemaVersion on open (see schema.go). Before an
// existing file database is migrated, a backup is written next to it as
// <dbPath>.v<old version>-backup-<UTC timestamp>.
func New(dbPath string) (*SQLiteStorage, error) {
	// Every connection gets its settings on open (see connector.go)
	db, err := openDB(dbPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// modernc.org/sqlite requires a single connection for in-process file
	// databases to avoid "database is locked" errors. Set it before the
	// migration so every statement below runs on the same connection.
	db.SetMaxOpenConns(1)

	// Migrate the schema (one transaction, backup first for file databases)
	if _, err := migrateDB(context.Background(), db, migrations, backupBaseFor(dbPath)); err != nil {
		_ = db.Close() //nolint:errcheck
		return nil, fmt.Errorf("failed to initialize schema: %w", err)
	}

	// Enable WAL mode for better concurrent access support. The mode is stored
	// in the database file, so new connections keep it.
	if _, err := db.Exec("PRAGMA journal_mode = WAL"); err != nil { // coverage-ignore: pragma fails only on corrupted DB
		_ = db.Close() //nolint:errcheck
		return nil, fmt.Errorf("failed to set WAL mode: %w", err)
	}

	return newStorage(db), nil
}

// prepared returns the statement for a query that every request needs: SQLite
// then compiles it once, which takes longer than running it. It must be the
// caller's turn. database/sql prepares the statement again by itself when it
// replaces the connection. query must be a constant: statements are kept until
// Close.
func (s *SQLiteStorage) prepared(ctx context.Context, query string) (*sql.Stmt, error) {
	if stmt := s.statements[query]; stmt != nil {
		return stmt, nil
	}
	stmt, err := s.db.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	s.statements[query] = stmt
	return stmt, nil
}

// backupBaseFor returns the path prefix for pre-migration backups, or "" for
// in-memory databases and SQLite URIs, which have no plain file path.
func backupBaseFor(dbPath string) string {
	if dbPath == "" || dbPath == ":memory:" || strings.HasPrefix(dbPath, "file:") {
		return ""
	}
	return dbPath
}

// Close closes the database connection.
func (s *SQLiteStorage) Close() error {
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}
