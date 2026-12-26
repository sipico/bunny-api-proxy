package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/middleware"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// clientWithZones is a bunny.net that has these zones. It may not be asked
// for its list: a token for named zones must work without it.
func clientWithZones(t *testing.T, zones ...bunny.Zone) *mockBunnyClient {
	return &mockBunnyClient{
		getZoneFunc: func(_ context.Context, id int64) (*bunny.Zone, error) {
			for _, z := range zones {
				if z.ID == id {
					return &z, nil
				}
			}
			return nil, bunny.ErrNotFound
		},
		listZonesFunc: func(context.Context, *bunny.ListZonesOptions) (*bunny.ListZonesResponse, error) {
			t.Error("bunny.net's zone list was requested")
			return nil, errors.New("not allowed")
		},
	}
}

// listZonesAs runs HandleListZones for a token with permissions for the
// given zones.
func listZonesAs(client BunnyClient, log io.Writer, zoneIDs ...int64) *httptest.ResponseRecorder {
	keyInfo := &auth.KeyInfo{KeyID: 1}
	for _, id := range zoneIDs {
		keyInfo.Permissions = append(keyInfo.Permissions, &storage.Permission{ZoneID: id})
	}
	w := httptest.NewRecorder()
	NewHandler(client, slog.New(slog.NewTextHandler(log, nil))).
		HandleListZones(w, newTestRequestWithKeyInfo("/dnszone", map[string]string{}, keyInfo))
	return w
}

// TestHandleListZones_RefusedZone: zones that the proxy's bunny.net key may
// not use are left out with one warning each; if they are all of the token's
// zones, the answer is 502.
func TestHandleListZones_RefusedZone(t *testing.T) {
	t.Parallel()
	client := clientWithZones(t, bunny.Zone{ID: 1, Domain: "one.example"})
	known := client.getZoneFunc
	client.getZoneFunc = func(ctx context.Context, id int64) (*bunny.Zone, error) {
		if id >= 700 {
			return nil, &bunny.APIError{StatusCode: http.StatusForbidden, ErrorKey: "scopedApiKey.forbidden", Message: "text of bunny.net"}
		}
		return known(ctx, id)
	}

	var log bytes.Buffer
	w := listZonesAs(client, &log, 701, 1, 702)
	var got bunny.ListZonesResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK || len(got.Items) != 1 || got.TotalItems != 1 {
		t.Errorf("answer %d %s, want zone 1 only", w.Code, w.Body)
	}
	for _, id := range []int{701, 702} {
		if n := strings.Count(log.String(), fmt.Sprintf("zone_id=%d", id)); n != 1 {
			t.Errorf("zone %d is in %d log entries, want 1:\n%s", id, n, log.String())
		}
	}
	if n := strings.Count(log.String(), "level=WARN"); n != 2 {
		t.Errorf("%d warnings, want 2:\n%s", n, log.String())
	}

	w = listZonesAs(client, io.Discard, 701, 702)
	if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "text of bunny.net") {
		t.Errorf("all zones refused: %d %s, want 502 without bunny.net's text", w.Code, w.Body)
	}
}

// TestHandleListZones_Panic: a panic while a zone is read reaches the
// goroutine of the request, where the middleware logs it and answers 500. In
// any other goroutine it would end the whole proxy.
func TestHandleListZones_Panic(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{getZoneFunc: func(ctx context.Context, id int64) (*bunny.Zone, error) {
		if id == 3 {
			panic("boom")
		}
		<-ctx.Done() // the other reads must be stopped
		return nil, ctx.Err()
	}}
	var log bytes.Buffer
	defer func() {
		if value := recover(); value != "boom" {
			t.Errorf("recovered %v, want the panic of the zone", value)
		}
		if !strings.Contains(log.String(), "TestHandleListZones_Panic") {
			t.Errorf("the log should show where it happened:\n%s", log.String())
		}
	}()
	listZonesAs(client, &log, 1, 2, 3)
	t.Error("no panic")
}

// TestHandleListZones_EndsBetweenReads: the request ends (deadline, client
// gone) while every read that has started still succeeds. The zones that were
// not read are missing, so this must not look like a complete list.
func TestHandleListZones_EndsBetweenReads(t *testing.T) {
	t.Parallel()
	perms := make([]*storage.Permission, 0, zonesAtOnce+1)
	for id := range zonesAtOnce + 1 {
		perms = append(perms, &storage.Permission{ZoneID: int64(id + 1)})
	}
	r := newTestRequestWithKeyInfo("/dnszone", map[string]string{}, &auth.KeyInfo{KeyID: 1, Permissions: perms})
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	client := &mockBunnyClient{getZoneFunc: func(_ context.Context, id int64) (*bunny.Zone, error) {
		cancel()
		return &bunny.Zone{ID: id, Domain: "own.example"}, nil
	}}
	w := httptest.NewRecorder()
	NewHandler(client, slog.New(slog.DiscardHandler)).HandleListZones(w, r.WithContext(ctx))
	if w.Code != middleware.StatusClientClosedRequest || strings.Contains(w.Body.String(), "own.example") {
		t.Errorf("answer %d %s, want an error (499)", w.Code, w.Body)
	}
}

// TestHandleListZones_NoAnswer: a zone without an answer is a failure, not a
// deleted zone.
func TestHandleListZones_NoAnswer(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{getZoneFunc: func(context.Context, int64) (*bunny.Zone, error) { return nil, nil }}
	if w := listZonesAs(client, io.Discard, 1); w.Code != http.StatusBadGateway {
		t.Errorf("answer %d %s, want 502", w.Code, w.Body)
	}
}

// TestHandleListZones_MaxPerPage: a page has at most 1000 zones, bunny.net's
// maximum, whatever the client asks for.
func TestHandleListZones_MaxPerPage(t *testing.T) {
	t.Parallel()
	keyInfo := &auth.KeyInfo{KeyID: 1}
	for id := range 1001 {
		keyInfo.Permissions = append(keyInfo.Permissions, &storage.Permission{ZoneID: int64(id + 1)})
	}
	client := &mockBunnyClient{getZoneFunc: func(_ context.Context, id int64) (*bunny.Zone, error) {
		return &bunny.Zone{ID: id}, nil
	}}
	w := httptest.NewRecorder()
	NewHandler(client, slog.New(slog.DiscardHandler)).
		HandleListZones(w, newTestRequestWithKeyInfo("/dnszone?perPage=5000", map[string]string{}, keyInfo))
	var got bunny.ListZonesResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got.Items) != 1000 || got.TotalItems != 1001 || !got.HasMoreItems {
		t.Errorf("%d zones, total %d, more %v (%v); want 1000 of 1001 and more", len(got.Items), got.TotalItems, got.HasMoreItems, err)
	}
}

// TestHandlers_WithoutToken: a request that no authentication has seen, which
// no route allows today, is not an admin. It sees no zones and no records,
// and cannot change or delete one.
func TestHandlers_WithoutToken(t *testing.T) {
	t.Parallel()
	client := &mockBunnyClient{
		getZoneFunc: func(context.Context, int64) (*bunny.Zone, error) { return zoneWithTXTAndA(), nil },
		listRecordsFunc: func(context.Context, int64, *bunny.ListRecordsOptions) (*bunny.ListRecordsResponse, error) {
			return &bunny.ListRecordsResponse{Items: zoneWithTXTAndA().Records}, nil
		},
		listZonesFunc: func(context.Context, *bunny.ListZonesOptions) (*bunny.ListZonesResponse, error) {
			return &bunny.ListZonesResponse{Items: []bunny.Zone{*zoneWithTXTAndA()}}, nil
		},
		updateRecordFunc: func(context.Context, int64, int64, *bunny.AddRecordRequest) (*bunny.Record, error) {
			t.Error("the record was updated")
			return &bunny.Record{}, nil
		},
		deleteRecordFunc: func(context.Context, int64, int64) error {
			t.Error("the record was deleted")
			return nil
		},
	}
	noAuth := func(next http.Handler) http.Handler { return next }
	logger := slog.New(slog.DiscardHandler)
	router := NewRouter(NewHandler(client, logger), noAuth, logger)
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{http.MethodGet, "/dnszone", "", http.StatusOK},
		{http.MethodGet, "/dnszone/1", "", http.StatusOK},
		{http.MethodGet, "/dnszone/1/records", "", http.StatusOK},
		{http.MethodPost, "/dnszone/1/records/10", `{"Value":"w"}`, http.StatusNotFound},
		{http.MethodDelete, "/dnszone/1/records/10", "", http.StatusNotFound},
		{http.MethodPost, "/dnszone", `{"Domain":"new.example"}`, http.StatusForbidden},
		{http.MethodPost, "/dnszone/1", `{"SoaEmail":"new@example.com"}`, http.StatusForbidden},
		{http.MethodDelete, "/dnszone/1", "", http.StatusForbidden},
		{http.MethodPost, "/dnszone/1/import", "new 300 IN A 192.0.2.1", http.StatusForbidden},
		{http.MethodPost, "/dnszone/checkavailability", `{"Name":"new.example"}`, http.StatusForbidden},
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		if w.Code != tc.want || strings.Contains(w.Body.String(), "_acme-challenge") || strings.Contains(w.Body.String(), "www") {
			t.Errorf("%s %s: %d %s, want %d without records", tc.method, tc.path, w.Code, w.Body, tc.want)
		}
		if tc.path == "/dnszone" && strings.Contains(w.Body.String(), "example.com") {
			t.Errorf("a zone is listed: %s", w.Body)
		}
	}
}
