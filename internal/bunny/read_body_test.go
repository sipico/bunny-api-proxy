package bunny

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

type brokenReader struct{ err error }

func (r brokenReader) Read([]byte) (int, error) { return 0, r.err }

// TestClient_BrokenBody: when an answer breaks off, every method returns a
// *url.Error, like for any other failure of the connection. The cause stays
// visible.
func TestClient_BrokenBody(t *testing.T) {
	t.Parallel()
	cause := errors.New("stream error: stream ID 1; INTERNAL_ERROR; received from peer")
	c := NewClient("key", WithHTTPClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
			Body: io.NopCloser(io.MultiReader(strings.NewReader(`{"Id":`), brokenReader{cause}))}, nil
	})}))
	ctx := context.Background()
	for name, call := range map[string]func() error{
		"ListZones":             func() error { _, err := c.ListZones(ctx, nil); return err },
		"ListRecords":           func() error { _, err := c.ListRecords(ctx, 1, nil); return err },
		"GetZone":               func() error { _, err := c.GetZone(ctx, 1); return err },
		"AddRecord":             func() error { _, err := c.AddRecord(ctx, 1, &AddRecordRequest{}); return err },
		"UpdateRecord":          func() error { _, err := c.UpdateRecord(ctx, 1, 2, &AddRecordRequest{}); return err },
		"DeleteRecord":          func() error { return c.DeleteRecord(ctx, 1, 2) },
		"CreateZone":            func() error { _, err := c.CreateZone(ctx, "a.example"); return err },
		"DeleteZone":            func() error { return c.DeleteZone(ctx, 1) },
		"UpdateZone":            func() error { _, err := c.UpdateZone(ctx, 1, &UpdateZoneRequest{}); return err },
		"CheckZoneAvailability": func() error { _, err := c.CheckZoneAvailability(ctx, "a.example"); return err },
		"ImportRecords":         func() error { _, err := c.ImportRecords(ctx, 1, strings.NewReader("x"), ""); return err },
		"ExportRecords":         func() error { _, err := c.ExportRecords(ctx, 1); return err },
		"EnableDNSSEC":          func() error { _, err := c.EnableDNSSEC(ctx, 1); return err },
		"DisableDNSSEC":         func() error { _, err := c.DisableDNSSEC(ctx, 1); return err },
		"IssueCertificate":      func() error { return c.IssueCertificate(ctx, 1, "a.example") },
		"GetZoneStatistics":     func() error { _, err := c.GetZoneStatistics(ctx, 1, "", ""); return err },
		"TriggerDNSScan":        func() error { _, err := c.TriggerDNSScan(ctx, &DNSScanRequest{Domain: new("a.example")}); return err },
		"GetDNSScanResult":      func() error { _, err := c.GetDNSScanResult(ctx, 1); return err },
	} {
		err := call()
		var urlErr *url.Error
		if !errors.As(err, &urlErr) || !errors.Is(err, cause) {
			t.Errorf("%s: error %v (%T), want a *url.Error with the cause", name, err, err)
		}
	}
}
