package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

type actorKey struct{}

// ByAdmin returns a context for changes that the admin token with this ID asks
// for. They are then only made if that token still exists; otherwise they
// return ErrActorGone. A request can take a while, and its token can be deleted
// in the meantime (issue #563).
func ByAdmin(ctx context.Context, tokenID int64) context.Context {
	return context.WithValue(ctx, actorKey{}, tokenID)
}

type requestKey struct{}

// ForRequest returns a context for changes that request, the context of a
// client's request, asks for. If request ends before such a change is stored,
// also while it waits for the database, the change is not made and returns the
// error of request: there is nobody to tell the result anymore.
func ForRequest(ctx, request context.Context) context.Context {
	return context.WithValue(ctx, requestKey{}, request)
}

// beginChange starts the transaction of a change, and checks in it the token of
// ByAdmin, if there is one. So the token cannot be deleted between the check
// and the change. The change has its turn until Commit or Rollback.
//
// The check is an UPDATE that changes nothing, not a SELECT: a transaction that
// starts with a read fails at once if another process is writing, because
// SQLite then ignores busy_timeout.
func (s *SQLiteStorage) beginChange(ctx context.Context) (*change, error) {
	request, ok := ctx.Value(requestKey{}).(context.Context)
	if !ok {
		request = ctx
	}
	done, err := s.turns.wait(request)
	if err != nil {
		return nil, err
	}
	begun, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		done()
		return nil, err
	}
	tx := &change{Tx: begun, done: done, request: request}
	actor, ok := ctx.Value(actorKey{}).(int64)
	if !ok {
		return tx, nil
	}
	result, err := tx.ExecContext(ctx, "UPDATE tokens SET is_admin = is_admin WHERE id = ? AND is_admin = TRUE", actor)
	if err == nil {
		var found int64
		if found, err = result.RowsAffected(); err == nil && found == 0 {
			err = ErrActorGone
		}
	}
	if err != nil {
		return nil, errors.Join(err, tx.Rollback())
	}
	return tx, nil
}

// change is a transaction that ends its turn when it ends.
type change struct {
	*sql.Tx
	done    func()
	request context.Context // see ForRequest
}

// Commit stores the change, unless its request has ended: the change can have
// waited here for another process that was writing.
func (c *change) Commit() error {
	if err := c.request.Err(); err != nil {
		return errors.Join(err, c.Rollback())
	}
	defer c.done()
	return c.Tx.Commit()
}

// Rollback ends the transaction without the change. It does nothing after Commit.
func (c *change) Rollback() error {
	defer c.done()
	return c.Tx.Rollback()
}

// CreateToken creates a new token (admin or scoped) that never expires and has
// no permissions. keyHash is the SHA-256 hash of the token.
// Returns ErrDuplicate if a token with this hash already exists.
func (s *SQLiteStorage) CreateToken(ctx context.Context, name string, isAdmin bool, keyHash string) (*Token, error) {
	return s.CreateTokenWithPermissions(ctx, name, isAdmin, keyHash, nil, nil)
}

// CreateTokenWithPermissions creates a new token with an optional expiry time
// (nil means never expires, issue #400) and all its permissions in one
// transaction: if it fails or ctx is cancelled, nothing is stored.
// Returns ErrDuplicate if a token with this hash already exists, or if two
// permissions are for the same zone.
func (s *SQLiteStorage) CreateTokenWithPermissions(ctx context.Context, name string, isAdmin bool, keyHash string, expiresAt *time.Time, perms []*Permission) (*Token, error) {
	token := &Token{KeyHash: keyHash, Name: name, IsAdmin: isAdmin}
	if expiresAt != nil {
		token.ExpiresAt = new(expiresAt.UTC())
	}

	tx, err := s.beginChange(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create token: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no effect after a commit

	result, err := tx.ExecContext(ctx,
		"INSERT INTO tokens (key_hash, name, is_admin, expires_at) VALUES (?, ?, ?, ?)",
		keyHash, name, isAdmin, token.ExpiresAt)
	if err != nil {
		return nil, createTokenError(err)
	}
	if token.ID, err = result.LastInsertId(); err != nil { // coverage-ignore: the SQLite driver never fails here
		return nil, fmt.Errorf("failed to get insert ID: %w", err)
	}
	for _, perm := range perms {
		if _, err := insertPermission(ctx, tx, token.ID, perm); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to create token: %w", err)
	}
	return token, nil
}

// CreateFirstAdminToken creates an admin token if there is none yet, for the
// bootstrap. It is one statement, so that of several requests at the same
// time only one succeeds.
// Returns ErrAdminExists if there is an admin token.
func (s *SQLiteStorage) CreateFirstAdminToken(ctx context.Context, name, keyHash string) (*Token, error) {
	tx, err := s.beginChange(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create token: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no effect after a commit

	result, err := tx.ExecContext(ctx,
		`INSERT INTO tokens (key_hash, name, is_admin)
		SELECT ?, ?, TRUE WHERE NOT EXISTS (SELECT 1 FROM tokens WHERE is_admin = TRUE)`,
		keyHash, name)
	if err != nil {
		return nil, createTokenError(err)
	}
	inserted, err := result.RowsAffected()
	if err != nil { // coverage-ignore: the SQLite driver never fails here
		return nil, fmt.Errorf("failed to get rows affected: %w", err)
	}
	if inserted == 0 {
		return nil, ErrAdminExists
	}
	id, err := result.LastInsertId()
	if err != nil { // coverage-ignore: the SQLite driver never fails here
		return nil, fmt.Errorf("failed to get insert ID: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to create token: %w", err)
	}
	return &Token{ID: id, KeyHash: keyHash, Name: name, IsAdmin: true}, nil
}

// createTokenError returns ErrDuplicate if the insert of a token broke a
// constraint: the hash is the only value that can.
func createTokenError(err error) error {
	if sqliteErr, ok := errors.AsType[*sqlite.Error](err); ok && sqliteErr.Code()&0xFF == sqlite3.SQLITE_CONSTRAINT {
		return ErrDuplicate
	}
	return fmt.Errorf("failed to create token: %w", err)
}

// GetTokenByHash retrieves a token by its hash.
// This is used during authentication to look up the token.
// Returns ErrNotFound if the hash doesn't exist.
func (s *SQLiteStorage) GetTokenByHash(ctx context.Context, keyHash string) (*Token, error) {
	done, err := s.turns.wait(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get token by hash: %w", err)
	}
	defer done()

	stmt, err := s.prepared(ctx, //nolint:sqlclosecheck // kept until Close
		"SELECT id, key_hash, name, is_admin, created_at, expires_at FROM tokens WHERE key_hash = ?")
	if err != nil {
		return nil, fmt.Errorf("failed to get token by hash: %w", err)
	}
	var t Token
	err = stmt.QueryRowContext(ctx, keyHash).
		Scan(&t.ID, &t.KeyHash, &t.Name, &t.IsAdmin, &t.CreatedAt, expiryScanner{&t.ExpiresAt})

	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to get token by hash: %w", err)
	}

	return &t, nil
}

// GetTokenByID retrieves a token by ID.
// This is used in the admin UI to view token details.
// Returns ErrNotFound if the token doesn't exist.
func (s *SQLiteStorage) GetTokenByID(ctx context.Context, id int64) (*Token, error) {
	done, err := s.turns.wait(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get token by ID: %w", err)
	}
	defer done()

	var t Token

	err = s.db.QueryRowContext(ctx,
		// key_hash is deliberately not loaded: only authentication
		// (GetTokenByHash) needs it (issue #397).
		"SELECT id, name, is_admin, created_at, expires_at FROM tokens WHERE id = ?",
		id).
		Scan(&t.ID, &t.Name, &t.IsAdmin, &t.CreatedAt, expiryScanner{&t.ExpiresAt})

	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to get token by ID: %w", err)
	}

	return &t, nil
}

// ListTokens returns all tokens (for admin UI).
// Returns empty slice if no tokens exist.
func (s *SQLiteStorage) ListTokens(ctx context.Context) ([]*Token, error) {
	done, err := s.turns.wait(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to query tokens: %w", err)
	}
	defer done()

	rows, err := s.db.QueryContext(ctx,
		// key_hash is deliberately not loaded: only authentication
		// (GetTokenByHash) needs it (issue #397).
		"SELECT id, name, is_admin, created_at, expires_at FROM tokens ORDER BY created_at DESC, id DESC")

	if err != nil {
		return nil, fmt.Errorf("failed to query tokens: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	var tokens []*Token

	for rows.Next() {
		var t Token
		err := rows.Scan(&t.ID, &t.Name, &t.IsAdmin, &t.CreatedAt, expiryScanner{&t.ExpiresAt})
		if err != nil {
			return nil, fmt.Errorf("failed to scan token row: %w", err)
		}
		tokens = append(tokens, &t)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating tokens: %w", err)
	}

	// Return empty slice instead of nil
	if tokens == nil {
		tokens = make([]*Token, 0)
	}

	return tokens, nil
}

// DeleteToken deletes a token and its permissions in one transaction.
// Returns ErrNotFound if the token doesn't exist, and ErrLastAdmin if it is the
// only admin token: without one, the proxy would be back in its bootstrap
// state. The check is part of the delete, so that two admin tokens cannot
// delete each other at the same time.
//
// The permissions are deleted explicitly, not only by the foreign key's
// ON DELETE CASCADE: SQLite ignores that when a connection has foreign keys
// switched off.
func (s *SQLiteStorage) DeleteToken(ctx context.Context, id int64) error {
	tx, err := s.beginChange(ctx)
	if err != nil {
		return fmt.Errorf("failed to delete token: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no effect after a commit

	if _, err := tx.ExecContext(ctx, "DELETE FROM permissions WHERE token_id = ?", id); err != nil {
		return fmt.Errorf("failed to delete permissions of token: %w", err)
	}
	result, err := tx.ExecContext(ctx,
		`DELETE FROM tokens WHERE id = ?
		AND (is_admin = FALSE OR (SELECT COUNT(*) FROM tokens WHERE is_admin = TRUE) > 1)`, id)
	if err != nil {
		return fmt.Errorf("failed to delete token: %w", err)
	}

	// Check rows affected
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM tokens WHERE id = ?)", id).Scan(&exists); err != nil {
			return fmt.Errorf("failed to delete token: %w", err)
		}
		if exists {
			return ErrLastAdmin
		}
		return ErrNotFound
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to delete token: %w", err)
	}
	return nil
}

// HasAnyAdminToken checks if there are any admin tokens.
// Returns true if at least one admin token exists.
//
// Every request needs this. EXISTS stops at the first admin token, normally the
// first token of all. COUNT would read all tokens each time.
func (s *SQLiteStorage) HasAnyAdminToken(ctx context.Context) (bool, error) {
	done, err := s.turns.wait(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to check admin tokens: %w", err)
	}
	defer done()

	stmt, err := s.prepared(ctx, "SELECT EXISTS (SELECT 1 FROM tokens WHERE is_admin = TRUE)") //nolint:sqlclosecheck // kept until Close
	if err != nil {
		return false, fmt.Errorf("failed to check admin tokens: %w", err)
	}
	var exists bool
	if err := stmt.QueryRowContext(ctx).Scan(&exists); err != nil {
		return false, fmt.Errorf("failed to check admin tokens: %w", err)
	}
	return exists, nil
}

// AddPermissionForToken creates a new permission for a token.
// The perm.AllowedActions, perm.RecordTypes and perm.RecordNames are
// JSON-encoded for storage; RecordNames nil becomes NULL.
// Returns the new permission, or ErrDuplicate if the token already has a
// permission for the zone, or ErrNotFound if the token doesn't exist.
func (s *SQLiteStorage) AddPermissionForToken(ctx context.Context, tokenID int64, perm *Permission) (*Permission, error) {
	tx, err := s.beginChange(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to insert permission: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no effect after a commit

	created, err := insertPermission(ctx, tx, tokenID, perm)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to insert permission: %w", err)
	}
	return created, nil
}

// insertPermission is AddPermissionForToken inside a transaction.
func insertPermission(ctx context.Context, tx *change, tokenID int64, perm *Permission) (*Permission, error) {
	// Validate input
	if perm.ZoneID <= 0 {
		return nil, fmt.Errorf("invalid zone ID: must be greater than 0")
	}
	if len(perm.AllowedActions) == 0 {
		return nil, fmt.Errorf("allowed actions cannot be empty")
	}
	if len(perm.RecordTypes) == 0 {
		return nil, fmt.Errorf("record types cannot be empty")
	}
	if perm.RecordNames != nil && len(perm.RecordNames) == 0 {
		return nil, fmt.Errorf("record names cannot be empty")
	}

	// JSON-encode arrays
	allowedActionsJSON, err := marshalStringArray(perm.AllowedActions)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal allowed actions: %w", err)
	}

	recordTypesJSON, err := marshalStringArray(perm.RecordTypes)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal record types: %w", err)
	}

	var recordNames any // NULL
	if perm.RecordNames != nil {
		recordNamesJSON, err := marshalStringArray(perm.RecordNames)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal record names: %w", err)
		}
		recordNames = string(recordNamesJSON)
	}

	// One statement, so that two requests at the same time cannot both find
	// that there is no permission yet. A unique index would be refused by
	// databases of older versions, which can have several.
	result, err := tx.ExecContext(ctx,
		`INSERT INTO permissions (token_id, zone_id, allowed_actions, record_types, record_names)
		SELECT ?, ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM permissions WHERE token_id = ? AND zone_id = ?)`,
		tokenID, perm.ZoneID, string(allowedActionsJSON), string(recordTypesJSON), recordNames, tokenID, perm.ZoneID)
	if sqliteErr, ok := errors.AsType[*sqlite.Error](err); ok && sqliteErr.Code() == sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY {
		return nil, ErrNotFound // no such token
	}
	if err != nil {
		return nil, fmt.Errorf("failed to insert permission: %w", err)
	}
	inserted, err := result.RowsAffected()
	if err != nil { // coverage-ignore: the SQLite driver never fails here
		return nil, fmt.Errorf("failed to get rows affected: %w", err)
	}
	if inserted == 0 {
		return nil, ErrDuplicate
	}

	// Return the inserted ID
	id, err := result.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("failed to get last insert ID: %w", err)
	}

	perm.ID = id
	perm.TokenID = tokenID
	return perm, nil
}

// RemovePermissionForToken deletes a permission by ID, but only if it belongs to the specified token.
// This prevents IDOR (Insecure Direct Object Reference) attacks.
// Returns ErrNotFound if the permission doesn't exist or doesn't belong to the token.
func (s *SQLiteStorage) RemovePermissionForToken(ctx context.Context, tokenID, permID int64) error {
	tx, err := s.beginChange(ctx)
	if err != nil {
		return fmt.Errorf("failed to delete permission: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no effect after a commit

	result, err := tx.ExecContext(ctx,
		"DELETE FROM permissions WHERE id = ? AND token_id = ?",
		permID, tokenID)
	if err != nil {
		return fmt.Errorf("failed to delete permission: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return ErrNotFound
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to delete permission: %w", err)
	}
	return nil
}

// GetPermissionsForToken retrieves all permissions for a token, by ID: if an
// older version stored several for one zone, the first in this list counts.
// Returns empty slice if no permissions exist (not an error).
// The AllowedActions, RecordTypes and RecordNames are JSON-decoded. Record
// names that cannot be read become an empty list, which allows no records.
func (s *SQLiteStorage) GetPermissionsForToken(ctx context.Context, tokenID int64) ([]*Permission, error) {
	done, err := s.turns.wait(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to query permissions: %w", err)
	}
	defer done()

	stmt, err := s.prepared(ctx, //nolint:sqlclosecheck // kept until Close
		"SELECT id, token_id, zone_id, allowed_actions, record_types, record_names FROM permissions WHERE token_id = ? ORDER BY id ASC")
	if err != nil {
		return nil, fmt.Errorf("failed to query permissions: %w", err)
	}
	rows, err := stmt.QueryContext(ctx, tokenID)
	if err != nil {
		return nil, fmt.Errorf("failed to query permissions: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	var permissions []*Permission
	for rows.Next() {
		var p Permission
		var allowedActionsJSON, recordTypesJSON string
		var recordNamesJSON sql.NullString

		if err := rows.Scan(&p.ID, &p.TokenID, &p.ZoneID, &allowedActionsJSON, &recordTypesJSON, &recordNamesJSON); err != nil {
			return nil, fmt.Errorf("failed to scan permission row: %w", err)
		}

		// JSON-decode arrays
		if err := unmarshalStringArray(allowedActionsJSON, &p.AllowedActions); err != nil {
			return nil, fmt.Errorf("failed to unmarshal allowed actions: %w", err)
		}

		if err := unmarshalStringArray(recordTypesJSON, &p.RecordTypes); err != nil {
			return nil, fmt.Errorf("failed to unmarshal record types: %w", err)
		}

		if recordNamesJSON.Valid {
			if err := unmarshalStringArray(recordNamesJSON.String, &p.RecordNames); err != nil || p.RecordNames == nil {
				p.RecordNames = []string{} // nil would mean no limit
			}
		}

		permissions = append(permissions, &p)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating permission rows: %w", err)
	}

	// Return empty slice if no permissions (not nil)
	if permissions == nil {
		permissions = []*Permission{}
	}

	return permissions, nil
}

// marshalStringArray is a helper to marshal a string array to JSON.
func marshalStringArray(arr []string) ([]byte, error) {
	return json.Marshal(arr)
}

// unmarshalStringArray is a helper to unmarshal a JSON string array.
func unmarshalStringArray(data string, arr *[]string) error {
	return json.Unmarshal([]byte(data), arr)
}

// expiryScanner scans a nullable expires_at column into a *time.Time field:
// NULL becomes nil (never expires), any other value a pointer to the time.
type expiryScanner struct{ dst **time.Time }

// Scan implements sql.Scanner.
func (e expiryScanner) Scan(src any) error {
	var nt sql.NullTime
	if err := nt.Scan(src); err != nil {
		return err
	}
	if !nt.Valid {
		*e.dst = nil
		return nil
	}
	t := nt.Time
	*e.dst = &t
	return nil
}
