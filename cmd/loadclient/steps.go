package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

// zone is a zone in mockbunny, with a token that may only use the TXT records
// for ACME challenges in it.
type zone struct {
	id     int64
	domain string
	token  string
}

// Record types of bunny.net.
const (
	typeA   = 0
	typeTXT = 3
)

type record struct {
	ID    int64  `json:"Id,omitempty"`
	Type  int    `json:"Type"`
	Name  string `json:"Name"`
	Value string `json:"Value"`
	TTL   int    `json:"Ttl"`
}

// request is one request and the answer it must get.
type request struct {
	step         string // its name in the report
	method, path string
	key          string
	body         any
	status       int   // expected
	answer       any   // decoded from the body, if not nil
	check        check // of the decoded answer, if not nil
}

type check func() error

// send sends a request to base and checks the answer.
func (l *load) send(ctx context.Context, base string, r request) error {
	var body io.Reader = http.NoBody
	if r.body != nil {
		encoded, err := json.Marshal(r.body)
		if err != nil {
			return err
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, base+r.path, body)
	if err != nil {
		return err
	}
	req.Header.Set("AccessKey", r.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := l.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close() //nolint:errcheck // only read
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != r.status {
		return &wrongAnswer{fmt.Sprintf("status %d instead of %d", resp.StatusCode, r.status), fmt.Sprintf("%.200s", bytes.TrimSpace(answer))}
	}
	if r.answer != nil {
		if err := json.Unmarshal(answer, r.answer); err != nil {
			return &wrongAnswer{"not the expected JSON", fmt.Sprintf("%v in %.200s", err, answer)}
		}
	}
	if r.check != nil {
		return r.check()
	}
	return nil
}

// setup makes the zones in mockbunny and the tokens in the proxy.
func (l *load) setup(ctx context.Context) error {
	l.prefix = "load-" + strings.ToLower(rand.Text()[:8]) + "-"
	l.zone = make([]zone, l.zones)
	for i := range l.zone {
		z := &l.zone[i]
		z.domain = fmt.Sprintf("%s%d.example", l.prefix, i)
		z.token = l.key // for -direct
		var made struct {
			ID int64 `json:"Id"`
		}
		if err := l.send(ctx, l.mock, request{method: http.MethodPost, path: "/admin/zones",
			body: map[string]string{"domain": z.domain}, status: http.StatusCreated, answer: &made}); err != nil {
			return fmt.Errorf("making a zone in mockbunny: %w", err)
		}
		z.id = made.ID
		for n := range l.records {
			if err := l.send(ctx, l.mock, request{method: http.MethodPost, path: fmt.Sprintf("/admin/zones/%d/records", z.id),
				body: record{Type: typeA, Name: fmt.Sprintf("host%d", n), Value: "192.0.2.1", TTL: 300}, status: http.StatusCreated}); err != nil {
				return fmt.Errorf("making a record in mockbunny: %w", err)
			}
		}
	}
	if l.direct {
		return nil
	}

	var err error
	if l.admin, err = l.createToken(ctx, l.key, map[string]any{"name": "load-admin", "is_admin": true}); err != nil {
		return fmt.Errorf("creating the admin token (does the proxy have a new database?): %w", err)
	}
	for i := range l.zone {
		z := &l.zone[i]
		var found struct{ Domain string }
		err := l.send(ctx, l.proxy, request{method: http.MethodGet, path: fmt.Sprintf("/dnszone/%d", z.id), key: l.admin, status: http.StatusOK, answer: &found})
		if err == nil && found.Domain != z.domain {
			err = fmt.Errorf("zone %d is %q", z.id, found.Domain)
		}
		if err != nil {
			return fmt.Errorf("the proxy does not use this mockbunny: %w", err)
		}
		if z.token, err = l.createToken(ctx, l.admin, scopedToken(z)); err != nil {
			return fmt.Errorf("creating a scoped token: %w", err)
		}
	}
	return nil
}

func scopedToken(z *zone) map[string]any {
	return map[string]any{
		"name": "load-" + z.domain, "is_admin": false, "zones": []int64{z.id},
		"actions":      []string{"list_zones", "get_zone", "list_records", "add_record", "update_record", "delete_record"},
		"record_types": []string{"TXT"},
		"record_names": []string{"_acme-challenge", "_acme-challenge.*"},
	}
}

func (l *load) createToken(ctx context.Context, key string, body any) (string, error) {
	var made struct {
		Token string `json:"token"`
	}
	err := l.send(ctx, l.proxy, request{method: http.MethodPost, path: "/admin/api/tokens", key: key, body: body,
		status: http.StatusCreated, answer: &made})
	return made.Token, err
}

// adminEvery is how many cycles have one with the steps of an admin and a
// client that leaves: they are rare in real use too.
const adminEvery = 10

// cycle does what an ACME client does, and a few things that must be refused.
// Each of these parts ends at its first wrong answer, but does not stop the
// others. The records and tokens that it leaves behind harm no other cycle.
func (l *load) cycle(ctx context.Context, worker, n int) {
	z := &l.zone[worker%len(l.zone)]
	err := l.challenge(ctx, z, worker, n)
	if !l.direct {
		err = cmp.Or(err, l.refusals(ctx, z))
		if n%adminEvery == 0 {
			err = cmp.Or(err, l.adminSteps(ctx, z))
		}
	}
	if err != nil && !errors.Is(err, errStopped) && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond) // do not spin if nothing answers
	}
}

// step sends one request of a cycle and counts it. A request that has started
// is finished, also after the end of the run.
func (l *load) step(ctx context.Context, r request) error {
	if err := l.wait(ctx); err != nil {
		return err
	}
	base := l.proxy
	if l.direct {
		base = l.mock
	}
	start := time.Now()
	err := l.send(context.WithoutCancel(ctx), base, r)
	l.stats.add(r.step, time.Since(start), err)
	return err
}

// challenge finds the zone, adds a TXT record, reads and changes it, and
// deletes it again.
func (l *load) challenge(ctx context.Context, z *zone, worker, n int) error {
	name := fmt.Sprintf("_acme-challenge.w%d", worker)
	value := func(version string) string { return fmt.Sprintf("%s-%d-%d", version, worker, n) }
	zonePath := fmt.Sprintf("/dnszone/%d", z.id)
	added := record{Type: typeTXT, Name: name, Value: value("first"), TTL: 120}

	var zones zoneList
	if err := l.step(ctx, request{step: "find zone", method: http.MethodGet, path: "/dnszone?search=" + z.domain, key: z.token,
		status: http.StatusOK, answer: &zones, check: func() error { return l.onlyZone(zones, z) }}); err != nil {
		return err
	}

	var made record
	if err := l.step(ctx, request{step: "add record", method: http.MethodPut, path: zonePath + "/records", key: z.token, body: added,
		status: http.StatusCreated, answer: &made, check: func() error { return has([]record{made}, made.ID, added.Value) }}); err != nil {
		return err
	}
	recordPath := fmt.Sprintf("%s/records/%d", zonePath, made.ID)

	var list recordList
	if err := l.step(ctx, request{step: "list records", method: http.MethodGet, path: zonePath + "/records", key: z.token,
		status: http.StatusOK, answer: &list, check: func() error {
			return cmp.Or(l.onlyVisible(list.Items), has(list.Items, made.ID, added.Value))
		}}); err != nil {
		return err
	}

	changed := added
	changed.Value = value("second")
	if err := l.step(ctx, request{step: "update record", method: http.MethodPost, path: recordPath, key: z.token, body: changed,
		status: http.StatusNoContent}); err != nil {
		return err
	}

	var details zoneAnswer
	if err := l.step(ctx, request{step: "get zone", method: http.MethodGet, path: zonePath, key: z.token,
		status: http.StatusOK, answer: &details, check: func() error {
			return cmp.Or(l.onlyVisible(details.Records), has(details.Records, made.ID, changed.Value))
		}}); err != nil {
		return err
	}
	if err := l.step(ctx, request{step: "delete record", method: http.MethodDelete, path: recordPath, key: z.token,
		status: http.StatusNoContent}); err != nil {
		return err
	}
	var left recordList
	return l.step(ctx, request{step: "list after delete", method: http.MethodGet, path: zonePath + "/records", key: z.token,
		status: http.StatusOK, answer: &left, check: func() error {
			if slices.ContainsFunc(left.Items, func(r record) bool { return r.ID == made.ID }) {
				return &wrongAnswer{"deleted record is still there", recordPath}
			}
			return l.onlyVisible(left.Items)
		}})
}

type zoneAnswer struct {
	ID      int64 `json:"Id"`
	Domain  string
	Records []record
}

type zoneList struct{ Items []zoneAnswer }

type recordList struct{ Items []record }

// onlyZone checks that a scoped token sees its own zone and no other.
func (l *load) onlyZone(zones zoneList, z *zone) error {
	for _, found := range zones.Items {
		if found.ID != z.id {
			return &wrongAnswer{"LEAK: the token sees another zone", found.Domain}
		}
	}
	if len(zones.Items) != 1 {
		return &wrongAnswer{"wrong number of zones", fmt.Sprintf("%d instead of 1, %s", len(zones.Items), z.domain)}
	}
	return l.onlyVisible(zones.Items[0].Records)
}

// allZones checks that an admin sees every zone of this run, with the records
// that scoped tokens may not see.
func (l *load) allZones(zones zoneList) error {
	if len(zones.Items) != l.zones {
		return &wrongAnswer{"wrong number of zones", fmt.Sprintf("%d instead of %d", len(zones.Items), l.zones)}
	}
	for _, z := range zones.Items {
		hidden := 0
		for _, r := range z.Records {
			if r.Type == typeA {
				hidden++
			}
		}
		if hidden != l.records {
			return &wrongAnswer{"wrong number of A records", fmt.Sprintf("%d instead of %d in %s", hidden, l.records, z.Domain)}
		}
	}
	return nil
}

// has checks that the record is there with this value.
func has(records []record, id int64, value string) error {
	for _, r := range records {
		if r.ID == id && r.ID != 0 {
			if r.Value != value {
				return &wrongAnswer{"wrong value", fmt.Sprintf("record %d has %q instead of %q", id, r.Value, value)}
			}
			return nil
		}
	}
	return &wrongAnswer{"record is missing", fmt.Sprint(id)}
}

// onlyVisible checks that a scoped token sees nothing but its own records.
func (l *load) onlyVisible(records []record) error {
	for _, r := range records {
		if !l.direct && (r.Type != typeTXT || !strings.HasPrefix(r.Name, "_acme-challenge")) {
			return &wrongAnswer{"LEAK: the token sees another record", fmt.Sprintf("%q of type %d", r.Name, r.Type)}
		}
	}
	return nil
}

// refusals sends what a scoped token may not do.
func (l *load) refusals(ctx context.Context, z *zone) error {
	// An ID that belongs to no zone if there is only one: also refused.
	other := l.zone[0].id + l.zone[len(l.zone)-1].id - z.id
	if other == z.id {
		other++
	}
	for _, r := range []request{
		{step: "refused: other type", method: http.MethodPut, path: fmt.Sprintf("/dnszone/%d/records", z.id), key: z.token,
			body: record{Type: typeA, Name: "www", Value: "192.0.2.1", TTL: 300}, status: http.StatusForbidden},
		{step: "refused: other zone", method: http.MethodGet, path: fmt.Sprintf("/dnszone/%d", other), key: z.token, status: http.StatusForbidden},
		{step: "refused: unknown key", method: http.MethodGet, path: "/dnszone", key: "unknown", status: http.StatusUnauthorized},
	} {
		if err := l.step(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

// adminSteps lists all zones, lets a client leave before its answer, and
// creates, uses and deletes a token.
func (l *load) adminSteps(ctx context.Context, z *zone) error {
	var all zoneList
	if err := l.step(ctx, request{step: "admin: list zones", method: http.MethodGet, path: "/dnszone?search=" + l.prefix, key: l.admin,
		status: http.StatusOK, answer: &all, check: func() error { return l.allZones(all) }}); err != nil {
		return err
	}
	if err := l.leave(ctx, z); err != nil {
		return err
	}

	var made struct {
		ID    int64  `json:"id"`
		Token string `json:"token"`
	}
	if err := l.step(ctx, request{step: "admin: create token", method: http.MethodPost, path: "/admin/api/tokens", key: l.admin,
		body: scopedToken(z), status: http.StatusCreated, answer: &made}); err != nil {
		return err
	}
	zonePath := fmt.Sprintf("/dnszone/%d", z.id)
	var details zoneAnswer
	for _, r := range []request{
		{step: "new token", method: http.MethodGet, path: zonePath, key: made.Token, status: http.StatusOK,
			answer: &details, check: func() error { return l.onlyVisible(details.Records) }},
		{step: "admin: delete token", method: http.MethodDelete, path: fmt.Sprintf("/admin/api/tokens/%d", made.ID), key: l.admin, status: http.StatusNoContent},
		{step: "refused: deleted token", method: http.MethodGet, path: zonePath, key: made.Token, status: http.StatusUnauthorized},
	} {
		if err := l.step(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

// leave sends a request and closes the connection after a millisecond. An
// answer that comes sooner is fine too.
func (l *load) leave(ctx context.Context, z *zone) error {
	if err := l.wait(ctx); err != nil {
		return err
	}
	short, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Millisecond)
	defer cancel()
	start := time.Now()
	var zones zoneList
	err := l.send(short, l.proxy, request{method: http.MethodGet, path: "/dnszone", key: z.token, status: http.StatusOK,
		answer: &zones, check: func() error { return l.onlyZone(zones, z) }})
	if errors.Is(err, context.DeadlineExceeded) {
		err = nil
	}
	l.stats.add("client leaves early", time.Since(start), err)
	return err
}
