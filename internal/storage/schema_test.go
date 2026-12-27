package storage

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	_ "modernc.org/sqlite"
)

// initSchema brings an open database to the current schema version.
func initSchema(db *sql.DB) error {
	_, err := migrateDB(context.Background(), db, migrations, "")
	return err
}

// TestInitSchema verifies that initSchema creates all required tables and indexes.
func TestInitSchema(t *testing.T) {
	t.Parallel()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	defer db.Close()

	// Call initSchema
	if err := initSchema(db); err != nil {
		t.Fatalf("initSchema failed: %v", err)
	}

	// Verify all tables exist
	tables := []string{"tokens", "permissions"}
	for _, table := range tables {
		query := "SELECT name FROM sqlite_master WHERE type='table' AND name=?"
		var name string
		if err := db.QueryRow(query, table).Scan(&name); err != nil {
			t.Errorf("table %s not found: %v", table, err)
		}
	}

	// Verify all indexes exist
	indexes := []string{
		"idx_tokens_key_hash",
		"idx_permissions_token_id",
	}
	for _, idx := range indexes {
		query := "SELECT name FROM sqlite_master WHERE type='index' AND name=?"
		var name string
		if err := db.QueryRow(query, idx).Scan(&name); err != nil {
			t.Errorf("index %s not found: %v", idx, err)
		}
	}
}

// TestInitSchemaIdempotent verifies that initSchema can be called multiple times without errors.
func TestInitSchemaIdempotent(t *testing.T) {
	t.Parallel()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	defer db.Close()

	// Call initSchema multiple times
	for i := range 3 {
		if err := initSchema(db); err != nil {
			t.Fatalf("initSchema call %d failed: %v", i+1, err)
		}
	}

	// Verify tables still exist
	query := "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('tokens', 'permissions')"
	var count int
	if err := db.QueryRow(query).Scan(&count); err != nil {
		t.Fatalf("failed to query tables: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 tables, got %d", count)
	}
}

// TestForeignKeyCascadeDelete verifies that deleting a token cascades to permissions.
func TestForeignKeyCascadeDelete(t *testing.T) {
	t.Parallel()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	defer db.Close()

	if err := initSchema(db); err != nil {
		t.Fatalf("initSchema failed: %v", err)
	}

	// Insert a token
	result, err := db.Exec("INSERT INTO tokens (key_hash, name, is_admin) VALUES (?, ?, ?)", "test_hash", "test_token", false)
	if err != nil {
		t.Fatalf("failed to insert token: %v", err)
	}

	tokenID, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("failed to get last insert ID: %v", err)
	}

	// Insert a permission for the token
	_, err = db.Exec("INSERT INTO permissions (token_id, zone_id, allowed_actions, record_types) VALUES (?, ?, ?, ?)",
		tokenID, 1, "read,write", "A,AAAA")
	if err != nil {
		t.Fatalf("failed to insert permission: %v", err)
	}

	// Verify permission exists
	var permCount int
	if err := db.QueryRow("SELECT COUNT(*) FROM permissions WHERE token_id = ?", tokenID).Scan(&permCount); err != nil {
		t.Fatalf("failed to query permissions: %v", err)
	}
	if permCount != 1 {
		t.Errorf("expected 1 permission, got %d", permCount)
	}

	// Delete the token
	if _, err := db.Exec("DELETE FROM tokens WHERE id = ?", tokenID); err != nil {
		t.Fatalf("failed to delete token: %v", err)
	}

	// Verify permissions are cascaded deleted
	if err := db.QueryRow("SELECT COUNT(*) FROM permissions WHERE token_id = ?", tokenID).Scan(&permCount); err != nil {
		t.Fatalf("failed to query permissions: %v", err)
	}
	if permCount != 0 {
		t.Errorf("expected 0 permissions after cascade delete, got %d", permCount)
	}
}

// TestForeignKeyConstraint verifies that inserting a permission with non-existent token fails.
func TestForeignKeyConstraint(t *testing.T) {
	t.Parallel()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	defer db.Close()

	if err := initSchema(db); err != nil {
		t.Fatalf("initSchema failed: %v", err)
	}

	// Try to insert a permission with non-existent token_id
	// This should fail due to foreign key constraint
	_, err = db.Exec("INSERT INTO permissions (token_id, zone_id, allowed_actions, record_types) VALUES (?, ?, ?, ?)",
		999, 1, "read,write", "A,AAAA")

	if err == nil {
		t.Error("expected foreign key constraint error, but insert succeeded")
	}
}

// TestTokensTableStructure verifies the tokens table has correct schema.
func TestTokensTableStructure(t *testing.T) {
	t.Parallel()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	defer db.Close()

	if err := initSchema(db); err != nil {
		t.Fatalf("initSchema failed: %v", err)
	}

	// Query table info
	rows, err := db.Query("PRAGMA table_info(tokens)")
	if err != nil {
		t.Fatalf("failed to query tokens table info: %v", err)
	}
	defer rows.Close()

	columns := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name string
		var ctype string
		var notnull int
		var dfltValue sql.NullString
		var pk int

		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk); err != nil {
			t.Fatalf("failed to scan column info: %v", err)
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("failed to read rows: %v", err)
	}

	// Verify required columns exist
	requiredColumns := []string{"id", "key_hash", "name", "is_admin", "created_at", "expires_at"}
	for _, col := range requiredColumns {
		if !columns[col] {
			t.Errorf("tokens table missing column: %s", col)
		}
	}
}

// TestPermissionsTableStructure verifies the permissions table has correct schema.
func TestPermissionsTableStructure(t *testing.T) {
	t.Parallel()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	defer db.Close()

	if err := initSchema(db); err != nil {
		t.Fatalf("initSchema failed: %v", err)
	}

	// Query table info
	rows, err := db.Query("PRAGMA table_info(permissions)")
	if err != nil {
		t.Fatalf("failed to query permissions table info: %v", err)
	}
	defer rows.Close()

	columns := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name string
		var ctype string
		var notnull int
		var dfltValue sql.NullString
		var pk int

		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk); err != nil {
			t.Fatalf("failed to scan column info: %v", err)
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("failed to read rows: %v", err)
	}

	// Verify required columns exist
	requiredColumns := []string{"id", "token_id", "zone_id", "allowed_actions", "record_types", "created_at"}
	for _, col := range requiredColumns {
		if !columns[col] {
			t.Errorf("permissions table missing column: %s", col)
		}
	}
}

// TestInitSchemaWithClosedDB verifies that initSchema handles database errors.
func TestInitSchemaWithClosedDB(t *testing.T) {
	t.Parallel()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}

	// Close the database immediately
	db.Close()

	// Try to initialize schema on closed DB
	err = initSchema(db)
	if err == nil {
		t.Error("expected error for closed database, got nil")
	}
}

// TestInitSchemaMultipleCalls verifies that initSchema maintains consistency.
func TestInitSchemaMultipleCalls(t *testing.T) {
	t.Parallel()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	defer db.Close()

	// Initialize schema
	if err := initSchema(db); err != nil {
		t.Fatalf("first initSchema failed: %v", err)
	}

	// Insert test data
	result, err := db.Exec("INSERT INTO tokens (key_hash, name, is_admin) VALUES (?, ?, ?)", "hash1", "key1", false)
	if err != nil {
		t.Fatalf("failed to insert token: %v", err)
	}

	tokenID, _ := result.LastInsertId()

	// Call initSchema again (should be idempotent)
	if err := initSchema(db); err != nil {
		t.Fatalf("second initSchema failed: %v", err)
	}

	// Verify data is still there
	var name string
	if err := db.QueryRow("SELECT name FROM tokens WHERE id = ?", tokenID).Scan(&name); err != nil {
		t.Errorf("data lost after second initSchema: %v", err)
	}
	if name != "key1" {
		t.Errorf("data corrupted: expected 'key1', got '%s'", name)
	}
}

// TestInitSchemaUniqueConstraints verifies that unique constraints are enforced.
func TestInitSchemaUniqueConstraints(t *testing.T) {
	t.Parallel()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	defer db.Close()

	if err := initSchema(db); err != nil {
		t.Fatalf("initSchema failed: %v", err)
	}

	// Insert first token
	_, err = db.Exec("INSERT INTO tokens (key_hash, name, is_admin) VALUES (?, ?, ?)", "unique_hash", "key1", false)
	if err != nil {
		t.Fatalf("failed to insert first token: %v", err)
	}

	// Try to insert duplicate key_hash
	_, err = db.Exec("INSERT INTO tokens (key_hash, name, is_admin) VALUES (?, ?, ?)", "unique_hash", "key2", false)
	if err == nil {
		t.Error("expected constraint error for duplicate key_hash, got nil")
	}
}

// TestSchemaPermissionsInsert verifies that we can insert and retrieve permissions.
func TestSchemaPermissionsInsert(t *testing.T) {
	t.Parallel()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	defer db.Close()

	if err := initSchema(db); err != nil {
		t.Fatalf("initSchema failed: %v", err)
	}

	// Insert a token
	tokenResult, err := db.Exec("INSERT INTO tokens (key_hash, name, is_admin) VALUES (?, ?, ?)", "hash1", "key1", false)
	if err != nil {
		t.Fatalf("failed to insert token: %v", err)
	}

	tokenID, _ := tokenResult.LastInsertId()

	// Insert permission
	_, err = db.Exec("INSERT INTO permissions (token_id, zone_id, allowed_actions, record_types) VALUES (?, ?, ?, ?)",
		tokenID, 123, "read", "A,AAAA,TXT")
	if err != nil {
		t.Fatalf("failed to insert permission: %v", err)
	}

	// Verify permission exists
	var perm string
	if err := db.QueryRow("SELECT allowed_actions FROM permissions WHERE token_id = ? AND zone_id = ?", tokenID, 123).Scan(&perm); err != nil {
		t.Errorf("permission not found: %v", err)
	}
	if perm != "read" {
		t.Errorf("permission mismatch: expected 'read', got '%s'", perm)
	}
}

// TestSchemaTokensInsert verifies that we can insert and retrieve tokens.
func TestSchemaTokensInsert(t *testing.T) {
	t.Parallel()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	defer db.Close()

	if err := initSchema(db); err != nil {
		t.Fatalf("initSchema failed: %v", err)
	}

	// Insert a regular scoped token
	result, err := db.Exec("INSERT INTO tokens (key_hash, name, is_admin) VALUES (?, ?, ?)", "hash_1", "token1", false)
	if err != nil {
		t.Fatalf("failed to insert token: %v", err)
	}

	tokenID, _ := result.LastInsertId()

	// Verify token exists
	var name string
	var isAdmin bool
	if err := db.QueryRow("SELECT name, is_admin FROM tokens WHERE id = ?", tokenID).Scan(&name, &isAdmin); err != nil {
		t.Errorf("token not found: %v", err)
	}
	if name != "token1" {
		t.Errorf("token name mismatch: expected 'token1', got '%s'", name)
	}
	if isAdmin != false {
		t.Errorf("is_admin mismatch: expected false, got %v", isAdmin)
	}

	// Insert an admin token
	adminResult, err := db.Exec("INSERT INTO tokens (key_hash, name, is_admin) VALUES (?, ?, ?)", "admin_hash_1", "admin1", true)
	if err != nil {
		t.Fatalf("failed to insert admin token: %v", err)
	}

	adminID, _ := adminResult.LastInsertId()

	// Verify admin token exists
	var adminName string
	var adminFlag bool
	if err := db.QueryRow("SELECT name, is_admin FROM tokens WHERE id = ?", adminID).Scan(&adminName, &adminFlag); err != nil {
		t.Errorf("admin token not found: %v", err)
	}
	if adminName != "admin1" {
		t.Errorf("admin token name mismatch: expected 'admin1', got '%s'", adminName)
	}
	if adminFlag != true {
		t.Errorf("is_admin mismatch: expected true, got %v", adminFlag)
	}
}

// TestSchemaIndexUsage verifies that indexes can be queried.
func TestSchemaIndexUsage(t *testing.T) {
	t.Parallel()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	defer db.Close()

	if err := initSchema(db); err != nil {
		t.Fatalf("initSchema failed: %v", err)
	}

	// Insert multiple tokens
	for i := range 5 {
		_, err := db.Exec("INSERT INTO tokens (key_hash, name, is_admin) VALUES (?, ?, ?)", fmt.Sprintf("hash_%d", i), fmt.Sprintf("key_%d", i), false)
		if err != nil {
			t.Fatalf("failed to insert token %d: %v", i, err)
		}
	}

	// Query by index (should be fast due to idx_tokens_key_hash)
	var name string
	if err := db.QueryRow("SELECT name FROM tokens WHERE key_hash = ?", "hash_2").Scan(&name); err != nil {
		t.Errorf("failed to query by index: %v", err)
	}
	if name != "key_2" {
		t.Errorf("expected 'key_2', got '%s'", name)
	}
}
