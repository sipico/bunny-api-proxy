package admin

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
)

// zoneFunc is a ZoneGetter. Zones: 1 works, 3 is refused, 4 does not exist,
// 6 gets no answer until the time is over.
type zoneFunc func(id int64)

func (f zoneFunc) GetZone(ctx context.Context, id int64) (*bunny.Zone, error) {
	f(id)
	switch id {
	case 3:
		return nil, fmt.Errorf("get zone: %w", &bunny.APIError{StatusCode: http.StatusForbidden})
	case 4:
		return nil, bunny.ErrNotFound
	case 6:
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &bunny.Zone{ID: id}, nil
}

// TestZoneWarningsForIDs tests the check itself. The answers of the API are
// tested through the real stack in cmd/bunny-api-proxy.
func TestZoneWarningsForIDs(t *testing.T) {
	for _, tc := range []struct {
		name          string
		zones, asked  []int64
		warnings, log []string
		after         time.Duration
	}{
		{"works", []int64{1}, []int64{1}, nil, nil, 0},
		{"each zone once, sorted", []int64{4, 3, 1, 3}, []int64{1, 3, 4},
			[]string{"zone 3: bunny.net refuses the proxy's key", "zone 4: bunny.net has no zone with this ID"}, nil, 0},
		{"not a zone ID", []int64{0, -5}, nil, nil, nil, 0},
		{"no answer", []int64{7, 6, 4}, []int64{4, 6}, []string{"zone 4:"}, []string{`"zone_id":6`, "deadline exceeded"}, zoneCheckTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				var asked []int64
				h := NewHandler(newMockUnifiedStorage(), nil, slog.New(slog.NewJSONHandler(&logs, nil)))
				h.SetZoneGetter(zoneFunc(func(id int64) { asked = append(asked, id) }))
				given := slices.Clone(tc.zones)
				start := time.Now()
				got := h.zoneWarnings(t.Context(), given)
				if !slices.EqualFunc(got, tc.warnings, strings.Contains) || !slices.Equal(asked, tc.asked) || time.Since(start) != tc.after {
					t.Errorf("warnings %q after asking for %v and %v; want %q, %v, %v", got, asked, time.Since(start), tc.warnings, tc.asked, tc.after)
				}
				if !slices.Equal(given, tc.zones) {
					t.Errorf("the caller's list was changed to %v", given)
				}
				if len(tc.log) == 0 && logs.Len() != 0 {
					t.Errorf("unexpected log: %s", logs.String())
				}
				for _, part := range tc.log {
					if !strings.Contains(logs.String(), part) {
						t.Errorf("%q is not in the log: %s", part, logs.String())
					}
				}
			})
		})
	}
	if got := NewHandler(newMockUnifiedStorage(), nil, nil).zoneWarnings(t.Context(), []int64{3}); got != nil {
		t.Errorf("without a ZoneGetter: %q", got)
	}
}
