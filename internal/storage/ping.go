package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Ping checks that the database can be read, for /ready and /admin/ready.
//
// It reads one row of the table that every request with a token needs. A
// "SELECT 1" is not enough: SQLite answers that without looking at the file, so
// it also works with a damaged one.
func (s *SQLiteStorage) Ping(ctx context.Context) error {
	var id int64
	err := s.db.QueryRowContext(ctx, "SELECT id FROM tokens LIMIT 1").Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) { // no tokens yet is fine
		return fmt.Errorf("database ping failed: %w", err)
	}
	return nil
}
