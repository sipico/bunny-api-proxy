package main

// Defense in depth (issue #548): answers of bunny.net that are readable, but
// not what was asked for. bunny.net has never been seen to send them. A scoped
// token gets nothing from them that it may not see. Through the whole
// production stack, see upstream_timeout_test.go.

import (
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
)

// TestWrongAnswer_AnotherZone: GET /dnszone/{zoneID} gives 502 when the answer
// is not that zone, for an admin too: nobody should work on the wrong zone.
func TestWrongAnswer_AnotherZone(t *testing.T) {
	const rest = `"Domain":"secret.example","SoaEmail":"secret@secret.example","Records":[{"Id":10,"Type":3,"Name":"secret","Value":"secret"}]}`
	for name, answer := range map[string]string{
		"another ID": `{"Id":2,` + rest,
		"no ID":      `{` + rest,
		"ID null":    `{"Id":null,` + rest,
		"empty":      `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newTimeoutProxy(t, "error", answerAfter(0, http.StatusOK, answer))
				for _, tc := range [][2]string{{p.scoped, "/dnszone/1"}, {p.admin, "/dnszone/1"}, {p.scoped, "/dnszone"}} {
					status, body, err := p.do(t, tc[0], http.MethodGet, tc[1], "")
					if err != nil || status != http.StatusBadGateway || strings.Contains(body, "secret") {
						t.Errorf("GET %s (admin %t): %d %s (%v), want 502 with nothing of the zone", tc[1], tc[0] == p.admin, status, body, err)
					}
				}
			})
		})
	}
}

// TestWrongAnswer_RecordWithoutType: a record without a type is not an A
// record, although that type is number 0. A token for A records does not see
// it and cannot delete or change it.
func TestWrongAnswer_RecordWithoutType(t *testing.T) {
	for name, field := range map[string]string{"left out": "", "null": `"Type":null,`} {
		t.Run(name, func(t *testing.T) {
			recordProxyWith(t, `{"Id":13,`+field+`"Name":"secret","Value":"secret"},`+upstreamPlainRecord, func(t *testing.T, p *timeoutProxy, written func() []string) {
				tokenA := p.createToken(t, p.admin, `{"name":"a","is_admin":false,"zones":[1],"actions":["list_records","update_record","delete_record"],"record_types":["A"]}`)
				for _, path := range []string{"/dnszone", "/dnszone/1", "/dnszone/1/records"} {
					status, body, err := p.do(t, tokenA, http.MethodGet, path, "")
					if err != nil || status != http.StatusOK || strings.Contains(body, "secret") || len(recordsIn(t, body)) != 1 {
						t.Errorf("GET %s: %d %s (%v), want only the A record", path, status, body, err)
					}
					if status, body, err := p.do(t, p.admin, http.MethodGet, path, ""); err != nil || status != http.StatusOK || len(recordsIn(t, body)) != 2 {
						t.Errorf("GET %s as admin: %d %s (%v), want both records", path, status, body, err)
					}
				}
				for _, method := range []string{http.MethodDelete, http.MethodPost} {
					status, body, err := p.do(t, tokenA, method, "/dnszone/1/records/13", `{"Value":"192.0.2.8"}`)
					if got := written(); err != nil || status != http.StatusNotFound || len(got) != 0 {
						t.Errorf("%s: %d %s (%v), bunny.net got %q, want 404 and no change", method, status, body, err, got)
					}
				}
			})
		})
	}
}

// TestWrongAnswer_SameIDTwice: if two records of a zone have the same ID,
// nobody knows which one a change is for. A scoped token must be allowed to
// use both of them.
func TestWrongAnswer_SameIDTwice(t *testing.T) {
	const txt, mx = `{"Id":13,"Type":3,"Name":"n","Value":"v"}`, `{"Id":13,"Type":4,"Name":"n","Value":"secret"}`
	for name, records := range map[string]string{"allowed one first": txt + "," + mx, "allowed one last": mx + "," + txt} {
		t.Run(name, func(t *testing.T) {
			recordProxyWith(t, records, func(t *testing.T, p *timeoutProxy, written func() []string) {
				for _, method := range []string{http.MethodDelete, http.MethodPost} {
					status, body, err := p.do(t, p.scoped, method, "/dnszone/1/records/13", `{"Value":"x"}`)
					if got := written(); err != nil || status != http.StatusNotFound || len(got) != 0 {
						t.Errorf("%s: %d %s (%v), bunny.net got %q, want 404 and no change", method, status, body, err, got)
					}
				}
			})
		})
	}
}
