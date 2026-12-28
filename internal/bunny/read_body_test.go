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

// answerClient returns a client that gets this answer.
func answerClient(body io.Reader, opts ...Option) *Client {
	return NewClient("key", append(opts, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(body)}, nil
	})}))...)
}

// TestClient_LargeList: a list up to the limit is read, but only as far as the
// functions of WithLargeAnswers allow. A larger one, or one that breaks off or is
// no JSON, gives the same errors as a small one.
func TestClient_LargeList(t *testing.T) {
	t.Parallel()
	// list returns a list of this size, with one zone at the end
	list := func(size int) string {
		const start, end = `{"New":"`, `","Items":[{"Id":7}]}`
		return start + strings.Repeat("x", size-len(start)-len(end)) + end
	}
	cause := errors.New("connection reset")
	const all = "read large done "
	var tooLarge *TooLargeError
	var unreadable *UnreadableAnswerError
	for _, tc := range []struct {
		name  string
		body  io.Reader
		asked string
		want  any // type of the error, for errors.As; nil for none
	}{
		{"small", strings.NewReader(list(smallAnswer - 1)), "", nil},
		{"middle", strings.NewReader(list(smallAnswer)), "read done ", nil},
		{"largest that is read whole", strings.NewReader(list(wholeAnswer - 1)), "read done ", nil},
		{"large", strings.NewReader(list(wholeAnswer)), all, nil},
		{"at the limit", strings.NewReader(list(MaxResponseSize)), all, nil},
		{"over the limit", strings.NewReader(list(MaxResponseSize + 1)), all, &tooLarge},
		{"over the limit, after the JSON", strings.NewReader(list(MaxResponseSize) + " "), all, &tooLarge},
		{"middle breaks off", io.MultiReader(strings.NewReader(list(2 * smallAnswer)[:2*smallAnswer-5]), brokenReader{cause}), "read done ", new(*url.Error)},
		{"breaks off", io.MultiReader(strings.NewReader(list(2 * wholeAnswer)[:2*wholeAnswer-5]), brokenReader{cause}), all, new(*url.Error)},
		{"ends too early", strings.NewReader(list(2 * wholeAnswer)[:2*wholeAnswer-5]), all, &unreadable},
		{"text after it", strings.NewReader(list(2*wholeAnswer) + "x"), all, &unreadable},
		{"null after white space", strings.NewReader(strings.Repeat(" ", wholeAnswer) + "null"), all, &unreadable},
	} {
		asked := ""
		c := answerClient(tc.body, WithLargeAnswers(func(context.Context) (func(), error) {
			asked += "read "
			return func() { asked += "done " }, nil
		}, func(context.Context) error {
			asked += "large "
			return nil
		}))
		zones, err := c.ListZones(t.Context(), nil)
		if asked != tc.asked {
			t.Errorf("%s: asked %q, want %q", tc.name, asked, tc.asked)
		}
		switch {
		case tc.want == nil && (err != nil || len(zones.Items) != 1 || zones.Items[0].ID != 7):
			t.Errorf("%s: %+v, error %v", tc.name, zones, err)
		case tc.want != nil && (zones != nil || !errors.As(err, tc.want)):
			t.Errorf("%s: %+v, error %v (%T), want %T", tc.name, zones, err, err, tc.want)
		case strings.HasSuffix(tc.name, "breaks off") && !errors.Is(err, cause):
			t.Errorf("%s: error %v without the cause", tc.name, err)
		}
	}
}

// TestClient_LargeListRefused: the call ends with the error of the functions.
func TestClient_LargeListRefused(t *testing.T) {
	t.Parallel()
	full := errors.New("no place")
	for _, reading := range []bool{false, true} {
		reads := 0
		c := answerClient(strings.NewReader(strings.Repeat(" ", 2*wholeAnswer)), WithLargeAnswers(func(context.Context) (func(), error) {
			if !reading {
				return nil, full
			}
			reads++
			return func() { reads-- }, nil
		}, func(context.Context) error { return full }))
		if zone, err := c.GetZone(t.Context(), 1); zone != nil || !errors.Is(err, full) || reads != 0 {
			t.Errorf("%v, error %v, want %v; %d reads left", zone, err, full, reads)
		}
	}
}
