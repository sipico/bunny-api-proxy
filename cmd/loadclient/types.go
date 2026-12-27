package main

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// recordTypes are the names that permissions have for the types of bunny.net.
var recordTypes = []string{"A", "AAAA", "CNAME", "TXT", "MX", "Redirect", "Flatten", "PullZone", "SRV", "CAA", "PTR",
	"Script", "NS", "SVCB", "HTTPS", "TLSA"}

// notAdded are types that a scoped token cannot add in a simple way: bunny.net
// refuses new Flatten records, and the other two need fields for admins only.
var notAdded = []string{"Flatten", "PullZone", "Script"}

// limits are what a token may use in a zone: these record types, and with dev
// only names that start with "dev.".
type limits struct {
	types []string
	dev   bool
}

// profiles are the limits of the second token of each zone, in turn. The first
// token is that of an ACME client, see scopedToken.
var profiles = []limits{
	{types: []string{"A", "AAAA"}},
	{types: []string{"CNAME", "MX", "TXT"}},
	{types: []string{"SRV", "CAA", "NS", "Script"}, dev: true},
	{types: []string{"Redirect", "PTR", "SVCB", "HTTPS", "TLSA", "PullZone"}},
	{types: recordTypes, dev: true},
	{types: recordTypes},
}

func (p limits) allow(r record) bool {
	return slices.Contains(p.types, recordTypes[r.Type]) && (!p.dev || strings.HasPrefix(r.Name, "dev."))
}

func (p limits) token(z *zone) map[string]any {
	body := scopedToken(z)
	body["name"] = "load-types-" + z.domain
	body["record_types"] = p.types
	delete(body, "record_names")
	if p.dev {
		body["record_names"] = []string{"dev.*"}
	}
	return body
}

// seeds are the records of every type that each zone has from the start: two of
// each, one of them with a name that starts with "dev.".
func seeds() []record {
	all := make([]record, 0, 2*len(recordTypes))
	for typ := range recordTypes {
		for _, prefix := range []string{"", "dev."} {
			all = append(all, record{Type: typ, Name: fmt.Sprintf("%sseed%d", prefix, typ), Value: seedValue, TTL: 300})
		}
	}
	return all
}

// isSeed is false for a seed that has been changed: nobody may do that.
func isSeed(r record) bool {
	return strings.HasPrefix(strings.TrimPrefix(r.Name, "dev."), "seed") && r.Value == seedValue
}

// typeSteps uses the second token of the zone: it adds, reads, changes and
// deletes a record of a type that the token may use, and tries the same with
// what it may not use. The types take turns.
func (l *load) typeSteps(ctx context.Context, z *zone, worker, n int) error {
	var mine, refused []record // to add
	var hidden []record        // seeds
	for _, seed := range z.seeds {
		if !z.limits.allow(seed) {
			hidden = append(hidden, seed)
		}
		if slices.Contains(notAdded, recordTypes[seed.Type]) {
			continue
		}
		r := record{Type: seed.Type, Name: fmt.Sprintf("w%d-%d", worker, n), Value: "192.0.2.2", TTL: 120}
		if strings.HasPrefix(seed.Name, "dev.") {
			r.Name = "dev." + r.Name
		}
		if z.limits.allow(r) {
			mine = append(mine, r)
		} else {
			refused = append(refused, r)
		}
	}
	records := zonePath(z) + "/records"
	turn := n + worker

	add := request{step: "types: add", method: http.MethodPut, path: records, key: z.typesToken, body: mine[turn%len(mine)], status: http.StatusCreated}
	if n%2 == 1 {
		add.step, add.method = "types: add with POST", http.MethodPost // the older way, also in the proxy
	}
	var made record
	add.answer, add.check = &made, func() error { return has([]record{made}, made.ID, "192.0.2.2") }
	if err := l.step(ctx, add); err != nil {
		return err
	}
	recordPath := func(id int64) string { return fmt.Sprintf("%s/%d", records, id) }

	var list recordList
	var details zoneAnswer
	steps := []request{
		{step: "types: list records", method: http.MethodGet, path: records, key: z.typesToken, status: http.StatusOK, answer: &list,
			check: func() error { return z.sees(list.Items, made.ID, "192.0.2.2") }},
		{step: "types: update", method: http.MethodPost, path: recordPath(made.ID), key: z.typesToken,
			body: map[string]any{"Type": made.Type, "Value": "192.0.2.3"}, status: http.StatusNoContent},
		{step: "types: get zone", method: http.MethodGet, path: zonePath(z), key: z.typesToken, status: http.StatusOK, answer: &details,
			check: func() error { return z.sees(details.Records, made.ID, "192.0.2.3") }},
	}
	if len(refused) > 0 {
		other := refused[turn%len(refused)]
		steps = append(steps,
			request{step: "refused: add other type or name", method: http.MethodPut, path: records, key: z.typesToken,
				body: other, status: http.StatusForbidden},
			request{step: "refused: change to other type or name", method: http.MethodPost, path: recordPath(made.ID), key: z.typesToken,
				body: other, status: http.StatusForbidden})
	}
	if len(hidden) > 0 {
		other := recordPath(hidden[turn%len(hidden)].ID)
		steps = append(steps,
			request{step: "not found: update other type or name", method: http.MethodPost, path: other, key: z.typesToken,
				body: map[string]string{"Value": "192.0.2.4"}, status: http.StatusNotFound},
			request{step: "not found: delete other type or name", method: http.MethodDelete, path: other, key: z.typesToken,
				status: http.StatusNotFound})
	}
	return l.steps(ctx, append(steps, request{step: "types: delete", method: http.MethodDelete, path: recordPath(made.ID), key: z.typesToken,
		status: http.StatusNoContent})...)
}

// sees checks that these are records that the second token of the zone may see,
// with all the seeds among them, and the record with this ID and value.
func (z *zone) sees(records []record, id int64, value string) error {
	seeded := 0
	for _, r := range records {
		if r.Type < 0 || r.Type >= len(recordTypes) || !z.limits.allow(r) {
			return &wrongAnswer{"LEAK: the token sees another record", fmt.Sprintf("%q of type %d", r.Name, r.Type)}
		}
		if isSeed(r) {
			seeded++
		}
	}
	expected := 0
	for _, seed := range z.seeds {
		if z.limits.allow(seed) {
			expected++
		}
	}
	if seeded != expected {
		return &wrongAnswer{"wrong number of records", fmt.Sprintf("%d instead of %d in %s", seeded, expected, z.domain)}
	}
	return has(records, id, value)
}

// routesPerCycle is how many of the requests of routeSteps a cycle sends.
const routesPerCycle = 4

// routeSteps sends requests to every route that is for admins only, also with
// the token's own ID, and with paths and methods that no route has. The permission check must refuse all of
// them, whatever the body.
func (l *load) routeSteps(ctx context.Context, z *zone, worker, n int) error {
	zone := zonePath(z)
	adminOnly := func(method, path string) request {
		return request{step: "refused: admin only", method: method, path: path, key: z.token, status: http.StatusForbidden}
	}
	noRoute := func(method, path string) request {
		return request{step: "refused: no such route", method: method, path: path, key: z.token, status: http.StatusBadRequest}
	}
	self := adminOnly(http.MethodPost, tokenPath(z.tokenID)+"/permissions")
	self.body = acmePermission(z.other, zoneActions)
	second := adminOnly(http.MethodPost, "/admin/api/tokens")
	second.body = map[string]any{"name": "load-refused", "is_admin": true}
	logLevel := adminOnly(http.MethodPost, "/admin/api/loglevel")
	logLevel.body = map[string]string{"level": "debug"}
	all := []request{
		self, second, logLevel,
		adminOnly(http.MethodGet, "/admin/api/tokens"),
		adminOnly(http.MethodGet, tokenPath(z.tokenID)),
		adminOnly(http.MethodDelete, tokenPath(z.tokenID)),
		adminOnly(http.MethodDelete, tokenPath(z.tokenID)+"/permissions/1"),
		adminOnly(http.MethodPost, "/dnszone"),
		adminOnly(http.MethodPost, "/dnszone/checkavailability"),
		adminOnly(http.MethodPost, "/dnszone/records/scan"),
		adminOnly(http.MethodPost, zone),
		adminOnly(http.MethodDelete, zone),
		adminOnly(http.MethodPost, zone+"/import"),
		adminOnly(http.MethodGet, zone+"/export"),
		adminOnly(http.MethodPost, zone+"/dnssec"),
		adminOnly(http.MethodDelete, zone+"/dnssec"),
		adminOnly(http.MethodPost, zone+"/certificate/issue"),
		adminOnly(http.MethodGet, zone+"/statistics"),
		adminOnly(http.MethodGet, zone+"/records/scan"),

		noRoute(http.MethodPatch, zone),
		noRoute(http.MethodPut, zone),
		noRoute(http.MethodDelete, "/dnszone"),
		noRoute(http.MethodDelete, zone+"/records"),
		noRoute(http.MethodGet, zone+"/records/1"),
		noRoute(http.MethodPost, zone+"/records/1/1"),
		noRoute(http.MethodGet, zone+"/nothing"),
		noRoute(http.MethodGet, zone+"x"),
		noRoute(http.MethodGet, "/dnszone//records"),
		noRoute(http.MethodGet, "/dnszones"),
		noRoute(http.MethodGet, "/dnszone/99999999999999999999"),
		noRoute(http.MethodDelete, zone+"/records/99999999999999999999"),
		{step: "refused: slash at the end", method: http.MethodGet, path: zone + "/", key: z.token, status: http.StatusNotFound},
	}
	first := n*routesPerCycle + worker
	for i := range routesPerCycle {
		if err := l.step(ctx, all[(first+i)%len(all)]); err != nil {
			return err
		}
	}
	return nil
}
