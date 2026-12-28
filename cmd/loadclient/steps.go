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
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"time"
)

// zone is a zone in mockbunny, with a token that may only use the TXT records
// for ACME challenges in it.
type zone struct {
	id     int64
	domain string
	token  string
	hidden int64 // ID of a record that the token may not see, 0 if there is none

	challenge int64 // ID of a record that the token may see, from the start
	tokenID   int64
	other     *zone // another zone, which the tokens may not use

	seeds      []record // one or more of every type
	typesToken string   // a second token, with other limits
	limits     limits
}

// seedValue is the value of all records that are there from the start.
const seedValue = "192.0.2.1"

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
	body         any          // sent as JSON, except a text
	status       int          // expected
	answer       any          // decoded from the body, if not nil
	check        check        // of the decoded answer, if not nil
	slow         bool         // can take seconds, see step and stats.add
	client       *http.Client // nil is the client of all other requests
}

// text is a body or an answer that is not JSON.
type text string

type check func() error

// send sends a request to base and checks the answer.
func (l *load) send(ctx context.Context, base string, r request) error {
	var body io.Reader = http.NoBody
	if plain, ok := r.body.(text); ok {
		body = strings.NewReader(string(plain))
	} else if r.body != nil {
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
	if r.key != "" {
		req.Header.Set("AccessKey", r.key)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := cmp.Or(r.client, l.client).Do(req)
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
	if plain, ok := r.answer.(*text); ok {
		*plain = text(answer)
	} else if r.answer != nil {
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
	l.run = strings.ToLower(rand.Text()[:8])
	l.zone = make([]zone, l.zones)
	for i := range l.zone { // one by one: see allZones
		z := &l.zone[i]
		z.domain = fmt.Sprintf("%s%d.example", l.prefix(), i)
		z.token = l.key // for -direct
		z.other = &l.zone[(i+1)%len(l.zone)]
		z.limits = profiles[i%len(profiles)]
		if err := l.makeZone(ctx, z); err != nil {
			return err
		}
	}
	if l.direct {
		return nil
	}
	if err := l.eachZone(ctx, l.fillZone); err != nil {
		return err
	}

	l.limited.domain, l.failing.domain = "limited-"+l.run+".example", "failing-"+l.run+".example"
	for z, status := range map[*zone]int{&l.limited: http.StatusTooManyRequests, &l.failing: http.StatusServiceUnavailable} {
		if err := l.makeZone(ctx, z); err != nil {
			return err
		}
		if err := l.send(ctx, l.mock, request{method: http.MethodPost, path: fmt.Sprintf("/admin/zones/%d/failure", z.id),
			body: map[string]int{"status": status}, status: http.StatusNoContent}); err != nil {
			return fmt.Errorf("making a zone of mockbunny fail: %w", err)
		}
	}

	var err error
	if _, l.admin, err = l.createToken(ctx, l.key, map[string]any{"name": "load-admin", "is_admin": true}); err != nil {
		return fmt.Errorf("creating the admin token (does the proxy have a new database?): %w", err)
	}
	return l.eachZone(ctx, l.makeTokens)
}

// eachZone calls do for all zones, for several at the same time: on another
// machine, each request can take 0.1 seconds. It returns the first error.
func (l *load) eachZone(ctx context.Context, do func(context.Context, *zone) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	next := make(chan *zone)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for z := range next {
				if err := do(ctx, z); err != nil {
					cancel(err) // only the first one counts
				}
			}
		})
	}
	for i := range l.zone {
		select {
		case next <- &l.zone[i]:
		case <-ctx.Done():
		}
	}
	close(next)
	wg.Wait()
	return context.Cause(ctx)
}

// fillZone makes the records that are there from the start.
func (l *load) fillZone(ctx context.Context, z *zone) error {
	challenge := record{Type: typeTXT, Name: "_acme-challenge.start", Value: seedValue, TTL: 300}
	if err := l.makeRecord(ctx, z, &challenge); err != nil {
		return err
	}
	z.challenge = challenge.ID
	z.seeds = seeds()
	for n := range z.seeds {
		if err := l.makeRecord(ctx, z, &z.seeds[n]); err != nil {
			return err
		}
	}
	for n := range l.records {
		made := record{Type: typeA, Name: fmt.Sprintf("host%d", n), Value: seedValue, TTL: 300}
		if err := l.makeRecord(ctx, z, &made); err != nil {
			return err
		}
		z.hidden = made.ID
	}
	return nil
}

// makeTokens checks that the proxy has the zone, and makes its scoped tokens.
func (l *load) makeTokens(ctx context.Context, z *zone) error {
	var found struct{ Domain string }
	err := l.send(ctx, l.proxy, request{method: http.MethodGet, path: fmt.Sprintf("/dnszone/%d", z.id), key: l.admin, status: http.StatusOK, answer: &found})
	if err == nil && found.Domain != z.domain {
		err = &wrongAnswer{"another zone", fmt.Sprintf("%d is %q", z.id, found.Domain)}
	}
	if err != nil {
		return fmt.Errorf("the proxy does not use this mockbunny: %w", err)
	}
	if z.tokenID, z.token, err = l.createToken(ctx, l.admin, scopedToken(z)); err != nil {
		return fmt.Errorf("creating a scoped token: %w", err)
	}
	if _, z.typesToken, err = l.createToken(ctx, l.admin, z.limits.token(z)); err != nil {
		return fmt.Errorf("creating a scoped token: %w", err)
	}
	return nil
}

// prefix is that of the domains in load.zone, and of no others.
func (l *load) prefix() string { return "load-" + l.run + "-" }

// makeZone makes the zone in mockbunny and sets its ID.
func (l *load) makeZone(ctx context.Context, z *zone) error {
	var made struct {
		ID int64 `json:"Id"`
	}
	if err := l.send(ctx, l.mock, request{method: http.MethodPost, path: "/admin/zones",
		body: map[string]string{"domain": z.domain}, status: http.StatusCreated, answer: &made}); err != nil {
		return fmt.Errorf("making a zone in mockbunny: %w", err)
	}
	z.id = made.ID
	return nil
}

// makeRecord makes the record in mockbunny and sets its ID.
func (l *load) makeRecord(ctx context.Context, z *zone, r *record) error {
	if err := l.send(ctx, l.mock, request{method: http.MethodPost, path: fmt.Sprintf("/admin/zones/%d/records", z.id),
		body: *r, status: http.StatusCreated, answer: r}); err != nil {
		return fmt.Errorf("making a record in mockbunny: %w", err)
	}
	return nil
}

func (l *load) createToken(ctx context.Context, key string, body any) (int64, string, error) {
	var made tokenAnswer
	err := l.send(ctx, l.proxy, request{method: http.MethodPost, path: "/admin/api/tokens", key: key, body: body,
		status: http.StatusCreated, answer: &made})
	return made.ID, made.Token, err
}

// othersEvery is how many cycles have one with otherSteps.
const othersEvery = 20

// cycle does what an ACME client does, and a few things that must be refused.
// Each of these parts ends at its first wrong answer, but does not stop the
// others. The records and tokens that it leaves behind harm no other cycle.
func (l *load) cycle(ctx context.Context, worker, n int) {
	z := &l.zone[worker%len(l.zone)]
	err := l.challenge(ctx, z, worker, n)
	if !l.direct {
		err = cmp.Or(err, l.refusals(ctx, z), l.typeSteps(ctx, z, worker, n), l.routeSteps(ctx, z, worker, n))
		if (n+worker)%othersEvery == 0 { // not all workers at the same time
			err = cmp.Or(err, l.otherSteps(ctx, z, worker, n))
		}
	}
	if err != nil && !errors.Is(err, errStopped) && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond) // do not spin if nothing answers
	}
}

// step sends one request of a cycle and counts it. A request that has started
// is finished, also after the end of the run; only a slow one is not.
func (l *load) step(ctx context.Context, r request) error {
	if err := l.wait(ctx); err != nil {
		return err
	}
	base := l.proxy
	if l.direct {
		base = l.mock
	}
	start := time.Now()
	sendCtx := context.WithoutCancel(ctx)
	if r.slow {
		sendCtx = ctx
	}
	err := l.send(sendCtx, base, r)
	if r.slow && ctx.Err() != nil {
		return errStopped
	}
	l.stats.add(r.step, time.Since(start), err, r.slow)
	return err
}

// steps sends requests one after the other, until the first wrong answer.
func (l *load) steps(ctx context.Context, requests ...request) error {
	for _, r := range requests {
		if err := l.step(ctx, r); err != nil {
			return err
		}
	}
	return nil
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
			return cmp.Or(l.visible(z, list.Items), has(list.Items, made.ID, added.Value))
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
			return cmp.Or(l.visible(z, details.Records), has(details.Records, made.ID, changed.Value))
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
			return l.visible(z, left.Items)
		}})
}

type zoneAnswer struct {
	ID       int64 `json:"Id"`
	Domain   string
	SoaEmail string
	Records  []record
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
	return l.visible(z, zones.Items[0].Records)
}

const zonesPerPage = 32

// allZones checks that an admin sees every zone of this run on this page, with
// the records that were there from the start.
func (l *load) allZones(zones zoneList, page int) error {
	if expected := min(l.zones-(page-1)*zonesPerPage, zonesPerPage); len(zones.Items) != expected {
		return &wrongAnswer{"wrong number of zones", fmt.Sprintf("%d instead of %d", len(zones.Items), expected)}
	}
	for i, z := range zones.Items {
		// The setup makes the zones one by one, and the list is in the order of their IDs.
		if expected := l.zone[(page-1)*zonesPerPage+i].id; z.ID != expected {
			return &wrongAnswer{"another zone on the page", fmt.Sprintf("%d instead of %d", z.ID, expected)}
		}
		found := 0
		for _, r := range z.Records {
			if isSeed(r) || strings.HasPrefix(r.Name, "host") && r.Value == seedValue {
				found++
			}
		}
		if expected := l.records + 2*len(recordTypes); found != expected {
			return &wrongAnswer{"wrong number of records", fmt.Sprintf("%d instead of %d in %s", found, expected, z.Domain)}
		}
	}
	return nil
}

// visible checks that the first token of the zone sees its own records, with the
// one that is there from the start, and nothing else.
func (l *load) visible(z *zone, records []record) error {
	if l.direct {
		return nil
	}
	return cmp.Or(onlyVisible(records), has(records, z.challenge, seedValue))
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

// onlyVisible checks that a token for ACME challenges sees nothing else.
func onlyVisible(records []record) error {
	for _, r := range records {
		if r.Type != typeTXT || !strings.HasPrefix(r.Name, "_acme-challenge") {
			return &wrongAnswer{"LEAK: the token sees another record", fmt.Sprintf("%q of type %d", r.Name, r.Type)}
		}
	}
	return nil
}

// refusals sends what a scoped token may not do.
func (l *load) refusals(ctx context.Context, z *zone) error {
	return l.steps(ctx,
		request{step: "refused: other type", method: http.MethodPut, path: fmt.Sprintf("/dnszone/%d/records", z.id), key: z.token,
			body: record{Type: typeA, Name: "www", Value: "192.0.2.1", TTL: 300}, status: http.StatusForbidden},
		request{step: "refused: other zone", method: http.MethodGet, path: zonePath(z.other), key: z.token, status: http.StatusForbidden},
		request{step: "refused: unknown key", method: http.MethodGet, path: "/dnszone", key: "unknown", status: http.StatusUnauthorized})
}

// leave sends a request and closes the connection a millisecond after it was
// ready. An answer that comes sooner is fine too. It has a client of its own:
// with HTTP/1.1, Go can reuse a connection just before the request that had it
// gets its answer, if that has no body. If this one then closes it, the other
// fails without a fault of the proxy.
func (l *load) leave(ctx context.Context, z *zone) error {
	if err := l.wait(ctx); err != nil {
		return err
	}
	short, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	short = httptrace.WithClientTrace(short, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {
		time.AfterFunc(time.Millisecond, cancel)
	}})
	start := time.Now()
	var zones zoneList
	err := l.send(short, l.proxy, request{client: l.leaving, method: http.MethodGet, path: "/dnszone", key: z.token, status: http.StatusOK,
		answer: &zones, check: func() error { return l.onlyZone(zones, z) }})
	if errors.Is(err, context.Canceled) {
		err = nil
	}
	l.stats.add("client leaves early", time.Since(start), err, false)
	return err
}
