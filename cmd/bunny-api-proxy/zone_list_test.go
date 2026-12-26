package main

// GET /dnszone for a token limited to named zones (issue #474): the proxy
// reads the token's zones one by one and builds the list itself, so the list
// must not depend on, or reveal, any other zone of the account. All tests run
// the real stack.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/storage"
	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

// zoneList is the answer to GET /dnszone. raw has the items with all fields.
type zoneList struct {
	CurrentPage, TotalItems int
	HasMoreItems            bool
	Items                   []struct {
		ID      int64 `json:"Id"`
		Domain  string
		Records []struct{ Type int }
	}
	raw []json.RawMessage
}

func (l zoneList) ids() []int64 {
	ids := make([]int64, 0, len(l.Items))
	for _, z := range l.Items {
		ids = append(ids, z.ID)
	}
	return ids
}

func parseZoneList(t *testing.T, body []byte) zoneList {
	t.Helper()
	var l zoneList
	var raw struct{ Items []json.RawMessage }
	if err := json.Unmarshal(body, &l); err != nil {
		t.Fatalf("not a zone list: %v: %s", err, body)
	}
	if err := json.Unmarshal(body, &raw); err != nil || raw.Items == nil {
		t.Fatalf("Items must be a list (%v): %s", err, body)
	}
	l.raw = raw.Items
	return l
}

const roleZones = "token for named zones"

// giveZones creates the token of roleZones: TXT records in the given zones.
func (e *matrixEnv) giveZones(t *testing.T, zones ...int64) {
	t.Helper()
	ids, err := json.Marshal(zones)
	if err != nil {
		t.Fatal(err)
	}
	e.tokens[roleZones] = e.createToken(t, e.tokens[roleAdmin], fmt.Sprintf(
		`{"name":"zones","is_admin":false,"zones":%s,"actions":["add_record"],"record_types":["TXT"]}`, ids)).Token
}

// grant creates a scoped token with exactly these permissions.
func (e *matrixEnv) grant(t *testing.T, role string, perms ...storage.Permission) {
	t.Helper()
	token, err := e.store.CreateToken(context.Background(), role, false, auth.HashToken(role))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range perms {
		p.AllowedActions = []string{"list_records"}
		if _, err := e.store.AddPermissionForToken(context.Background(), token.ID, &p); err != nil {
			t.Fatal(err)
		}
	}
	e.tokens[role] = role
}

func (e *matrixEnv) listZones(t *testing.T, role, query string) zoneList {
	t.Helper()
	status, body := e.do(role, http.MethodGet, "/dnszone"+query, "")
	if status != http.StatusOK {
		t.Fatalf("GET /dnszone%s = %d %s, want 200", query, status, body)
	}
	return parseZoneList(t, body)
}

// TestZoneList_PagesAndSearch: page, perPage, search and the totals are those
// of the token's own zones, in the order of their IDs.
func TestZoneList_PagesAndSearch(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newMatrixEnv(t)
	own := make([]int64, 0, 7)
	for i := range 7 {
		own = append(own, e.mock.AddZone(fmt.Sprintf("Own%d.example", i)))
		e.mock.AddZone(fmt.Sprintf("own%d.foreign.example", i)) // matches the searches, but is not the token's
	}
	shuffled := []int64{own[6], own[2], own[0], own[4], own[1], own[5], own[3]}
	e.giveZones(t, shuffled...)

	for _, tc := range []struct {
		query string
		want  []int64
		page  int
		total int
		more  bool
	}{
		{"", own, 1, 7, false},
		{"?perPage=5", own[:5], 1, 7, true},
		{"?perPage=5&page=2", own[5:], 2, 7, false},
		{"?perPage=7", own, 1, 7, false},
		{"?perPage=100", own, 1, 7, false},
		{"?perPage=5&page=3", nil, 3, 7, false},
		{"?perPage=5&page=" + strconv.Itoa(math.MaxInt), nil, math.MaxInt, 7, false},
		{"?page=" + strconv.Itoa(math.MaxInt/1000+2), nil, math.MaxInt/1000 + 2, 7, false}, // (page-1)*perPage just overflows
		{"?page=0&perPage=0", own, 1, 7, false},                                            // as if not given
		{"?page=-1&perPage=-1", own, 1, 7, false},
		{"?perPage=100000", own, 1, 7, false}, // bunny.net's maximum is 1000
		{"?search=own3.example", own[3:4], 1, 1, false},
		{"?search=OWN3.EX", own[3:4], 1, 1, false},
		{"?search=.example", own, 1, 7, false},
		{"?search=own&perPage=5&page=2", own[5:], 2, 7, false},
		{"?search=www.own3.example", nil, 1, 0, false},
		{"?search=foreign", nil, 1, 0, false},
		{"?search=allowed.example", nil, 1, 0, false}, // exists, but is not the token's
	} {
		l := e.listZones(t, roleZones, tc.query)
		if !slices.Equal(l.ids(), tc.want) || l.CurrentPage != tc.page || l.TotalItems != tc.total || l.HasMoreItems != tc.more {
			t.Errorf("GET /dnszone%s = zones %v, page %d, total %d, more %v; want %v, %d, %d, %v", tc.query,
				l.ids(), l.CurrentPage, l.TotalItems, l.HasMoreItems, tc.want, tc.page, tc.total, tc.more)
		}
	}
	for _, query := range []string{"?page=x", "?perPage=x"} {
		if status, body := e.do(roleZones, http.MethodGet, "/dnszone"+query, ""); status != http.StatusBadRequest {
			t.Errorf("GET /dnszone%s = %d %s, want 400", query, status, body)
		}
	}
}

// TestZoneList_SameItemAsGetZone: a listed zone has the same fields as in
// GET /dnszone/{id}, and the same as in bunny.net's own list, except for the
// two fields of a record that a scoped token gets as null.
func TestZoneList_SameItemAsGetZone(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newMatrixEnv(t)
	e.grant(t, "all types", storage.Permission{ZoneID: e.allowedZone, RecordTypes: allTypeNames(t)})
	e.giveZones(t, e.allowedZone)
	for _, role := range []string{roleZones, "all types"} {
		_, single := e.do(role, http.MethodGet, fmt.Sprintf("/dnszone/%d", e.allowedZone), "")
		l := e.listZones(t, role, "")
		if len(l.raw) != 1 || !bytes.Equal(l.raw[0], bytes.TrimSpace(single)) {
			t.Errorf("%s: list %s\ndiffers from the zone %s", role, l.raw, single)
		}
	}
	scoped := e.listZones(t, "all types", "")
	admin := e.listZones(t, roleAdmin, "?search=allowed.example")
	hidden := regexp.MustCompile(`"(LinkName|EnviromentalVariables)":("[^"]*"|\[[^\]]*\])`)
	if len(admin.raw) != 1 || !bytes.Equal(hidden.ReplaceAll(admin.raw[0], []byte(`"$1":null`)), scoped.raw[0]) {
		t.Errorf("list for all types %s\ndiffers from the admin's %s", scoped.raw, admin.raw)
	}
}

// TestZoneList_Permissions: a token sees the record types of its permission
// for each zone, and without a permission no zones at all.
func TestZoneList_Permissions(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newMatrixEnv(t)
	records := func() []mockbunny.Record {
		return []mockbunny.Record{{Type: txtType, Name: "txt", Value: "v", TTL: 300}, {Type: aType, Name: "a", Value: "192.0.2.8", TTL: 300}}
	}
	first, second := e.mock.AddZoneWithRecords("first.example", records()), e.mock.AddZoneWithRecords("second.example", records())
	e.grant(t, "no permission")
	e.grant(t, "different types",
		storage.Permission{ZoneID: second, RecordTypes: []string{"A"}},
		storage.Permission{ZoneID: first, RecordTypes: []string{"TXT"}},
		storage.Permission{ZoneID: e.allowedZone, RecordTypes: []string{"MX"}})

	if l := e.listZones(t, "no permission", ""); len(l.Items) != 0 || l.TotalItems != 0 || l.HasMoreItems {
		t.Errorf("a token without permissions gets %+v", l)
	}
	l := e.listZones(t, "different types", "")
	if want := []int64{e.allowedZone, first, second}; !slices.Equal(l.ids(), want) || l.TotalItems != 3 {
		t.Fatalf("zones %v, total %d, want %v", l.ids(), l.TotalItems, want)
	}
	if got := fmt.Sprint(l.Items[0].Records, l.Items[1].Records, l.Items[2].Records); got != "[] [{3}] [{0}]" {
		t.Errorf("record types %s, want none, TXT (3) and A (0)", got)
	}
}

// TestZoneList_LimitedUpstreamKey: the proxy's bunny.net key covers only some
// zones. The zones it does not cover are left out; when it covers none of the
// token's zones, the answer is 502.
func TestZoneList_LimitedUpstreamKey(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	ids := newMatrixEnv(t) // every new environment has the same IDs
	const deleted = 999999
	for _, tc := range []struct {
		name          string
		covered, zone []int64
		status        int
		want          []int64
	}{
		{"the token's zone", []int64{ids.allowedZone}, []int64{ids.allowedZone}, http.StatusOK, []int64{ids.allowedZone}},
		{"one of the token's two zones", []int64{ids.allowedZone}, []int64{ids.otherZone, ids.allowedZone}, http.StatusOK, []int64{ids.allowedZone}},
		{"another zone", []int64{ids.otherZone}, []int64{ids.allowedZone}, http.StatusBadGateway, nil},
		{"none of the token's two zones", []int64{1}, []int64{ids.otherZone, ids.allowedZone}, http.StatusBadGateway, nil},
		{"the token's zone, another one is deleted", []int64{ids.allowedZone, deleted}, []int64{deleted, ids.allowedZone}, http.StatusOK, []int64{ids.allowedZone}},
		{"a deleted zone, the other one refused", []int64{deleted}, []int64{deleted, ids.allowedZone}, http.StatusBadGateway, nil},
		{"all zones, the token's zone is deleted", nil, []int64{deleted}, http.StatusOK, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := upstreamKey(mockbunny.PermissionRead, mockbunny.PermissionUpdate)
			key.ZoneIDs = tc.covered
			e := newMatrixEnvWithKey(t, key)
			e.giveZones(t, tc.zone...)
			status, body := e.do(roleZones, http.MethodGet, "/dnszone", "")
			if status != tc.status {
				t.Fatalf("status %d %s, want %d", status, body, tc.status)
			}
			if status == http.StatusOK {
				if l := parseZoneList(t, body); !slices.Equal(l.ids(), tc.want) || l.TotalItems != len(tc.want) {
					t.Errorf("zones %v, total %d, want %v", l.ids(), l.TotalItems, tc.want)
				}
			} else if !strings.Contains(string(body), "the proxy's bunny.net key is not allowed") || strings.Contains(string(body), "example") {
				t.Errorf("want only the general message about the key: %s", body)
			}
		})
	}
}

// slowZones is a fake bunny.net that answers GET /dnszone/{id} with a zone,
// unless answer handles the request (returns true). It counts the requests.
type slowZones struct {
	answer func(w http.ResponseWriter, r *http.Request, id string) bool

	mu               sync.Mutex
	open, most, seen int
	other            []string // requests for anything but a zone
}

func (z *slowZones) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	z.mu.Lock()
	z.seen++
	z.open++
	z.most = max(z.most, z.open)
	id, ok := strings.CutPrefix(r.URL.Path, "/dnszone/")
	if !ok {
		z.other = append(z.other, r.URL.String())
	}
	z.mu.Unlock()
	defer func() {
		z.mu.Lock()
		z.open--
		z.mu.Unlock()
	}()
	if z.answer == nil || !z.answer(w, r, id) {
		_, _ = fmt.Fprintf(w, `{"Id":%s,"Domain":"zone%s.example","Records":[]}`, id, id)
	}
}

// zonesToken creates a token for zones 1 to n.
func (p *timeoutProxy) zonesToken(t *testing.T, n int) string {
	t.Helper()
	zones := make([]int64, n)
	for i := range zones {
		zones[i] = int64(i + 1)
	}
	return p.storeToken(t, "zones-token", zones...)
}

// TestZoneList_FailedZone: when one zone cannot be read, for another reason
// than 403 or 404, the whole request fails, at once and without starting
// more. It never answers with an incomplete list.
func TestZoneList_FailedZone(t *testing.T) {
	const zones = 20
	hang := func(r *http.Request) { // until the proxy gives up
		select {
		case <-r.Context().Done():
		case <-time.After(time.Hour):
		}
	}
	answer := func(status int, body string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	for _, tc := range []struct {
		name       string
		failing    func(http.ResponseWriter, *http.Request) // zone 3
		othersHang bool
		wantStatus int
		wantBody   string
		wantAfter  time.Duration
	}{
		{"times out", func(_ http.ResponseWriter, r *http.Request) { hang(r) }, false,
			http.StatusGatewayTimeout, "did not answer in time", requestDeadline},
		{"401", answer(http.StatusUnauthorized, ""), true,
			http.StatusBadGateway, "upstream authentication failed", 0},
		{"503", answer(http.StatusServiceUnavailable, ""), true,
			http.StatusBadGateway, "HTTP 503", 7 * time.Second}, // after 3 retries
		{"429", answer(http.StatusTooManyRequests, ""), true,
			http.StatusTooManyRequests, rateLimitAnswer, 0},
		{"403 of a gateway", answer(http.StatusForbidden, "<html>"), true,
			http.StatusBadGateway, "not allowed", 0},
		{"another zone", answer(http.StatusOK, `{"Id":77,"Domain":"foreign.example"}`), true,
			http.StatusBadGateway, "unexpected answer", 0},
		{"null", answer(http.StatusOK, "null"), true,
			http.StatusBadGateway, "not readable", 0},
		{"not a zone", answer(http.StatusOK, "<html>"), true,
			http.StatusBadGateway, "not readable", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &slowZones{answer: func(w http.ResponseWriter, r *http.Request, id string) bool {
					switch {
					case id == "3":
						tc.failing(w, r)
						return true
					case tc.othersHang:
						hang(r)
						return true
					}
					return false
				}}
				p := newTimeoutProxy(t, "error", upstream.ServeHTTP)
				token := p.zonesToken(t, zones)
				start := time.Now()
				status, body, err := p.do(t, token, http.MethodGet, "/dnszone", "")
				if err != nil || status != tc.wantStatus || !strings.Contains(body, tc.wantBody) || strings.Contains(body, "example") {
					t.Errorf("answer %d %s (error %v), want %d with only %q", status, body, err, tc.wantStatus, tc.wantBody)
				}
				if after := time.Since(start); after != tc.wantAfter {
					t.Errorf("answered after %v, want %v", after, tc.wantAfter)
				}
				synctest.Wait()
				upstream.mu.Lock()
				defer upstream.mu.Unlock()
				if upstream.open != 0 {
					t.Errorf("%d requests to bunny.net still open after the answer", upstream.open)
				}
				if tc.othersHang && upstream.seen > 5+3 { // 3 retries
					t.Errorf("%d requests to bunny.net, want no new ones after the failure", upstream.seen)
				}
			})
		})
	}
}

// TestZoneList_AFewAtATime: the zones are read in parallel, 5 at a time, and
// all of them share the deadline of the request.
func TestZoneList_AFewAtATime(t *testing.T) {
	for _, tc := range []struct {
		zones      int
		each       time.Duration
		wantStatus int
		wantAfter  time.Duration
	}{
		{1, time.Second, http.StatusOK, time.Second},
		{12, time.Second, http.StatusOK, 3 * time.Second},
		{12, 11 * time.Second, http.StatusGatewayTimeout, requestDeadline},
	} {
		t.Run(fmt.Sprintf("%d zones, %v each", tc.zones, tc.each), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &slowZones{answer: func(http.ResponseWriter, *http.Request, string) bool {
					time.Sleep(tc.each)
					return false
				}}
				p := newTimeoutProxy(t, "error", upstream.ServeHTTP)
				token := p.zonesToken(t, tc.zones)
				start := time.Now()
				status, body, err := p.do(t, token, http.MethodGet, "/dnszone", "")
				if after := time.Since(start); err != nil || status != tc.wantStatus || after != tc.wantAfter {
					t.Fatalf("answer %d after %v (%v), want %d after %v: %s", status, after, err, tc.wantStatus, tc.wantAfter, body)
				}
				if status == http.StatusOK {
					if l := parseZoneList(t, []byte(body)); len(l.Items) != tc.zones || !slices.IsSorted(l.ids()) {
						t.Errorf("zones %v, want 1 to %d", l.ids(), tc.zones)
					}
				}
				upstream.mu.Lock()
				defer upstream.mu.Unlock()
				if upstream.most > 5 || len(upstream.other) != 0 {
					t.Errorf("%d requests at once (want at most 5), other requests %v", upstream.most, upstream.other)
				}
			})
		})
	}
}

// TestZoneFields_ScopedToken: a scoped token sees every field that bunny.Zone
// has, so a new one there needs a decision: if it is about more than the zone
// and its records, hide it as scopedRecord does. For a new field of a record,
// TestRecordFields_Answers fails.
func TestZoneFields_ScopedToken(t *testing.T) {
	want := []string{"CertificateKeyType", "CustomNameserversEnabled", "DateCreated", "DateModified", "DnsSecEnabled", "Domain", "Id",
		"LogAnonymizationType", "LoggingEnabled", "LoggingIPAnonymizationEnabled", "Nameserver1", "Nameserver2", "NameserversDetected",
		"NameserversNextCheck", "Records", "SoaEmail"}
	synctest.Test(t, func(t *testing.T) {
		p := newTimeoutProxy(t, "error", answerAfter(0, http.StatusOK, `{"Id":1,"Domain":"a.example","FieldThatIsNotInTheSpec":"secret"}`))
		status, body, err := p.do(t, p.scoped, http.MethodGet, "/dnszone/1", "")
		var zone map[string]any
		if err != nil || status != http.StatusOK || json.Unmarshal([]byte(body), &zone) != nil {
			t.Fatalf("%d %s (%v)", status, body, err)
		}
		if got := slices.Sorted(maps.Keys(zone)); !slices.Equal(got, want) {
			t.Errorf("fields %v, want %v", got, want)
		}
	})
}
