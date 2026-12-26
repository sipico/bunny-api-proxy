package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
)

// The records of zone 1 in hiddenRecordProxy, for a token that may only use
// TXT records.
const (
	goneRecord    = 10 // TXT, deleted between the proxy's check and the change
	hiddenRecord  = 11 // A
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
					`{"Id":%d,"Type":0,"Name":"secret-host","Value":"192.0.2.7"}]}`, goneRecord, hiddenRecord)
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
