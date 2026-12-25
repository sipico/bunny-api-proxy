package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
)

const (
	// scopedKeyPrefix is how every scoped bunny.net API key starts.
	scopedKeyPrefix = "bnyscpd_"
	// zonesMinPerPage is the smallest page bunny.net's GET /dnszone allows.
	zonesMinPerPage = 5
)

// checkBunnyKey tries the proxy's bunny.net key with one harmless read and
// logs the result, so that a wrong, expired or too narrow key is noticed at
// startup. A key cannot look up its own permissions. When ctx ends (shutdown)
// it returns without logging.
func checkBunnyKey(ctx context.Context, client *bunny.Client, key string, logger *slog.Logger) {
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
		logger.Warn("bunny.net key cannot list all zones: it lacks DnsZone.Read or DnsZone.Update, is limited to selected zones, " +
			"or may not be used from this IP address. Requests for its own zones by ID may still work")
	default:
		logger.Warn("could not check the bunny.net key", "error", err)
	}
}
