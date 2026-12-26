package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// ErrRecheck means that a token could not be checked again before a change,
// for example because the database does not answer.
var ErrRecheck = errors.New("auth: cannot check the token again")

// RefusedError means that a token may no longer make the change that its
// request started with. Status and Message are the answer that a new request
// would get. Log and Attrs are for the log.
type RefusedError struct {
	Status  int
	Reason  Reason
	Message string
	Log     string
	Attrs   []any
}

// Error implements the error interface for RefusedError.
func (e *RefusedError) Error() string { return "auth: " + e.Message }

// NotSent tells bunny.RetryTransport that this attempt was not sent.
func (e *RefusedError) NotSent() bool { return true }

// recheck is what is needed to check the token of a running request again.
type recheck struct {
	tokens TokenStore
	token  *storage.Token

	// The permission of a scoped token that allowed the request. A permission
	// never changes, and its ID is never used again: it exists or it does not.
	action               Action
	zoneID, permissionID int64
}

// withUsedPermission stores which permission allowed the request of a scoped
// token. Without it, stillAllowed refuses every change of such a token.
func withUsedPermission(ctx context.Context, keyInfo *KeyInfo, req *Request) context.Context {
	check, ok := ctx.Value(recheckKey).(*recheck)
	perm := findZonePermission(keyInfo, req.ZoneID)
	if !ok || perm == nil {
		return ctx
	}
	used := *check
	used.action, used.zoneID, used.permissionID = req.Action, req.ZoneID, perm.ID
	return context.WithValue(ctx, recheckKey, &used)
}

// stillAllowed checks that the token of the request exists and has not
// expired, and for a scoped token that it still has the permission that
// allowed the request. It returns a *RefusedError if not, and ErrRecheck if it
// cannot know.
func stillAllowed(ctx context.Context) error {
	check, ok := ctx.Value(recheckKey).(*recheck)
	if !ok {
		return fmt.Errorf("%w: the request has no token", ErrRecheck)
	}
	token, err := check.tokens.GetTokenByHash(ctx, check.token.KeyHash)
	if errors.Is(err, storage.ErrNotFound) {
		return &RefusedError{Status: http.StatusUnauthorized, Reason: ReasonInvalid, Message: "invalid API key",
			Log: "token deleted while its request was running"}
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRecheck, err)
	}
	if token.IsExpired(time.Now()) {
		return &RefusedError{Status: http.StatusUnauthorized, Reason: ReasonExpired, Message: "token expired",
			Log: "token expired while its request was running", Attrs: []any{"expired_at", token.ExpiresAt}}
	}
	if token.IsAdmin {
		return nil
	}
	perms, err := check.tokens.GetPermissionsForToken(ctx, token.ID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRecheck, err)
	}
	perm := findZonePermission(&KeyInfo{Permissions: perms}, check.zoneID)
	if perm == nil || perm.ID != check.permissionID {
		return &RefusedError{Status: http.StatusForbidden, Reason: ReasonDenied, Message: "permission denied",
			Log: "permission deleted while a request was using it", Attrs: []any{"action", string(check.action), "zone_id", check.zoneID}}
	}
	return nil
}

// ChangeGuard is an http.RoundTripper for the requests to bunny.net. Just
// before it sends one that can change something, it checks the token of the
// client's request again: reading the body and looking up the zone take time,
// and the token can be deleted meanwhile (issue #563). All methods except GET
// and HEAD count as a change, so a new endpoint is covered too.
//
// It belongs inside the retries, so that a delete is not repeated either. An
// earlier attempt may then have been carried out.
type ChangeGuard struct {
	Transport http.RoundTripper
}

// RoundTrip implements http.RoundTripper.
func (g *ChangeGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		if err := stillAllowed(req.Context()); err != nil {
			if req.Body != nil {
				_ = req.Body.Close() //nolint:errcheck // a RoundTripper must close it; nothing was read
			}
			return nil, err
		}
	}
	return g.Transport.RoundTrip(req)
}
