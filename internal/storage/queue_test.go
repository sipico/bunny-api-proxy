package storage

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// waiting starts n goroutines that call read, one after the other, while a
// change holds the connection. Then it ends the change, and returns the numbers
// of the goroutines in the order in which they had their answer. After the
// readers, also starts, if it is not nil: its number is n.
func waiting(t *testing.T, n int, read, also func(context.Context, *SQLiteStorage) error) (order []int) {
	t.Helper()
	s, err := New(filepath.Join(t.TempDir(), "proxy.db"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.CreateToken(t.Context(), "acme", false, "hash"); err != nil {
		t.Fatalf("CreateToken: %v", err)
	}

	tx, err := s.beginChange(t.Context())
	if err != nil {
		t.Fatalf("beginChange: %v", err)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := func(i int, f func(context.Context, *SQLiteStorage) error) {
		wg.Go(func() {
			err := f(t.Context(), s)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("caller %d: %v", i, err)
			}
			order = append(order, i)
		})
		synctest.Wait() // it waits for the change now
	}
	for i := range n {
		start(i, read)
	}
	if also != nil {
		start(n, also)
	}
	if err := tx.Rollback(); err != nil {
		t.Errorf("Rollback: %v", err)
	}
	wg.Wait()
	return order
}

// TestReadsInOrder verifies that who comes first is served first. Without that,
// requests failed under heavy load, because they waited until their deadline
// while thousands of newer ones were served.
func TestReadsInOrder(t *testing.T) {
	t.Parallel()
	for name, read := range map[string]func(context.Context, *SQLiteStorage) error{
		"GetTokenByHash": func(ctx context.Context, s *SQLiteStorage) error {
			_, err := s.GetTokenByHash(ctx, "hash")
			return err
		},
		"GetTokenByID": func(ctx context.Context, s *SQLiteStorage) error {
			_, err := s.GetTokenByID(ctx, 1)
			return err
		},
		"ListTokens": func(ctx context.Context, s *SQLiteStorage) error {
			_, err := s.ListTokens(ctx)
			return err
		},
		"HasAnyAdminToken": func(ctx context.Context, s *SQLiteStorage) error {
			_, err := s.HasAnyAdminToken(ctx)
			return err
		},
		"GetPermissionsForToken": func(ctx context.Context, s *SQLiteStorage) error {
			_, err := s.GetPermissionsForToken(ctx, 1)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const readers = 500
				for position, i := range waiting(t, readers, read, nil) {
					// Not exact: the next one can be faster to note its answer.
					if off := position - i; off > readers/5 || off < -readers/5 {
						t.Fatalf("caller %d of %d was answered as number %d", i, readers, position)
					}
				}
			})
		})
	}
}

// TestPingDoesNotWaitForAll verifies that a readiness check is answered soon
// when many requests wait: the database works, it is only busy.
func TestPingDoesNotWaitForAll(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const readers = 1000
		order := waiting(t, readers, func(ctx context.Context, s *SQLiteStorage) error {
			_, err := s.GetTokenByHash(ctx, "hash")
			return err
		}, func(ctx context.Context, s *SQLiteStorage) error { return s.Ping(ctx) })
		for position, i := range order {
			// Each time, Ping has one competitor: 1 in 2^50 is beyond this.
			if i == readers && position > 50 {
				t.Errorf("Ping was answered after %d requests", position)
			}
		}
	})
}

// TestQueueWaitEnds verifies that a caller whose context ends stops waiting,
// that every method then says so, and that the others keep their turn.
func TestQueueWaitEnds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s, err := New(filepath.Join(t.TempDir(), "proxy.db"))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = s.Close() }()
		tx, err := s.beginChange(t.Context())
		if err != nil {
			t.Fatalf("beginChange: %v", err)
		}
		perm := &Permission{ZoneID: 1, AllowedActions: []string{"list_records"}, RecordTypes: []string{"TXT"}}
		for name, call := range map[string]func(context.Context) error{
			"CreateToken":              func(ctx context.Context) error { _, err := s.CreateToken(ctx, "a", true, "h"); return err },
			"CreateFirstAdminToken":    func(ctx context.Context) error { _, err := s.CreateFirstAdminToken(ctx, "a", "h"); return err },
			"GetTokenByHash":           func(ctx context.Context) error { _, err := s.GetTokenByHash(ctx, "h"); return err },
			"GetTokenByID":             func(ctx context.Context) error { _, err := s.GetTokenByID(ctx, 1); return err },
			"ListTokens":               func(ctx context.Context) error { _, err := s.ListTokens(ctx); return err },
			"DeleteToken":              func(ctx context.Context) error { return s.DeleteToken(ctx, 1) },
			"HasAnyAdminToken":         func(ctx context.Context) error { _, err := s.HasAnyAdminToken(ctx); return err },
			"AddPermissionForToken":    func(ctx context.Context) error { _, err := s.AddPermissionForToken(ctx, 1, perm); return err },
			"RemovePermissionForToken": func(ctx context.Context) error { return s.RemovePermissionForToken(ctx, 1, 1) },
			"GetPermissionsForToken":   func(ctx context.Context) error { _, err := s.GetPermissionsForToken(ctx, 1); return err },
			"Ping":                     s.Ping,
		} {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			if err := call(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s: %v, want the error of the context", name, err)
			}
			cancel()
		}

		// A second Ping waits for the first, not for the connection.
		first, cancelFirst := context.WithCancel(t.Context())
		firstDone := make(chan error)
		go func() { firstDone <- s.Ping(first) }()
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := s.Ping(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("second Ping: %v, want the error of the context", err)
		}
		cancelFirst()
		if err := <-firstDone; !errors.Is(err, context.Canceled) {
			t.Errorf("first Ping: %v, want the error of the context", err)
		}

		// Nobody took a turn with them.
		if err := tx.Rollback(); err != nil {
			t.Errorf("Rollback: %v", err)
		}
		if _, err := s.CreateToken(t.Context(), "acme", false, "hash"); err != nil {
			t.Errorf("CreateToken after the change: %v", err)
		}
		if err := s.Ping(t.Context()); err != nil {
			t.Errorf("Ping after the change: %v", err)
		}
	})
}
