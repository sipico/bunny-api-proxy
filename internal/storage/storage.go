// Package storage keeps the proxy's tokens and their permissions in a SQLite
// database.
//
// A token is stored as its SHA-256 hash, never as text, so it cannot be shown
// again. A permission gives a scoped token actions and record types in one
// zone. The bunny.net API key is not stored: it comes from the configuration
// and stays in memory.
//
// The packages that use SQLiteStorage define the interfaces that they need.
// All operations are safe for concurrent use by multiple goroutines.
package storage
