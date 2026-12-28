package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"time"
)

// zoneActions are the actions of the scoped tokens.
var zoneActions = []string{"list_zones", "get_zone", "list_records", "add_record", "update_record", "delete_record"}

// scopedToken is the body that creates a token with acmePermission.
func scopedToken(z *zone) map[string]any {
	p := acmePermission(z, zoneActions)
	return map[string]any{
		"name": "load-" + z.domain, "is_admin": false, "zones": []int64{p.ZoneID},
		"actions": p.Actions, "record_types": p.Types, "record_names": p.Names,
	}
}

// permission is one in an answer, and the body that adds one.
type permission struct {
	ID      int64    `json:"id,omitempty"`
	ZoneID  int64    `json:"zone_id"`
	Actions []string `json:"allowed_actions"`
	Types   []string `json:"record_types"`
	Names   []string `json:"record_names,omitzero"`
}

// acmePermission allows these actions in a zone for the TXT records of ACME
// challenges.
func acmePermission(z *zone, actions []string) permission {
	return permission{ZoneID: z.id, Actions: actions, Types: []string{"TXT"}, Names: []string{"_acme-challenge", "_acme-challenge.*"}}
}

type tokenAnswer struct {
	ID          int64        `json:"id"`
	Token       string       `json:"token"`
	Permissions []permission `json:"permissions"`
}

func zonePath(z *zone) string { return fmt.Sprintf("/dnszone/%d", z.id) }

func tokenPath(id int64) string { return fmt.Sprintf("/admin/api/tokens/%d", id) }

// otherSteps are the steps that are rare in real use too: health checks, a
// client that leaves, mistakes, and what an admin does. Each part ends at its
// first wrong answer, but does not stop the others.
func (l *load) otherSteps(ctx context.Context, z *zone, worker, n int) error {
	return errors.Join(
		l.steps(ctx,
			request{step: "health and ready", method: http.MethodGet, path: "/health", status: http.StatusOK},
			request{step: "health and ready", method: http.MethodGet, path: "/ready", status: http.StatusOK},
			request{step: "health and ready", method: http.MethodGet, path: "/admin/health", status: http.StatusOK},
			request{step: "health and ready", method: http.MethodGet, path: "/admin/ready", status: http.StatusOK}),
		l.leave(ctx, z),
		l.mistakes(ctx, z),
		l.tokenSteps(ctx, z),
		l.adminTokenSteps(ctx),
		l.zoneSteps(ctx, fmt.Sprintf("temp-%s-%d-%d.example", l.run, worker, n)))
}

// mistakes sends requests with a mistake in them, and more that a scoped token
// may not do.
func (l *load) mistakes(ctx context.Context, z *zone) error {
	const nothing = 1 << 50 // no zone or record has this ID
	records := zonePath(z) + "/records"
	requests := []request{
		{step: "refused: no key", method: http.MethodGet, path: "/dnszone", status: http.StatusUnauthorized},
		{step: "refused: broken JSON", method: http.MethodPut, path: records, key: z.token, body: text(`{"Type":3,`), status: http.StatusBadRequest},
		{step: "refused: no value", method: http.MethodPut, path: records, key: z.token,
			body: record{Type: typeTXT, Name: "_acme-challenge"}, status: http.StatusBadRequest},
		{step: "refused: unknown field", method: http.MethodPost, path: "/admin/api/tokens", key: l.admin,
			body: map[string]any{"name": "load-typo", "is_admn": true}, status: http.StatusBadRequest},
		{step: "refused: unknown log level", method: http.MethodPost, path: "/admin/api/loglevel", key: l.admin,
			body: map[string]string{"level": "loud"}, status: http.StatusBadRequest},
		{step: "refused: ID not a number", method: http.MethodGet, path: "/dnszone/abc", key: l.admin, status: http.StatusBadRequest},
		{step: "not found: zone", method: http.MethodGet, path: fmt.Sprintf("/dnszone/%d", nothing), key: l.admin, status: http.StatusNotFound},
		{step: "not found: record", method: http.MethodDelete, path: fmt.Sprintf("%s/%d", records, nothing), key: z.token, status: http.StatusNotFound},
	}
	if z.hidden != 0 {
		// "admin: list zones" checks that it is still there.
		requests = append(requests, request{step: "not found: hidden record", method: http.MethodDelete,
			path: fmt.Sprintf("%s/%d", records, z.hidden), key: z.token, status: http.StatusNotFound})
	}
	return l.steps(ctx, requests...)
}

// tokenSteps creates a token, gives it more and fewer rights, and deletes it.
// Each change must work for the next request of the token.
func (l *load) tokenSteps(ctx context.Context, z *zone) error {
	var made, details tokenAnswer
	var whoami struct {
		tokenAnswer
		ID int64 `json:"token_id"`
	}
	var all []tokenAnswer
	if err := l.step(ctx, request{step: "admin: create token", method: http.MethodPost, path: "/admin/api/tokens", key: l.admin,
		body: scopedToken(z), status: http.StatusCreated, answer: &made}); err != nil {
		return err
	}
	readOwn := func(step string) request {
		var answer zoneAnswer
		return request{step: step, method: http.MethodGet, path: zonePath(z), key: made.Token, status: http.StatusOK,
			answer: &answer, check: func() error { return l.visible(z, answer.Records) }}
	}
	readOther := func(step string, status int) request {
		return request{step: step, method: http.MethodGet, path: zonePath(z.other), key: made.Token, status: status}
	}
	permissions := tokenPath(made.ID) + "/permissions"

	var added, reduced permission
	own, extra, readOnly := acmePermission(z, zoneActions), acmePermission(z.other, zoneActions), acmePermission(z, []string{"get_zone"})
	tokenDetails := func(expected ...permission) request {
		return request{step: "admin: token details", method: http.MethodGet, path: tokenPath(made.ID), key: l.admin, status: http.StatusOK,
			answer: &details, check: func() error { return sameToken(details, made.ID, expected...) }}
	}
	var other zoneAnswer
	allowed := readOther("new permission", http.StatusOK)
	allowed.answer, allowed.check = &other, func() error { return l.visible(z.other, other.Records) }
	if err := l.steps(ctx,
		readOwn("new token"),
		request{step: "whoami", method: http.MethodGet, path: "/admin/api/whoami", key: made.Token, status: http.StatusOK,
			answer: &whoami, check: func() error {
				return sameToken(tokenAnswer{ID: whoami.ID, Permissions: whoami.Permissions}, made.ID, own)
			}},
		tokenDetails(own),
		request{step: "admin: list tokens", method: http.MethodGet, path: "/admin/api/tokens", key: l.admin, status: http.StatusOK,
			answer: &all, check: func() error {
				if !slices.ContainsFunc(all, func(t tokenAnswer) bool { return t.ID == made.ID }) {
					return &wrongAnswer{"token is missing", fmt.Sprint(made.ID)}
				}
				return nil
			}},

		readOther("refused: no permission yet", http.StatusForbidden),
		request{step: "admin: add permission", method: http.MethodPost, path: permissions, key: l.admin,
			body: extra, status: http.StatusCreated, answer: &added, check: func() error { return samePermission(added, extra) }},
		allowed,
		tokenDetails(own, extra),
		request{step: "refused: second permission", method: http.MethodPost, path: permissions, key: l.admin,
			body: extra, status: http.StatusConflict}); err != nil {
		return err
	}
	return l.steps(ctx,
		request{step: "admin: delete permission", method: http.MethodDelete, path: fmt.Sprintf("%s/%d", permissions, added.ID),
			key: l.admin, status: http.StatusNoContent},
		readOther("refused: deleted permission", http.StatusForbidden),

		// Replace the permission for its own zone by one for reading only
		request{step: "admin: delete permission", method: http.MethodDelete, path: fmt.Sprintf("%s/%d", permissions, details.Permissions[0].ID),
			key: l.admin, status: http.StatusNoContent},
		request{step: "admin: add permission", method: http.MethodPost, path: permissions, key: l.admin,
			body: readOnly, status: http.StatusCreated, answer: &reduced, check: func() error { return samePermission(reduced, readOnly) }},
		readOwn("reduced token"),
		request{step: "refused: reduced token", method: http.MethodPut, path: zonePath(z) + "/records", key: made.Token,
			body: record{Type: typeTXT, Name: "_acme-challenge", Value: "reduced", TTL: 120}, status: http.StatusForbidden},

		request{step: "admin: delete token", method: http.MethodDelete, path: tokenPath(made.ID), key: l.admin, status: http.StatusNoContent},
		request{step: "refused: deleted token", method: http.MethodGet, path: zonePath(z), key: made.Token, status: http.StatusUnauthorized},
		request{step: "not found: token", method: http.MethodDelete, path: tokenPath(made.ID), key: l.admin, status: http.StatusNotFound})
}

// sameToken checks that the answer is about the token with this ID, and that it
// has these permissions, in the order in which it got them.
func sameToken(t tokenAnswer, id int64, expected ...permission) error {
	if t.ID != id || len(t.Permissions) != len(expected) {
		return &wrongAnswer{"another token, or other permissions", fmt.Sprintf("%+v instead of token %d with %+v", t, id, expected)}
	}
	for i, p := range t.Permissions {
		if err := samePermission(p, expected[i]); err != nil {
			return err
		}
	}
	return nil
}

func samePermission(got, expected permission) error {
	return want(got.ID != 0 && got.ZoneID == expected.ZoneID && slices.Equal(got.Actions, expected.Actions) &&
		slices.Equal(got.Types, expected.Types) && slices.Equal(got.Names, expected.Names),
		"another permission", fmt.Sprintf("%+v instead of %+v", got, expected))
}

// adminTokenSteps lists zones, does the same with a second admin token, and
// deletes that token. It lists one page of the zones, as a list of 1000 zones
// with their records has 25 MB. The clients take different pages.
func (l *load) adminTokenSteps(ctx context.Context) error {
	var made tokenAnswer
	page := rand.IntN((l.zones+zonesPerPage-1)/zonesPerPage) + 1 //nolint:gosec // only spreads the load
	list := func(key string) request {
		var all zoneList
		return request{step: "admin: list zones", method: http.MethodGet, key: key,
			path:   fmt.Sprintf("/dnszone?search=%s&page=%d&perPage=%d", l.prefix(), page, zonesPerPage),
			status: http.StatusOK, answer: &all, check: func() error { return l.allZones(all, page) }}
	}
	if err := l.steps(ctx, list(l.admin),
		request{step: "admin: create admin token", method: http.MethodPost, path: "/admin/api/tokens", key: l.admin,
			body: map[string]any{"name": "load-second-admin", "is_admin": true}, status: http.StatusCreated, answer: &made}); err != nil {
		return err
	}
	return l.steps(ctx, list(made.Token),
		request{step: "admin: delete token", method: http.MethodDelete, path: tokenPath(made.ID), key: l.admin, status: http.StatusNoContent},
		request{step: "refused: deleted admin token", method: http.MethodGet, path: "/admin/api/tokens", key: made.Token, status: http.StatusUnauthorized})
}

// zoneSteps creates a zone, does everything with it that only an admin can do,
// and deletes it.
func (l *load) zoneSteps(ctx context.Context, domain string) error {
	var available struct{ Available bool }
	z := &zone{}
	var made, changed, left zoneAnswer
	if err := l.steps(ctx,
		request{step: "admin: check availability", method: http.MethodPost, path: "/dnszone/checkavailability", key: l.admin,
			body: map[string]string{"Name": domain}, status: http.StatusOK, answer: &available, check: func() error {
				return want(available.Available, "a free domain is not available", domain)
			}},
		request{step: "admin: create zone", method: http.MethodPost, path: "/dnszone", key: l.admin,
			body: map[string]string{"Domain": domain}, status: http.StatusCreated, answer: &made, check: func() error {
				return want(made.ID != 0 && made.Domain == domain, "another zone", made.Domain)
			}}); err != nil {
		return err
	}
	z.id = made.ID
	path := zonePath(z)

	var added record
	if err := l.steps(ctx,
		request{step: "refused: zone exists", method: http.MethodPost, path: "/dnszone", key: l.admin,
			body: map[string]string{"Domain": domain}, status: http.StatusBadRequest},
		request{step: "admin: update zone", method: http.MethodPost, path: path, key: l.admin,
			body: map[string]string{"SoaEmail": "load@example.com"}, status: http.StatusOK, answer: &changed, check: func() error {
				return want(changed.SoaEmail == "load@example.com", "the zone has not changed", changed.SoaEmail)
			}},
		request{step: "admin: add record", method: http.MethodPut, path: path + "/records", key: l.admin,
			body: record{Type: typeA, Name: "www", Value: "192.0.2.1", TTL: 300}, status: http.StatusCreated, answer: &added}); err != nil {
		return err
	}
	recordPath := fmt.Sprintf("%s/records/%d", path, added.ID)

	var imported struct{ RecordsSuccessful int }
	var signed, unsigned struct{ Enabled *bool }
	var statistics struct{ TotalQueriesServed *int64 }
	var scan, result struct {
		JobID string `json:"JobId"`
	}
	var export text
	return l.steps(ctx,
		request{step: "admin: update record", method: http.MethodPost, path: recordPath, key: l.admin,
			body: record{Type: typeA, Name: "www", Value: "192.0.2.2", TTL: 300}, status: http.StatusNoContent},
		request{step: "admin: import", method: http.MethodPost, path: path + "/import", key: l.admin,
			body: text("mail 300 IN A 192.0.2.3\n"), status: http.StatusOK, answer: &imported, check: func() error {
				return want(imported.RecordsSuccessful == 1, "the record was not imported", domain)
			}},
		request{step: "admin: export", method: http.MethodGet, path: path + "/export", key: l.admin, status: http.StatusOK,
			answer: &export, check: func() error {
				return want(strings.Contains(string(export), "192.0.2.2") && strings.Contains(string(export), "192.0.2.3"),
					"a record is missing in the export", string(export))
			}},
		request{step: "admin: DNSSEC", method: http.MethodPost, path: path + "/dnssec", key: l.admin, status: http.StatusOK,
			answer: &signed, check: func() error { return want(signed.Enabled != nil && *signed.Enabled, "DNSSEC is not enabled", domain) }},
		request{step: "admin: DNSSEC", method: http.MethodDelete, path: path + "/dnssec", key: l.admin, status: http.StatusOK,
			answer: &unsigned, check: func() error {
				return want(unsigned.Enabled != nil && !*unsigned.Enabled, "DNSSEC is not disabled", domain)
			}},
		request{step: "admin: statistics", method: http.MethodGet, path: path + "/statistics", key: l.admin, status: http.StatusOK,
			answer: &statistics, check: func() error { return want(statistics.TotalQueriesServed != nil, "no statistics", domain) }},
		request{step: "admin: scan", method: http.MethodPost, path: "/dnszone/records/scan", key: l.admin,
			body: map[string]int64{"ZoneId": z.id}, status: http.StatusOK, answer: &scan},
		request{step: "admin: scan result", method: http.MethodGet, path: path + "/records/scan", key: l.admin, status: http.StatusOK,
			answer: &result, check: func() error {
				return want(scan.JobID != "" && result.JobID == scan.JobID, "another scan", fmt.Sprintf("%q instead of %q", result.JobID, scan.JobID))
			}},
		// bunny.net refuses it while the domain is not delegated to it
		request{step: "refused: certificate", method: http.MethodPost, path: path + "/certificate/issue", key: l.admin,
			body: map[string]string{"Domain": "*." + domain}, status: http.StatusBadRequest},
		request{step: "admin: delete record", method: http.MethodDelete, path: recordPath, key: l.admin, status: http.StatusNoContent},
		request{step: "admin: get zone", method: http.MethodGet, path: path, key: l.admin, status: http.StatusOK,
			answer: &left, check: func() error {
				return want(len(left.Records) == 1 && left.Records[0].Value == "192.0.2.3", "wrong records", fmt.Sprint(left.Records))
			}},
		request{step: "admin: delete zone", method: http.MethodDelete, path: path, key: l.admin, status: http.StatusNoContent},
		request{step: "not found: deleted zone", method: http.MethodGet, path: path, key: l.admin, status: http.StatusNotFound})
}

// want returns a wrong answer unless ok.
func want(ok bool, kind, details string) error {
	if ok {
		return nil
	}
	return &wrongAnswer{kind, details}
}

// repeat repeats steps until the end of the run.
func repeat(ctx context.Context, steps func(context.Context) error) {
	for ctx.Err() == nil {
		if err := steps(ctx); err != nil {
			pause(ctx, time.Second) // do not spin if nothing answers
		}
	}
}

// failingReads reads a zone for which bunny.net answers 503. The proxy tries
// again after 1, 2 and 4 seconds.
func (l *load) failingReads(ctx context.Context) error {
	return l.steps(ctx, request{step: "bunny.net 503: read", method: http.MethodGet, path: zonePath(&l.failing), key: l.admin,
		status: http.StatusBadGateway, slow: true})
}

// troubles has other errors of bunny.net, a request that is too large, and a
// token that expires, which takes seconds.
func (l *load) troubles(ctx context.Context) error {
	return errors.Join(l.quickTroubles(ctx), l.expiry(ctx))
}

func (l *load) quickTroubles(ctx context.Context) error {
	return l.steps(ctx,
		request{step: "bunny.net 429", method: http.MethodGet, path: zonePath(&l.limited), key: l.admin,
			status: http.StatusTooManyRequests, slow: true},
		request{step: "bunny.net 503: change", method: http.MethodPut, path: zonePath(&l.failing) + "/records", key: l.admin,
			body: record{Type: typeA, Name: "www", Value: "192.0.2.1", TTL: 300}, status: http.StatusBadGateway, slow: true},
		request{step: "refused: too large", method: http.MethodPut, path: zonePath(&l.zone[0]) + "/records", key: l.zone[0].token,
			body: text(strings.Repeat(" ", 64<<10+1)), status: http.StatusRequestEntityTooLarge, slow: true})
}

// expiry creates a token that expires after a few seconds, or later with many
// workers: then an answer takes seconds, and the token must still be valid
// when the proxy gets to it.
func (l *load) expiry(ctx context.Context) error {
	z := &l.zone[0]
	wait := 4*time.Second + time.Duration(l.workers)*2*time.Millisecond
	if len(l.ramp) > 0 {
		wait = l.client.Timeout + 5*time.Second // under too much load, an answer can take this long
	}
	expires := time.Now().Add(wait)
	body := scopedToken(z)
	body["expires_at"] = expires.UTC().Format(time.RFC3339Nano)
	var made tokenAnswer
	if err := l.step(ctx, request{step: "admin: create token", method: http.MethodPost, path: "/admin/api/tokens", key: l.admin,
		body: body, status: http.StatusCreated, answer: &made, slow: true}); err != nil {
		return err
	}
	const before = "token before it expires"
	if err := l.wait(ctx); err != nil {
		return err
	}
	start := time.Now()
	err := l.send(ctx, l.proxy, request{method: http.MethodGet, path: zonePath(z), key: made.Token, status: http.StatusOK})
	switch {
	case ctx.Err() != nil:
		return errStopped
	case err == nil || time.Now().Before(expires): // else the computer was too slow, and the token had expired
		l.stats.add(before, time.Since(start), err, true)
	}
	pause(ctx, time.Until(expires)+100*time.Millisecond)
	return l.steps(ctx,
		request{step: "refused: expired token", method: http.MethodGet, path: zonePath(z), key: made.Token, status: http.StatusUnauthorized, slow: true},
		request{step: "admin: delete token", method: http.MethodDelete, path: tokenPath(made.ID), key: l.admin, status: http.StatusNoContent, slow: true})
}

// pause waits, but not longer than the run.
func pause(ctx context.Context, d time.Duration) {
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}
