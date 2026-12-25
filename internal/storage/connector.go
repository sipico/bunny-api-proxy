package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"

	"modernc.org/sqlite"
)

// connectionPragmas are the SQLite settings that belong to a connection, not
// to the database file. (journal_mode = WAL is stored in the file; see New.)
var connectionPragmas = []string{
	// Wait for locks instead of failing immediately (5 seconds). This also
	// makes a second process starting at the same time wait for the first
	// one's migration.
	"PRAGMA busy_timeout = 5000",
	// Disable memory-mapped I/O to prevent SIGBUS on Docker bind mounts
	// and resource-constrained CI runners. modernc.org/sqlite (pure Go) uses mmap
	// internally; under pressure, mmap'd regions can become invalid.
	// Trade-off: minor read performance cost, eliminates SIGBUS-prone codepath.
	"PRAGMA mmap_size = 0",
	// Enforce foreign key constraints
	"PRAGMA foreign_keys = ON",
}

// connector opens connections that all have connectionPragmas set.
//
// database/sql replaces a connection whenever it sees fit, for example after
// a query was interrupted because its context was cancelled, also with
// SetMaxOpenConns(1). Settings made once with db.Exec are lost at that point.
//
// The settings are not put in the DSN, because then the path would have to be
// rewritten and could name another file.
type connector struct {
	driver.Connector
}

// openDB opens the database at dbPath, any name the sqlite driver accepts.
func openDB(dbPath string) (*sql.DB, error) {
	base, err := sqlite.NewConnector(dbPath)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(connector{base}), nil
}

// Connect implements driver.Connector.
func (c connector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if err := configureConnection(ctx, conn); err != nil { // coverage-ignore: these pragmas do not fail on an open connection
		return nil, errors.Join(err, conn.Close())
	}
	return conn, nil
}

func configureConnection(ctx context.Context, conn driver.Conn) error {
	execer, ok := conn.(driver.ExecerContext)
	if !ok { // coverage-ignore: the sqlite driver implements it
		return errors.New("sqlite driver cannot execute statements without preparing them")
	}
	// The connection outlives the request that happened to open it. The
	// statements do not wait for anything, so they need no cancellation.
	ctx = context.WithoutCancel(ctx)
	for _, pragma := range connectionPragmas {
		if _, err := execer.ExecContext(ctx, pragma, nil); err != nil { // coverage-ignore: these pragmas do not fail on an open connection
			return fmt.Errorf("failed to set %q: %w", pragma, err)
		}
	}
	return nil
}
