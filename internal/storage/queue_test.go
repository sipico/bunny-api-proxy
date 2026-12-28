package storage

import (
	"context"
	"errors"
	"fmt"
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

// TestInOrder verifies that who comes first is served first. Without that,
// requests failed under heavy load, because they waited until their deadline
// while thousands of newer ones were served.
func TestInOrder(t *testing.T) {
	t.Parallel()
	for name, call := range map[string]func(context.Context, *SQLiteStorage) error{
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
		"CreateFirstAdminToken": func(ctx context.Context, s *SQLiteStorage) error {
			if _, err := s.CreateFirstAdminToken(ctx, "admin", "admin"); !errors.Is(err, ErrAdminExists) {
				return err
			}
			return nil
		},
		"a change": func(ctx context.Context, s *SQLiteStorage) error {
			if err := s.DeleteToken(ctx, 1000); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("DeleteToken: %w", err)
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const callers = 500
				for position, i := range waiting(t, callers, call, nil) {
					// Not exact: the next one can be faster to note its answer.
					if off := position - i; off > callers/5 || off < -callers/5 {
						t.Fatalf("caller %d of %d was answered as number %d", i, callers, position)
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

// endedLate is a request that ended just after its change got its turn: Done
// did not tell the change to stop waiting.
type endedLate struct{ context.Context }

func (endedLate) Done() <-chan struct{} { return nil }
func (endedLate) Err() error            { return context.Canceled }

// TestForRequest verifies that no change is made if its request ends before the
// change is stored: while it waits for its turn, or later, such as while another
// process writes. The turn must be given back.
func TestForRequest(t *testing.T) {
	t.Parallel()
	perm := func(zone int64) *Permission {
		return &Permission{ZoneID: zone, AllowedActions: []string{"list_records"}, RecordTypes: []string{"TXT"}}
	}
	ended, end := context.WithCancel(t.Context())
	end()
	for name, request := range map[string]context.Context{"while waiting": ended, "after its turn": endedLate{t.Context()}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, err := New(filepath.Join(t.TempDir(), "proxy.db"))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer func() { _ = s.Close() }()
			token, err := s.CreateTokenWithPermissions(t.Context(), "acme", false, "hash", nil, []*Permission{perm(1)})
			if err != nil {
				t.Fatalf("CreateTokenWithPermissions: %v", err)
			}
			perms, err := s.GetPermissionsForToken(t.Context(), token.ID)
			if err != nil || len(perms) != 1 {
				t.Fatalf("%d permissions, %v", len(perms), err)
			}

			ctx := ForRequest(t.Context(), request)
			for change, run := range map[string]func() error{
				"create token":       func() error { _, err := s.CreateToken(ctx, "new", false, "new"); return err },
				"create first admin": func() error { _, err := s.CreateFirstAdminToken(ctx, "admin", "admin"); return err },
				"delete token":       func() error { return s.DeleteToken(ctx, token.ID) },
				"add permission":     func() error { _, err := s.AddPermissionForToken(ctx, token.ID, perm(2)); return err },
				"delete permission":  func() error { return s.RemovePermissionForToken(ctx, token.ID, perms[0].ID) },
			} {
				if err := run(); !errors.Is(err, context.Canceled) {
					t.Errorf("%s: %v, want %v", change, err, context.Canceled)
				}
				if len(s.turns) != 0 {
					t.Fatalf("%s did not give its turn back", change)
				}
			}

			if tokens, err := s.ListTokens(t.Context()); err != nil || len(tokens) != 1 {
				t.Errorf("%d tokens, %v, want 1", len(tokens), err)
			}
			if perms, err := s.GetPermissionsForToken(t.Context(), token.ID); err != nil || len(perms) != 1 || perms[0].ZoneID != 1 {
				t.Errorf("permissions %v, %v, want the one of zone 1", perms, err)
			}
		})
	}
}

// TestChangeTurn verifies that a change has its turn until it ends, and that
// one that cannot start gives its turn back: otherwise no request would ever
// get the database again.
func TestChangeTurn(t *testing.T) {
	t.Parallel()
	s, err := New(filepath.Join(t.TempDir(), "proxy.db"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()
	for name, end := range map[string]func(*change) error{"Commit": (*change).Commit, "Rollback": (*change).Rollback} {
		tx, err := s.beginChange(t.Context())
		if err != nil {
			t.Fatalf("beginChange: %v", err)
		}
		if len(s.turns) != 1 {
			t.Errorf("%s: the change has no turn", name)
		}
		if err := end(tx); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if len(s.turns) != 0 {
			t.Fatalf("%s did not end the turn", name)
		}
	}

	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for range 50 { // half of them get a turn, and then cannot start
		if _, err := s.beginChange(ended); !errors.Is(err, context.Canceled) {
			t.Fatalf("beginChange with a context that has ended: %v", err)
		}
		if len(s.turns) != 0 {
			t.Fatal("a change that could not start kept its turn")
		}
	}
	if _, err := s.beginChange(ByAdmin(t.Context(), 1)); !errors.Is(err, ErrActorGone) {
		t.Errorf("beginChange for a token that does not exist: %v", err)
	}
	if len(s.turns) != 0 {
		t.Error("a change that was refused kept its turn")
	}
}
