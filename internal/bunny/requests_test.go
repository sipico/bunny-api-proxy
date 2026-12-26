package bunny

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// TestClient_Requests has, for every method, what is sent and where the
// methods differ in their errors: the text in front when the connection fails
// (it is in the log), what a 404 gives (a client of the proxy sees it), and
// which 2xx statuses count as a success.
func TestClient_Requests(t *testing.T) {
	t.Parallel()
	const json = "application/json"
	created, noContent := []int{http.StatusCreated}, []int{http.StatusNoContent}
	record := &AddRecordRequest{Type: new(3), Value: new("v")}
	cause := errors.New("connection refused")
	for name, tc := range map[string]struct {
		call        func(context.Context, *Client) error
		request     string
		contentType string // "" if the header is not sent
		body        string
		action      string // "" if errors get no text in front
		plain404    bool   // bunny.net's own error, not ErrNotFound
		success     []int  // nil for only 200
	}{
		"ListZones": {request: "GET /dnszone?page=2&perPage=3&search=a+b", plain404: true,
			call: func(ctx context.Context, c *Client) error {
				_, err := c.ListZones(ctx, &ListZonesOptions{Page: 2, PerPage: 3, Search: "a b"})
				return err
			}},
		"ListRecords": {request: "GET /dnszone/1/records?page=2&perPage=5&search=a+b&type=0",
			call: func(ctx context.Context, c *Client) error {
				_, err := c.ListRecords(ctx, 1, &ListRecordsOptions{Page: 2, PerPage: 5, Search: "a b", Type: new(0)})
				return err
			}},
		"GetZone": {request: "GET /dnszone/1",
			call: func(ctx context.Context, c *Client) error { _, err := c.GetZone(ctx, 1); return err }},
		"AddRecord": {request: "PUT /dnszone/1/records", success: created, contentType: json, body: `{"Type":3,"Value":"v"}`,
			call: func(ctx context.Context, c *Client) error { _, err := c.AddRecord(ctx, 1, record); return err }},
		"UpdateRecord": {request: "POST /dnszone/1/records/2", success: []int{http.StatusOK, http.StatusNoContent}, contentType: json, body: `{"Type":3,"Value":"v"}`,
			call: func(ctx context.Context, c *Client) error { _, err := c.UpdateRecord(ctx, 1, 2, record); return err }},
		"DeleteRecord": {request: "DELETE /dnszone/1/records/2", success: noContent,
			call: func(ctx context.Context, c *Client) error { return c.DeleteRecord(ctx, 1, 2) }},
		"CreateZone": {request: "POST /dnszone", success: created, contentType: json, body: `{"Domain":"a.example"}`, plain404: true,
			call: func(ctx context.Context, c *Client) error { _, err := c.CreateZone(ctx, "a.example"); return err }},
		"DeleteZone": {request: "DELETE /dnszone/1", success: noContent,
			call: func(ctx context.Context, c *Client) error { return c.DeleteZone(ctx, 1) }},
		"UpdateZone": {request: "POST /dnszone/1", contentType: json, body: `{}`, action: "update zone",
			call: func(ctx context.Context, c *Client) error {
				_, err := c.UpdateZone(ctx, 1, &UpdateZoneRequest{})
				return err
			}},
		"CheckZoneAvailability": {request: "POST /dnszone/checkavailability", contentType: json, body: `{"Name":"a.example"}`,
			action: "check availability", plain404: true,
			call: func(ctx context.Context, c *Client) error {
				_, err := c.CheckZoneAvailability(ctx, "a.example")
				return err
			}},
		"ImportRecords": {request: "POST /dnszone/1/import", contentType: "text/dns", body: "zone file", action: "import records",
			call: func(ctx context.Context, c *Client) error {
				_, err := c.ImportRecords(ctx, 1, strings.NewReader("zone file"), "text/dns")
				return err
			}},
		"ImportRecords without a content type": {request: "POST /dnszone/1/import", body: "zone file", action: "import records",
			call: func(ctx context.Context, c *Client) error {
				_, err := c.ImportRecords(ctx, 1, strings.NewReader("zone file"), "")
				return err
			}},
		"ExportRecords": {request: "GET /dnszone/1/export", action: "export records",
			call: func(ctx context.Context, c *Client) error { _, err := c.ExportRecords(ctx, 1); return err }},
		"EnableDNSSEC": {request: "POST /dnszone/1/dnssec", action: "enable DNSSEC",
			call: func(ctx context.Context, c *Client) error { _, err := c.EnableDNSSEC(ctx, 1); return err }},
		"DisableDNSSEC": {request: "DELETE /dnszone/1/dnssec", action: "disable DNSSEC",
			call: func(ctx context.Context, c *Client) error { _, err := c.DisableDNSSEC(ctx, 1); return err }},
		"IssueCertificate": {request: "POST /dnszone/1/certificate/issue", contentType: json, body: `{"Domain":"a.example"}`, action: "issue certificate",
			call: func(ctx context.Context, c *Client) error { return c.IssueCertificate(ctx, 1, "a.example") }},
		"GetZoneStatistics": {request: "GET /dnszone/1/statistics?dateFrom=a&dateTo=b", action: "get statistics",
			call: func(ctx context.Context, c *Client) error {
				_, err := c.GetZoneStatistics(ctx, 1, "a", "b")
				return err
			}},
		"TriggerDNSScan": {request: "POST /dnszone/records/scan", contentType: json, body: `{"ZoneId":1}`, action: "trigger DNS scan",
			call: func(ctx context.Context, c *Client) error {
				_, err := c.TriggerDNSScan(ctx, &DNSScanRequest{ZoneID: new(int64(1))})
				return err
			}},
		"GetDNSScanResult": {request: "GET /dnszone/1/records/scan", action: "get scan result",
			call: func(ctx context.Context, c *Client) error { _, err := c.GetDNSScanResult(ctx, 1); return err }},
	} {
		// callWith calls the method, with this answer from bunny.net, or with a
		// connection that fails if the body is nil.
		callWith := func(status int, body io.Reader) error {
			requests := 0
			err := tc.call(t.Context(), NewClient("the-key", WithBaseURL("http://bunny.test"), WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					requests++
					var sent []byte
					if r.Body != nil {
						sent, _ = io.ReadAll(r.Body)
					}
					if got := r.Method + " " + r.URL.RequestURI(); got != tc.request || string(sent) != tc.body {
						t.Errorf("%s: sent %s with body %q, want %s with %q", name, got, sent, tc.request, tc.body)
					}
					if key, ct := r.Header.Get("AccessKey"), r.Header.Get("Content-Type"); key != "the-key" || ct != tc.contentType {
						t.Errorf("%s: AccessKey %q, Content-Type %q, want %q", name, key, ct, tc.contentType)
					}
					if _, sent := r.Header["Content-Type"]; sent != (tc.contentType != "") {
						t.Errorf("%s: Content-Type header sent = %v", name, sent)
					}
					if body == nil {
						return nil, cause
					}
					return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(body)}, nil
				})})))
			if requests != 1 {
				t.Errorf("%s: %d requests, want 1", name, requests)
			}
			return err
		}
		prefix := func(action string) string {
			if tc.action == "" {
				return ""
			}
			return "failed to " + action + ": "
		}

		// Without the query: errors end up in the log, and a search text can be
		// the value of a record.
		method, uri, _ := strings.Cut(tc.request, " ")
		uri, _, _ = strings.Cut(uri, "?")
		want := fmt.Sprintf("%s%s \"http://bunny.test%s\": %v", prefix(tc.action), method[:1]+strings.ToLower(method[1:]), uri, cause)
		if err := callWith(0, nil); !errors.Is(err, cause) || err.Error() != want {
			t.Errorf("%s: no connection: error %v, want %s", name, err, want)
		}
		want = fmt.Sprintf("%s%s \"http://bunny.test%s\": %v", prefix("read response"), method, uri, cause)
		if err := callWith(http.StatusOK, brokenReader{cause}); !errors.Is(err, cause) || err.Error() != want {
			t.Errorf("%s: broken answer: error %v, want %s", name, err, want)
		}
		err := callWith(http.StatusNotFound, strings.NewReader(`{"ErrorKey":"k","Message":"bunny's text"}`))
		var apiErr *APIError
		if plain := errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound; plain != tc.plain404 || errors.Is(err, ErrNotFound) == tc.plain404 {
			t.Errorf("%s: 404: error %v (%T), own text = %v, want %v", name, err, err, plain, tc.plain404)
		}

		success := tc.success
		if success == nil {
			success = []int{http.StatusOK}
		}
		for status := 200; status < 300; status++ {
			if err := callWith(status, strings.NewReader("{}")); (err == nil) != slices.Contains(success, status) {
				t.Errorf("%s: status %d gives error %v, want a success only for %v", name, status, err, success)
			}
		}
	}
}
