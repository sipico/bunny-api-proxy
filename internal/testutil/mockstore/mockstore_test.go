package mockstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/admin"
	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// The interfaces of the packages that use MockStorage.
var (
	_ admin.Storage          = (*MockStorage)(nil)
	_ auth.TokenStore        = (*MockStorage)(nil)
	_ auth.AdminTokenChecker = (*MockStorage)(nil)
)

// TestMockStorage_DefaultBehavior verifies default return values when no function fields are set.
func TestMockStorage_DefaultBehavior(t *testing.T) {
	t.Parallel()
	mock := &MockStorage{}
	ctx := context.Background()

	// Test GetTokenByHash default
	_, err := mock.GetTokenByHash(ctx, "hash")
	if !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("GetTokenByHash default should return ErrNotFound, got %v", err)
	}

	// Test ListTokens default
	tokens, err := mock.ListTokens(ctx)
	if err != nil {
		t.Errorf("ListTokens default should not return error, got %v", err)
	}
	if tokens == nil {
		t.Error("ListTokens default should return empty slice, not nil")
	}
	if len(tokens) != 0 {
		t.Errorf("ListTokens default should return empty slice, got %d items", len(tokens))
	}

	// Test HasAnyAdminToken default
	hasAdmin, err := mock.HasAnyAdminToken(ctx)
	if err != nil {
		t.Errorf("HasAnyAdminToken default should not return error, got %v", err)
	}
	if hasAdmin {
		t.Error("HasAnyAdminToken default should return false")
	}
}

// TestMockStorage_CustomBehavior verifies custom function fields work correctly.
func TestMockStorage_CustomBehavior(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	mock := &MockStorage{}

	// Test custom error
	customErr := storage.ErrDuplicate
	mock.GetTokenByHashFunc = func(ctx context.Context, keyHash string) (*storage.Token, error) {
		return nil, customErr
	}

	_, err := mock.GetTokenByHash(ctx, "anything")
	if !errors.Is(err, customErr) {
		t.Errorf("GetTokenByHash should return custom error %v, got %v", customErr, err)
	}
}

// TestMockStorage_UnifiedTokenMethods verifies unified token methods work correctly.
func TestMockStorage_UnifiedTokenMethods(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mock := &MockStorage{}

	// Test GetTokenByID default
	_, err := mock.GetTokenByID(ctx, 123)
	if !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("GetTokenByID default should return ErrNotFound, got %v", err)
	}

	// Test DeleteToken default
	if err := mock.DeleteToken(ctx, 123); err != nil {
		t.Errorf("DeleteToken default should not error, got %v", err)
	}
}

// TestMockStorage_PermissionMethods verifies permission methods work correctly.
func TestMockStorage_PermissionMethods(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mock := &MockStorage{}

	// Test AddPermissionForToken default
	perm := &storage.Permission{ZoneID: 123, AllowedActions: []string{"list"}}
	result, err := mock.AddPermissionForToken(ctx, 1, perm)
	if err != nil {
		t.Errorf("AddPermissionForToken default should not error, got %v", err)
	}
	if result == nil {
		t.Fatal("AddPermissionForToken default should return permission")
	}
	if result.ID != 1 || result.TokenID != 1 {
		t.Errorf("AddPermissionForToken should set ID and TokenID, got ID=%d TokenID=%d", result.ID, result.TokenID)
	}

	// Test RemovePermissionForToken default
	if err := mock.RemovePermissionForToken(ctx, 1, 1); err != nil {
		t.Errorf("RemovePermissionForToken default should not error, got %v", err)
	}

	// Test GetPermissionsForToken default
	perms, err := mock.GetPermissionsForToken(ctx, 1)
	if err != nil {
		t.Errorf("GetPermissionsForToken default should not error, got %v", err)
	}
	if perms == nil {
		t.Error("GetPermissionsForToken default should return slice, not nil")
	}
	if len(perms) != 0 {
		t.Errorf("GetPermissionsForToken default should return empty slice, got %d items", len(perms))
	}
}

// TestMockStorage_LifecycleMethods verifies lifecycle methods work correctly.
func TestMockStorage_LifecycleMethods(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mock := &MockStorage{}

	// Test Ping default
	if err := mock.Ping(ctx); err != nil {
		t.Errorf("Ping default should not error, got %v", err)
	}

	// Test Close default
	if err := mock.Close(); err != nil {
		t.Errorf("Close default should not error, got %v", err)
	}
}

// TestMockStorage_CustomFunctions verifies custom function implementations.
func TestMockStorage_CustomFunctions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	customErr := storage.ErrNotFound
	customToken := &storage.Token{ID: 99, Name: "custom"}
	customPerms := []*storage.Permission{{ID: 1, TokenID: 1}}

	mock := &MockStorage{
		GetTokenByIDFunc: func(ctx context.Context, id int64) (*storage.Token, error) {
			return customToken, customErr
		},
		DeleteTokenFunc: func(ctx context.Context, id int64) error {
			return customErr
		},
		ListTokensFunc: func(ctx context.Context) ([]*storage.Token, error) {
			return []*storage.Token{customToken}, customErr
		},
		AddPermissionForTokenFunc: func(ctx context.Context, tokenID int64, perm *storage.Permission) (*storage.Permission, error) {
			return &storage.Permission{ID: 99, TokenID: tokenID}, customErr
		},
		RemovePermissionForTokenFunc: func(ctx context.Context, tokenID, permID int64) error {
			return customErr
		},
		GetPermissionsForTokenFunc: func(ctx context.Context, tokenID int64) ([]*storage.Permission, error) {
			return customPerms, customErr
		},
		PingFunc: func(ctx context.Context) error {
			return customErr
		},
		CloseFunc: func() error {
			return customErr
		},
		HasAnyAdminTokenFunc: func(ctx context.Context) (bool, error) {
			return true, customErr
		},
	}

	// Test all custom functions
	if token, err := mock.GetTokenByID(ctx, 1); token != customToken || !errors.Is(err, customErr) {
		t.Error("GetTokenByID custom function not called")
	}

	if err := mock.DeleteToken(ctx, 1); !errors.Is(err, customErr) {
		t.Error("DeleteToken custom function not called")
	}

	if tokens, err := mock.ListTokens(ctx); len(tokens) != 1 || !errors.Is(err, customErr) {
		t.Error("ListTokens custom function not called")
	}

	if perm, err := mock.AddPermissionForToken(ctx, 1, &storage.Permission{}); perm.ID != 99 || !errors.Is(err, customErr) {
		t.Error("AddPermissionForToken custom function not called")
	}

	if err := mock.RemovePermissionForToken(ctx, 1, 1); !errors.Is(err, customErr) {
		t.Error("RemovePermissionForToken custom function not called")
	}

	if perms, err := mock.GetPermissionsForToken(ctx, 1); len(perms) != 1 || !errors.Is(err, customErr) {
		t.Error("GetPermissionsForToken custom function not called")
	}

	if err := mock.Ping(ctx); !errors.Is(err, customErr) {
		t.Error("Ping custom function not called")
	}

	if err := mock.Close(); !errors.Is(err, customErr) {
		t.Error("Close custom function not called")
	}

	if has, err := mock.HasAnyAdminToken(ctx); !has || !errors.Is(err, customErr) {
		t.Error("HasAnyAdminToken custom function not called")
	}
}

func TestCreateTokens(t *testing.T) {
	t.Parallel()
	expires := time.Now().Add(time.Hour)

	m := &MockStorage{}
	tok, err := m.CreateTokenWithPermissions(context.Background(), "n", false, "h", &expires, nil)
	if err != nil || tok.Name != "n" || tok.IsAdmin || tok.KeyHash != "h" || tok.ExpiresAt != &expires {
		t.Errorf("default token: %+v, %v", tok, err)
	}
	tok, err = m.CreateFirstAdminToken(context.Background(), "n", "h")
	if err != nil || tok.Name != "n" || !tok.IsAdmin || tok.KeyHash != "h" {
		t.Errorf("default first admin token: %+v, %v", tok, err)
	}

	// Custom functions are used when set.
	m = &MockStorage{
		CreateTokenWithPermissionsFunc: func(_ context.Context, _ string, _ bool, _ string, _ *time.Time, perms []*storage.Permission) (*storage.Token, error) {
			return &storage.Token{ID: int64(len(perms))}, storage.ErrDuplicate
		},
		CreateFirstAdminTokenFunc: func(context.Context, string, string) (*storage.Token, error) {
			return nil, storage.ErrAdminExists
		},
	}
	tok, err = m.CreateTokenWithPermissions(context.Background(), "n", true, "h", nil, make([]*storage.Permission, 3))
	if !errors.Is(err, storage.ErrDuplicate) || tok.ID != 3 {
		t.Errorf("custom token: %+v, %v", tok, err)
	}
	if _, err := m.CreateFirstAdminToken(context.Background(), "n", "h"); !errors.Is(err, storage.ErrAdminExists) {
		t.Errorf("custom first admin token: %v", err)
	}
}
