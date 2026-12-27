package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// upstreamRecords is a zone with 4 TXT and 3 A records, served by a fake
// bunny.net that returns pages of 3 so the proxy must read several pages.
func upstreamRecords() []bunny.Record {
	var recs []bunny.Record
	for i := 1; i <= 7; i++ {
		typ := 3 // TXT
		if i%2 == 0 {
			typ = 0 // A
		}
		recs = append(recs, bunny.Record{ID: int64(i), Type: typ, Name: new(fmt.Sprintf("r%d", i))})
	}
	return recs
}

type fakeUpstream struct {
	records []bunny.Record
	calls   []bunny.ListRecordsOptions
	zones   int // how often the zone was read
	err     error

	wrongZone bool // answers with another zone than the requested one
}

func (f *fakeUpstream) zone(_ context.Context, id int64) (*bunny.Zone, error) {
	f.zones++
	if f.err != nil {
		return nil, f.err
	}
	if f.wrongZone {
		id++
	}
	return &bunny.Zone{ID: id, Domain: "Example.com", Records: f.records}, nil
}

func (f *fakeUpstream) list(_ context.Context, zoneID int64, opts *bunny.ListRecordsOptions) (*bunny.ListRecordsResponse, error) {
	f.calls = append(f.calls, *opts)
	if f.err != nil {
		return nil, f.err
	}
	var matching []bunny.Record
	for _, r := range f.records {
		if opts.Type != nil && r.Type != *opts.Type {
			continue
		}
		if opts.Search != "" && !strings.Contains(*r.Name, opts.Search) {
			continue
		}
		matching = append(matching, r)
	}
	const size = 3
	from := min((opts.Page-1)*size, len(matching))
	to := min(from+size, len(matching))
	return &bunny.ListRecordsResponse{CurrentPage: opts.Page, TotalItems: len(matching),
		HasMoreItems: to < len(matching), Items: matching[from:to]}, nil
}

func listRecords(t *testing.T, up *fakeUpstream, query string, key *auth.KeyInfo) (int, bunny.ListRecordsResponse, string) {
	t.Helper()
	h := NewHandler(&mockBunnyClient{listRecordsFunc: up.list, getZoneFunc: up.zone}, slog.New(slog.DiscardHandler))
	path := "/dnszone/123/records"
	if query != "" {
		path += "?" + query
	}
	var r *http.Request
	if key != nil {
		r = newTestRequestWithKeyInfo(path, map[string]string{"zoneID": "123"}, key)
	} else {
		r = newTestRequest(http.MethodGet, path, nil, map[string]string{"zoneID": "123"})
	}
	w := httptest.NewRecorder()
	h.HandleListRecords(w, r)
	var resp bunny.ListRecordsResponse
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("response is not a paginated list: %v: %s", err, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"Items":[`) {
			t.Errorf("Items must be a JSON list, got %s", w.Body.String())
		}
	}
	return w.Code, resp, w.Body.String()
}

func ids(recs []bunny.Record) []int64 {
	out := make([]int64, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.ID)
	}
	return out
}

func TestHandleListRecords_ReadsAllUpstreamPages(t *testing.T) {
	t.Parallel()
	up := &fakeUpstream{records: upstreamRecords()}
	code, resp, body := listRecords(t, up, "", nil)
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	if fmt.Sprint(ids(resp.Items)) != "[1 2 3 4 5 6 7]" || resp.TotalItems != 7 || resp.HasMoreItems || resp.CurrentPage != 1 {
		t.Errorf("response = %+v", resp)
	}
	if len(up.calls) != 3 { // 3 + 3 + 1
		t.Errorf("upstream pages read = %d, want 3", len(up.calls))
	}
	for i, c := range up.calls {
		if c.Page != i+1 || c.PerPage != 1000 {
			t.Errorf("upstream call %d = %+v", i, c)
		}
	}
}

func TestHandleListRecords_Paging(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		query     string
		wantIDs   string
		wantMore  bool
		wantPage  int
		wantTotal int
	}{
		{"perPage=5", "[1 2 3 4 5]", true, 1, 7},
		{"page=1&perPage=5", "[1 2 3 4 5]", true, 1, 7}, // the same as without page
		{"page=1", "[1 2 3 4 5 6 7]", false, 1, 7},
		{"page=2&perPage=5", "[6 7]", false, 2, 7},
		{"page=3&perPage=5", "[]", false, 3, 7}, // past the end: empty, not an error
		{"page=9223372036854775807", "[]", false, math.MaxInt64, 7},
		{"page=2305843009213693953&perPage=8", "[]", false, 1<<61 + 1, 7}, // (page-1)*perPage overflows to 0
	} {
		_, resp, _ := listRecords(t, &fakeUpstream{records: upstreamRecords()}, tc.query, nil)
		if fmt.Sprint(ids(resp.Items)) != tc.wantIDs || resp.HasMoreItems != tc.wantMore ||
			resp.CurrentPage != tc.wantPage || resp.TotalItems != tc.wantTotal {
			t.Errorf("%s: got %+v", tc.query, resp)
		}
	}
}

// TestHandleListRecords_ScopedTokenSeesOnlyItsTypes verifies that a scoped
// token gets only permitted types, and that TotalItems and paging count only
// those, so hidden records cannot be inferred from the counts.
func TestHandleListRecords_ScopedTokenSeesOnlyItsTypes(t *testing.T) {
	t.Parallel()
	txtOnly := &auth.KeyInfo{KeyID: 1, Permissions: []*storage.Permission{
		{ZoneID: 123, AllowedActions: []string{"list_records"}, RecordTypes: []string{"TXT"}},
	}}
	_, resp, _ := listRecords(t, &fakeUpstream{records: upstreamRecords()}, "perPage=5", txtOnly)
	if fmt.Sprint(ids(resp.Items)) != "[1 3 5 7]" || resp.TotalItems != 4 || resp.HasMoreItems {
		t.Errorf("TXT-only token: %+v, want records 1 3 5 7, TotalItems 4", resp)
	}

	// Asking for a type the token cannot see returns an empty list.
	_, resp, _ = listRecords(t, &fakeUpstream{records: upstreamRecords()}, "type=0", txtOnly)
	if len(resp.Items) != 0 || resp.TotalItems != 0 {
		t.Errorf("TXT-only token asking for A: %+v, want empty", resp)
	}
}

func TestHandleListRecords_PassesFiltersUpstream(t *testing.T) {
	t.Parallel()
	up := &fakeUpstream{records: upstreamRecords()}
	_, resp, _ := listRecords(t, up, "type=3&search=r1", nil)
	if fmt.Sprint(ids(resp.Items)) != "[1]" {
		t.Errorf("items = %v, want [1]", ids(resp.Items))
	}
	c := up.calls[0]
	if c.Type == nil || *c.Type != 3 || c.Search != "r1" {
		t.Errorf("upstream got %+v, want type 3 and search r1", c)
	}
}

// TestHandleListRecords_ScopedFiltersStayHere: how long bunny.net's answer takes
// depends on what is in it, also on hidden records. So what the proxy asks for a
// scoped token must not depend on its search text, or on a type that it may not
// use. The token still gets only what it asked for.
func TestHandleListRecords_ScopedFiltersStayHere(t *testing.T) {
	t.Parallel()
	key := func(types ...string) *auth.KeyInfo {
		return &auth.KeyInfo{KeyID: 1, Permissions: []*storage.Permission{
			{ZoneID: 123, AllowedActions: []string{"list_records"}, RecordTypes: types},
		}}
	}
	named := key("TXT")
	named.Permissions[0].RecordNames = []string{"r1", "r3"}
	namedTwo := key("TXT", "A")
	namedTwo.Permissions[0].RecordNames = []string{"r1", "r3"}
	const everyType = -1
	for _, tc := range []struct {
		name, query string
		key         *auth.KeyInfo
		upstream    int // the type that bunny.net is asked for
		want        string
	}{
		{"one type", "", key("TXT"), 3, "[1 3 5 7]"},
		{"one type, asked for", "type=3", key("TXT"), 3, "[1 3 5 7]"},
		{"one type, hidden type", "type=0", key("TXT"), 3, "[]"},
		{"one type, search", "search=R5", key("TXT"), 3, "[5]"},
		{"one type, search for a hidden record", "search=r2", key("TXT"), 3, "[]"},
		{"one type, type and search", "type=3&search=r5", key("TXT"), 3, "[5]"},
		{"one type, hidden type and search", "type=0&search=r2", key("TXT"), 3, "[]"},
		{"names, search for a hidden record", "search=r5", named, 3, "[]"},
		{"names, search", "search=r", named, 3, "[1 3]"},
		{"two types, type and search", "type=3&search=r", key("TXT", "A"), 3, "[1 3 5 7]"},
		{"names and two types", "", namedTwo, everyType, "[1 3]"},
		{"names and two types, one asked for", "type=3", namedTwo, everyType, "[1 3]"},
		{"names and two types, hidden records", "type=0", namedTwo, everyType, "[]"},
		{"two types", "", key("TXT", "MX"), everyType, "[1 3 5 7]"},
		{"two types, one asked for", "type=3", key("TXT", "MX"), 3, "[1 3 5 7]"},
		{"two types, other one", "type=4", key("TXT", "MX"), 4, "[]"},
		{"two types, hidden type", "type=0", key("TXT", "MX"), everyType, "[]"},
		{"two types, search for a hidden record", "search=r2", key("TXT", "MX"), everyType, "[]"},
		{"a type that no longer exists", "", key("SPF"), everyType, "[]"},
	} {
		up := &fakeUpstream{records: upstreamRecords()}
		_, resp, _ := listRecords(t, up, tc.query, tc.key)
		if got := fmt.Sprint(ids(resp.Items)); got != tc.want || resp.TotalItems != len(resp.Items) {
			t.Errorf("%s: records %s, TotalItems %d; want %s", tc.name, got, resp.TotalItems, tc.want)
		}
		wantZones := 0 // a search needs the domain
		if strings.Contains(tc.query, "search") {
			wantZones = 1
		}
		if up.zones != wantZones || len(up.calls) == 0 {
			t.Errorf("%s: the zone was read %d times, want %d; and %d lists", tc.name, up.zones, wantZones, len(up.calls))
		}
		for _, call := range up.calls {
			asked := everyType
			if call.Type != nil {
				asked = *call.Type
			}
			if asked != tc.upstream || call.Search != "" {
				t.Errorf("%s: bunny.net got type %d and search %q, want type %d and no search", tc.name, asked, call.Search, tc.upstream)
			}
		}
	}
}

// TestHandleListRecords_ScopedSearch: the proxy searches like bunny.net does,
// see TestE2E_ListRecords_Search.
func TestHandleListRecords_ScopedSearch(t *testing.T) {
	t.Parallel()
	key := &auth.KeyInfo{KeyID: 1, Permissions: []*storage.Permission{
		{ZoneID: 123, AllowedActions: []string{"list_records"}, RecordTypes: []string{"TXT"}},
	}}
	records := []bunny.Record{
		{ID: 1, Type: 3, Name: new("www"), Value: new("Some Value")},
		{ID: 2, Type: 3, Name: new(""), Value: new("v2"), Comment: new("remark")},
		{ID: 3, Type: 3},
		{ID: 4, Type: 0, Name: new("www"), Value: new("Some Value")}, // hidden
	}
	for search, want := range map[string]string{
		"WWW": "[1]", "www.example.COM": "[1]", "example.com": "[1 2 3]", ".example": "[1]", ".": "[1 2 3]",
		"some value": "[1]", "v2": "[2]", "remark": "[]", "example.com.": "[]", " www": "[]", "%": "[]",
	} {
		up := &fakeUpstream{records: records}
		_, resp, _ := listRecords(t, up, "search="+url.QueryEscape(search), key)
		if got := fmt.Sprint(ids(resp.Items)); got != want {
			t.Errorf("search %q: records %s, want %s", search, got, want)
		}
	}
	up := &fakeUpstream{records: records}
	if code, _, _ := listRecords(t, up, "search=%20%09", key); code != http.StatusBadRequest || up.zones != 0 {
		t.Errorf("blank search: status %d, zone read %d times; want 400 and none", code, up.zones)
	}
	up.err = &bunny.APIError{StatusCode: http.StatusNotFound}
	if code, _, _ := listRecords(t, up, "search=x", key); code != http.StatusNotFound {
		t.Errorf("zone that does not exist: status %d, want 404", code)
	}
	up = &fakeUpstream{records: records, wrongZone: true}
	if code, resp, _ := listRecords(t, up, "search=www", key); code != http.StatusBadGateway || len(resp.Items) != 0 {
		t.Errorf("bunny.net answers with another zone: status %d, %d records; want 502 and none", code, len(resp.Items))
	}
}

func TestHandleListRecords_InvalidInput(t *testing.T) {
	t.Parallel()
	for _, q := range []string{"page=0", "page=-1", "page=x", "perPage=4", "perPage=1001", "perPage=x", "type=16", "type=-1", "type=TXT"} {
		up := &fakeUpstream{records: upstreamRecords()}
		if code, _, _ := listRecords(t, up, q, nil); code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", q, code)
		}
		if len(up.calls) != 0 {
			t.Errorf("%s: bunny.net was called for an invalid request", q)
		}
	}

	h := NewHandler(&mockBunnyClient{}, slog.New(slog.DiscardHandler))
	w := httptest.NewRecorder()
	h.HandleListRecords(w, newTestRequest(http.MethodGet, "/dnszone/abc/records", nil, map[string]string{"zoneID": "abc"}))
	if w.Code != http.StatusBadRequest {
		t.Errorf("invalid zone ID: status %d, want 400", w.Code)
	}
}

func TestHandleListRecords_UpstreamErrors(t *testing.T) {
	t.Parallel()
	code, _, _ := listRecords(t, &fakeUpstream{err: bunny.ErrNotFound}, "", nil)
	if code != http.StatusNotFound {
		t.Errorf("zone not found: status %d, want 404", code)
	}
	code, resp, _ := listRecords(t, &fakeUpstream{}, "", nil)
	if code != http.StatusOK || resp.TotalItems != 0 || resp.Items == nil {
		t.Errorf("empty zone: status %d, %+v", code, resp)
	}
}

// TestHandleListRecords_NoLimitOnPages: a list of more than 100 bunny.net pages
// was cut off without an error (issue #561). No token may get a part of a list
// that looks complete, and a scoped token still sees and counts only its own
// records.
func TestHandleListRecords_NoLimitOnPages(t *testing.T) {
	t.Parallel()
	const total = 1001 // 334 pages of fakeUpstream
	up := &fakeUpstream{}
	for i := 1; i <= total; i++ {
		up.records = append(up.records, bunny.Record{ID: int64(i), Type: 3 * (i % 2), Name: new("r")}) // odd: TXT, even: A
	}
	txtOnly := &auth.KeyInfo{KeyID: 1, Permissions: []*storage.Permission{
		{ZoneID: 123, AllowedActions: []string{"list_records"}, RecordTypes: []string{"TXT"}},
	}}
	for _, tc := range []struct {
		name, query string
		key         *auth.KeyInfo
		wantIDs     string
		wantMore    bool
		wantTotal   int
	}{
		{"admin, first page", "perPage=5", nil, "[1 2 3 4 5]", true, 1001},
		{"admin, last full page", "perPage=5&page=200", nil, "[996 997 998 999 1000]", true, 1001},
		{"admin, last page", "perPage=5&page=201", nil, "[1001]", false, 1001},
		{"scoped, first page", "perPage=5", txtOnly, "[1 3 5 7 9]", true, 501},
		{"scoped, explicit first page", "perPage=5&page=1", txtOnly, "[1 3 5 7 9]", true, 501},
		{"scoped, last page", "perPage=5&page=101", txtOnly, "[1001]", false, 501},
		{"scoped, past the end", "perPage=5&page=102", txtOnly, "[]", false, 501},
	} {
		code, resp, _ := listRecords(t, up, tc.query, tc.key)
		if code != http.StatusOK || fmt.Sprint(ids(resp.Items)) != tc.wantIDs || resp.HasMoreItems != tc.wantMore || resp.TotalItems != tc.wantTotal {
			t.Errorf("%s: status %d, records %v, total %d, more %v; want %s, %d, %v", tc.name, code,
				ids(resp.Items), resp.TotalItems, resp.HasMoreItems, tc.wantIDs, tc.wantTotal, tc.wantMore)
		}
	}
}

// TestHandleListRecords_PageExactlyFull: no further page if the records end
// together with the page.
func TestHandleListRecords_PageExactlyFull(t *testing.T) {
	t.Parallel()
	up := &fakeUpstream{records: upstreamRecords()[:5]}
	if _, resp, _ := listRecords(t, up, "perPage=5", nil); len(resp.Items) != 5 || resp.HasMoreItems {
		t.Errorf("%+v, want 5 records and no more", resp)
	}
}
