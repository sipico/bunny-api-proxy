package main

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

const (
	// scopedKeyPrefix is how every scoped bunny.net API key starts.
	scopedKeyPrefix = "bnyscpd_"
	// zonesMinPerPage is the smallest page bunny.net's GET /dnszone allows.
	zonesMinPerPage = 5
	// maxCheckedZones is how many zones the check reads at most.
	maxCheckedZones = 20
)

// tokenLister is what the check reads from the storage.
type tokenLister interface {
	ListTokens(ctx context.Context) ([]*storage.Token, error)
	GetPermissionsForToken(ctx context.Context, tokenID int64) ([]*storage.Permission, error)
}

// checkBunnyKey tries the proxy's bunny.net key with harmless reads and logs
// the result in one line, so that a wrong, expired or too narrow key is
// noticed at startup. A key cannot look up its own permissions. When ctx ends
// (shutdown) it returns without logging.
func checkBunnyKey(ctx context.Context, client *bunny.Client, store tokenLister, key string, logger *slog.Logger) {
	keyType := "account"
	if strings.HasPrefix(key, scopedKeyPrefix) {
		keyType = "scoped"
	}
	logger = logger.With("key_type", keyType)

	_, err := client.ListZones(ctx, &bunny.ListZonesOptions{PerPage: zonesMinPerPage})
	switch {
	case ctx.Err() != nil:
		return
	case err == nil && keyType == "account":
		logger.Info("bunny.net key works. It is an account key with access to everything; a scoped key with only DnsZone permissions is enough")
	case err == nil:
		logger.Info("bunny.net key works")
	case errors.Is(err, bunny.ErrUnauthorized):
		logger.Error("bunny.net key is invalid, expired or deleted")
	case errors.Is(err, bunny.ErrForbidden):
		checkTokenZones(ctx, client, store, err, logger)
	default:
		logger.Warn("could not check the bunny.net key", "error", err)
	}
}

// checkTokenZones is for a key that may not list zones. It reads the zones of
// the proxy's tokens by ID, one after another, and logs which ones the key
// may read. It never tries a change, so the log does not promise that changes
// work. refusal is bunny.net's answer to the zone list. The log has the text of
// one 403: preferably one that does not name the key as the cause, because
// that one may come from something else, such as a gateway.
func checkTokenZones(ctx context.Context, client *bunny.Client, store tokenLister, refusal error, logger *slog.Logger) {
	zones, err := tokenZones(ctx, store)
	checked := min(len(zones), maxCheckedZones)
	ok, refused, notFound := []int64{}, []int64{}, []int64{}
	for i, id := range zones[:checked] {
		_, zoneErr := client.GetZone(ctx, id)
		switch {
		case zoneErr == nil:
			ok = append(ok, id)
		case errors.Is(zoneErr, bunny.ErrForbidden):
			refused = append(refused, id)
			if bunny.IsKeyRefusal(refusal) {
				refusal = zoneErr
			}
		case errors.Is(zoneErr, bunny.ErrNotFound):
			notFound = append(notFound, id)
		default:
			// bunny.net does not answer normally: do not try the other zones.
			err = zoneErr
			checked = i
		}
		if err != nil {
			break
		}
	}
	if ctx.Err() != nil {
		return
	}

	msg := "bunny.net key is limited: it cannot list all zones."
	switch {
	case len(ok) > 0:
		msg += " It can read zones_ok; whether it can also change them was not checked."
	case len(refused) > 0, len(zones) == 0 && err == nil:
		msg += " It lacks DnsZone.Read or DnsZone.Update, is limited to selected zones, or may not be used from this IP address," +
			" or something between the proxy and bunny.net refused the request."
	}
	if len(refused) > 0 {
		msg += " Tokens for zones_refused do not work with this key."
	}
	if len(notFound) > 0 {
		msg += " Tokens for zones_not_found do not work: bunny.net has no such zones."
	}
	var apiErr *bunny.APIError
	if !errors.As(refusal, &apiErr) { // coverage-ignore: every 403 is an *APIError
		apiErr = &bunny.APIError{}
	}
	attrs := []any{"zones_ok", ok, "zones_refused", refused, "zones_not_found", notFound,
		"error_key", apiErr.ErrorKey, "error_message", apiErr.Message}
	if err != nil {
		msg += " Not all zones of the tokens could be checked."
	}
	if n := len(zones) - checked; n > 0 {
		attrs = append(attrs, "zones_not_checked", n)
	}
	if err != nil {
		attrs = append(attrs, "error", err)
	}
	logger.Warn(msg, attrs...)
}

// tokenZones returns the IDs of all zones named in a token, sorted.
func tokenZones(ctx context.Context, store tokenLister) ([]int64, error) {
	tokens, err := store.ListTokens(ctx)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, token := range tokens {
		perms, err := store.GetPermissionsForToken(ctx, token.ID)
		if err != nil {
			return nil, err
		}
		for _, p := range perms {
			if p.ZoneID > 0 { // a permission for zone 0 allows nothing
				ids = append(ids, p.ZoneID)
			}
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}
