package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Ping checks that the tokens can be read, for /ready and /admin/ready.
//
// A "SELECT 1" is not enough: SQLite answers that without looking at the file,
// so it also works with a damaged one. The column must be one without an index:
// SQLite then reads the table itself, as the lookup of a token does.
func (s *SQLiteStorage) Ping(ctx context.Context) error {
	done, err := s.pings.wait(ctx)
	if err != nil {
		return fmt.Errorf("database ping failed: %w", err)
	}
	defer done()

	var name string
	err = s.db.QueryRowContext(ctx, "SELECT name FROM tokens LIMIT 1").Scan(&name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) { // no tokens yet is fine
		return fmt.Errorf("database ping failed: %w", err)
	}
	return nil
}
