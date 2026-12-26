package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// The records of zone 1 in hiddenRecordProxy, for a token that may only use
// TXT records, with the name that goneRecord has (issue #537) or with any name.
const (
	goneRecord    = 10 // TXT, deleted between the proxy's check and the change
	hiddenRecord  = 11 // A
	hiddenName    = 12 // TXT, with another name
	missingRecord = 99 // not in the zone
)

// hiddenRecordProxy runs f with a proxy in front of a bunny.net that lists
// goneRecord and hiddenRecord, and answers every change with its 404, with the
// body that the real API sends. calls returns the requests that bunny.net got
// since the last call.
func hiddenRecordProxy(t *testing.T, f func(t *testing.T, p *timeoutProxy, calls func() []string)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		var got []string
		p := newTimeoutProxy(t, "info", func(w http.ResponseWriter, r *http.Request) {
			got = append(got, r.Method+" "+r.URL.Path)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			if r.Method == http.MethodGet {
				_, _ = fmt.Fprintf(w, `{"Id":1,"Domain":"a.example","Records":[{"Id":%d,"Type":3,"Name":"n","Value":"v"},`+
					`{"Id":%d,"Type":0,"Name":"secret-host","Value":"192.0.2.7"},`+
					`{"Id":%d,"Type":3,"Name":"secret-name","Value":"v"}]}`, goneRecord, hiddenRecord, hiddenName)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"ErrorKey":"dnszone.record.not_found","Field":"RecordId","Message":"The requested DNS zone record was not found"}`)
		})
		// The requests run one after the other, so got needs no lock.
		f(t, p, func() []string { c := got; got = nil; return c })
	})
}

// scopedAnswer returns the whole answer to the scoped token for a record of
// zone 1, see scopedZoneAnswer.
func scopedAnswer(t *testing.T, p *timeoutProxy, method string, record int, body string) string {
	t.Helper()
	return scopedZoneAnswer(t, p, method, 1, record, body)
}

// scopedZoneAnswer returns the whole answer to the scoped token: status,
// headers and body. Not in it are the request ID, which is always different,
// and the date, because retries take time.
func scopedZoneAnswer(t *testing.T, p *timeoutProxy, method string, zone, record int, body string) string {
	t.Helper()
	status, header, answer, err := p.doWithHeader(t, p.scoped, method, fmt.Sprintf("/dnszone/%d/records/%d", zone, record), body)
	if err != nil {
		t.Fatal(err)
	}
	header.Del("X-Request-ID")
	header.Del("Date")
	return fmt.Sprintf("%d %v %s", status, header, answer)
}

// TestHiddenRecord_LooksMissing: a scoped token cannot find out that a record
// exists whose type it may not use. It gets the same answer as for an ID that
// is not in the zone, and as for a 404 of bunny.net itself. Only the log has
// the real reason.
func TestHiddenRecord_LooksMissing(t *testing.T) {
	logs := captureStdout(t)
	hiddenRecordProxy(t, func(t *testing.T, p *timeoutProxy, calls func() []string) {
		for name, tc := range map[string]struct{ method, body string }{
			"delete":                {http.MethodDelete, ""},
			"update":                {http.MethodPost, `{"Type":3,"Value":"x"}`},
			"update without a type": {http.MethodPost, `{"Value":"x"}`},
			// Compared with the record, but only if the token may see it.
			"update with admin-only fields": {http.MethodPost, `{"Accelerated":false,"MonitorType":0}`},
		} {
			missing := scopedAnswer(t, p, tc.method, missingRecord, tc.body)
			if !strings.HasPrefix(missing, "404 ") || !strings.HasSuffix(missing, `{"error":"resource not found"}`+"\n") {
				t.Errorf("%s of a missing record: %s, want 404 resource not found", name, missing)
			}

			calls()
			before := len(logs())
			if hidden := scopedAnswer(t, p, tc.method, hiddenRecord, tc.body); hidden != missing {
				t.Errorf("%s: the token can tell a hidden record from a missing one:\nhidden:  %s\nmissing: %s", name, hidden, missing)
			}
			if got := calls(); !slices.Equal(got, []string{"GET /dnszone/1"}) {
				t.Errorf("%s of a hidden record: bunny.net got %v, want only the lookup", name, got)
			}
			var warnings []map[string]any
			for line := range strings.Lines(logs()[before:]) {
				var entry map[string]any
				if json.Unmarshal([]byte(line), &entry) == nil && entry["level"] == "WARN" {
					warnings = append(warnings, entry)
				}
			}
			if len(warnings) != 1 || warnings[0]["msg"] != "record type not permitted for this token" ||
				warnings[0]["zone_id"] != 1.0 || warnings[0]["record_id"] != float64(hiddenRecord) || warnings[0]["record_type"] != "A" {
				t.Errorf("%s of a hidden record: warnings %v, want one with the zone, the record and its type", name, warnings)
			}

			if gone := scopedAnswer(t, p, tc.method, goneRecord, tc.body); gone != missing {
				t.Errorf("%s: bunny.net's own 404 looks different:\nbunny.net: %s\nmissing:   %s", name, gone, missing)
			}
			if got := calls(); len(got) != 2 {
				t.Errorf("%s: bunny.net got %v, want the lookup and the change", name, got)
			}
		}
	})
}

// TestHiddenRecord_ByName: the same for a record whose type is allowed, but not
// its name. What the token sends is refused for every ID in the same way.
func TestHiddenRecord_ByName(t *testing.T) {
	logs := captureStdout(t)
	hiddenRecordProxy(t, func(t *testing.T, p *timeoutProxy, calls func() []string) {
		if _, err := p.store.CreateTokenWithPermissions(t.Context(), "named", false, auth.HashToken("named"), nil, []*storage.Permission{{ZoneID: 1,
			AllowedActions: []string{"add_record", "update_record", "delete_record"}, RecordTypes: []string{"TXT"}, RecordNames: []string{"n", "n.*"}}}); err != nil {
			t.Fatal(err)
		}
		p.scoped = "named"
		for _, tc := range []struct {
			name, method, body, status string
			calls                      int
		}{
			{"delete", http.MethodDelete, "", "404 ", 1},
			{"update", http.MethodPost, `{"Type":3,"Name":"n","Value":"x"}`, "404 ", 1},
			{"update without a name", http.MethodPost, `{"Value":"x"}`, "404 ", 1},
			{"update with admin-only fields", http.MethodPost, `{"MonitorType":0,"Accelerated":true}`, "404 ", 1},
			{"update with the name of the hidden record", http.MethodPost, `{"Type":3,"Name":"secret-name"}`, "403 ", 0},
			{"update with a missing name", http.MethodPost, `{"Type":3,"Name":"missing"}`, "403 ", 0},
			{"update with a name with the zone in it", http.MethodPost, `{"Type":3,"Name":"n.a.example"}`, "403 ", 1},
		} {
			calls()
			missing := scopedAnswer(t, p, tc.method, missingRecord, tc.body)
			if !strings.HasPrefix(missing, tc.status) {
				t.Errorf("%s of a missing record: %s, want %s", tc.name, missing, tc.status)
			}
			before := len(logs())
			for _, record := range []int{hiddenName, hiddenRecord} {
				if got := scopedAnswer(t, p, tc.method, record, tc.body); got != missing {
					t.Errorf("%s: the token can tell record %d from a missing one:\nhidden:  %s\nmissing: %s", tc.name, record, got, missing)
				}
			}
			if got := calls(); len(got) != 3*tc.calls || slices.ContainsFunc(got, func(c string) bool { return c != "GET /dnszone/1" }) {
				t.Errorf("%s: bunny.net got %v, want %d lookups", tc.name, got, 3*tc.calls)
			}
			if log := logs()[before:]; tc.status == "404 " && !strings.Contains(log, `"msg":"record name not permitted for this token"`) ||
				strings.Count(log, `"level":"WARN"`) != 2 || !strings.Contains(log, `"token_name":"named"`) {
				t.Errorf("%s: the log does not have the two refusals: %s", tc.name, log)
			}
		}

		// Adding: the answer does not depend on what is in the zone.
		add := func(body string) string {
			status, _, answer, err := p.doWithHeader(t, p.scoped, http.MethodPut, "/dnszone/1/records", body)
			if err != nil {
				t.Fatal(err)
			}
			return fmt.Sprint(status, " ", answer)
		}
		calls()
		if exists, missing := add(`{"Type":3,"Name":"secret-name","Value":"x"}`), add(`{"Type":3,"Name":"missing","Value":"x"}`); exists != missing || !strings.HasPrefix(exists, "403 ") {
			t.Errorf("add with the name of the hidden record: %s, with a missing name: %s; want the same 403", exists, missing)
		}
		if got := calls(); len(got) != 0 {
			t.Errorf("bunny.net got %v, want nothing", got)
		}
		// The lookup of the domain works, but bunny.net answers the add with 404.
		if got := add(`{"Type":3,"Name":"n","Value":"x"}`); !strings.HasPrefix(got, "404 ") {
			t.Errorf("allowed name: %s, want bunny.net's 404", got)
		}
		if got := calls(); !slices.Equal(got, []string{"GET /dnszone/1", "PUT /dnszone/1/records"}) {
			t.Errorf("bunny.net got %v, want the lookup and the new record", got)
		}
	})
}

// TestAddRecord_NoLookup: a token without a limit to names needs no lookup to
// add a record. With one, nothing is added if the lookup fails.
func TestAddRecord_NoLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var got []string
		p := newTimeoutProxy(t, "error", func(w http.ResponseWriter, r *http.Request) {
			got = append(got, r.Method)
			w.WriteHeader(http.StatusNotFound)
		})
		if _, err := p.store.CreateTokenWithPermissions(t.Context(), "named", false, auth.HashToken("named"), nil, []*storage.Permission{{ZoneID: 1,
			AllowedActions: []string{"add_record"}, RecordTypes: []string{"TXT"}, RecordNames: []string{"_acme-challenge"}}}); err != nil {
			t.Fatal(err)
		}
		for token, want := range map[string]string{p.scoped: http.MethodPut, p.admin: http.MethodPut, "named": http.MethodGet} {
			got = nil
			if status, answer, err := p.do(t, token, http.MethodPut, "/dnszone/1/records", recordBody); err != nil || status != http.StatusNotFound {
				t.Errorf("%d %s %v, want 404", status, answer, err)
			}
			if !slices.Equal(got, []string{want}) {
				t.Errorf("bunny.net got %v, want only %s", got, want)
			}
		}
	})
}

// TestLookupFails: if the proxy cannot read the zone before a change, it sends
// no change. The answer says so, and the log has no "change not confirmed".
func TestLookupFails(t *testing.T) {
	const zone = `"Records":[{"Id":10,"Type":3,"Name":"_acme-challenge","Value":"v"}]}`
	for name, tc := range map[string]struct {
		answer http.HandlerFunc
		status int
	}{
		"503":            {answerAfter(0, http.StatusServiceUnavailable, ""), http.StatusBadGateway},
		"no answer":      {answerAfter(time.Minute, http.StatusOK, ""), http.StatusGatewayTimeout},
		"broken":         {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, http.StatusBadGateway},
		"redirect":       {answerAfter(0, http.StatusFound, ""), http.StatusBadGateway},
		"not readable":   {answerAfter(0, http.StatusOK, "{"), http.StatusBadGateway},
		"another zone":   {answerAfter(0, http.StatusOK, `{"Id":2,"Domain":"b.example",`+zone), http.StatusBadGateway},
		"without an ID":  {answerAfter(0, http.StatusOK, `{"Domain":"a.example",`+zone), http.StatusBadGateway},
		"without a zone": {answerAfter(0, http.StatusOK, "null"), http.StatusBadGateway},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureStdout(t)
			synctest.Test(t, func(t *testing.T) {
				var changes atomic.Int32
				p := newTimeoutProxy(t, "info", func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet {
						changes.Add(1)
					}
					tc.answer(w, r)
				})
				if _, err := p.store.CreateTokenWithPermissions(t.Context(), "named", false, auth.HashToken("named"), nil, []*storage.Permission{{ZoneID: 1,
					AllowedActions: []string{"add_record", "update_record", "delete_record"}, RecordTypes: []string{"TXT"}, RecordNames: []string{"_acme-challenge"}}}); err != nil {
					t.Fatal(err)
				}
				for method, path := range map[string]string{http.MethodPut: "/dnszone/1/records", http.MethodPost: "/dnszone/1/records/10", http.MethodDelete: "/dnszone/1/records/10"} {
					status, body, err := p.do(t, "named", method, path, recordBody)
					if err != nil || status != tc.status || !strings.Contains(body, "Nothing was changed.") || strings.Contains(body, "may have been applied") {
						t.Errorf("%s: %d %s (error %v), want %d and that nothing was changed", method, status, body, err, tc.status)
					}
				}
				if n := changes.Load(); n != 0 {
					t.Errorf("%d changes were sent to bunny.net", n)
				}
			})
			if log := logs(); strings.Contains(log, "change not confirmed") {
				t.Errorf("log: %s", log)
			}
		})
	}
}

// TestHiddenRecord_RefusedRequests: a request that is refused because of what
// it asks gets the same answer for every record ID, and bunny.net gets no call.
func TestHiddenRecord_RefusedRequests(t *testing.T) {
	hiddenRecordProxy(t, func(t *testing.T, p *timeoutProxy, calls func() []string) {
		for name, tc := range map[string]struct{ body, status string }{
			"type of the hidden record":       {`{"Type":0,"Value":"192.0.2.9"}`, "403 "},
			"other forbidden type":            {`{"Type":4,"Value":"x"}`, "403 "},
			"unknown type":                    {`{"Type":999,"Value":"x"}`, "403 "},
			"admin-only field":                {`{"Type":3,"Value":"x","ScriptId":42}`, "400 "},
			"admin-only field without a type": {`{"ScriptId":42}`, "400 "},
			"broken JSON":                     {`{"Type":`, "400 "},
		} {
			calls()
			missing := scopedAnswer(t, p, http.MethodPost, missingRecord, tc.body)
			if !strings.HasPrefix(missing, tc.status) {
				t.Errorf("%s: %s, want %s", name, missing, tc.status)
			}
			for _, record := range []int{hiddenRecord, goneRecord} {
				if got := scopedAnswer(t, p, http.MethodPost, record, tc.body); got != missing {
					t.Errorf("%s: record %d: %s\nmissing record: %s", name, record, got, missing)
				}
			}
			if got := calls(); len(got) != 0 {
				t.Errorf("%s: bunny.net got %v, want nothing", name, got)
			}
		}
	})
}

// TestHiddenRecord_NoLookup: when the proxy cannot look the record up, or the
// token may not use the zone, the answer is the same for every record ID, and
// no change goes to bunny.net.
func TestHiddenRecord_NoLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lookup int // bunny.net's status for the lookup
		p := newTimeoutProxy(t, "error", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/dnszone/1" {
				t.Errorf("bunny.net got %s %s, want only the lookup in zone 1", r.Method, r.URL.Path)
			}
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(lookup)
		})
		for _, tc := range []struct {
			zone, lookup int
			status       string
		}{
			{1, http.StatusTooManyRequests, "429 "},
			{1, http.StatusServiceUnavailable, "502 "},
			{1, http.StatusNotFound, "404 "}, // the zone is gone
			{2, http.StatusOK, "403 "},       // not a zone of the token: no lookup
		} {
			lookup = tc.lookup
			for method, body := range map[string]string{http.MethodDelete: "", http.MethodPost: `{"Value":"x"}`} {
				missing := scopedZoneAnswer(t, p, method, tc.zone, missingRecord, body)
				if !strings.HasPrefix(missing, tc.status) {
					t.Errorf("%s in zone %d, lookup %d: %s, want %s", method, tc.zone, tc.lookup, missing, tc.status)
				}
				for _, record := range []int{hiddenRecord, goneRecord} {
					if got := scopedZoneAnswer(t, p, method, tc.zone, record, body); got != missing {
						t.Errorf("%s in zone %d, lookup %d: record %d: %s\nmissing record: %s", method, tc.zone, tc.lookup, record, got, missing)
					}
				}
			}
		}
	})
}
