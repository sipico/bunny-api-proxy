package scopedkeys

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

// renewBefore is how long before the keys expire the check starts to fail.
const renewBefore = 30 * 24 * time.Hour

// missingZone is the ID of a zone that does not exist, for the one call that
// would delete a zone. Check makes sure of it first.
const missingZone = 2_000_000_000

// call is one request of the check. {A} and {B} stand for the zone IDs,
// {DOMAIN} for zone A's domain, {MISSING} for the ID of a zone that is not in
// the account.
//
// No call changes or deletes anything: where the endpoint would, the request
// is one that bunny.net can only refuse for its content (a record type that
// does not exist, a domain that is taken). Whether the *key* is refused shows
// all the same.
type call struct {
	method, path, body string
	// The status depends on what ran before (a scan that is still busy), so
	// only whether the key is refused is compared.
	statusVaries bool
}

func (c call) String() string { return c.method + " " + c.path }

func calls() []call {
	list := make([]call, 0, 33)
	list = append(list, []call{
		{method: "GET", path: "/dnszone"},
		{method: "POST", path: "/dnszone", body: `{"Domain":"{DOMAIN}"}`},
		{method: "POST", path: "/dnszone/checkavailability", body: `{"Name":"{DOMAIN}"}`},
		{method: "POST", path: "/dnszone/records/scan", body: `{"Domain":"{DOMAIN}"}`, statusVaries: true},
		{method: "DELETE", path: "/dnszone/{MISSING}"},
	}...)
	for _, zone := range []string{"{A}", "{B}"} {
		z := "/dnszone/" + zone
		list = append(list,
			call{method: "GET", path: z},
			call{method: "POST", path: z, body: `{}`},
			call{method: "GET", path: z + "/records"},
			call{method: "PUT", path: z + "/records", body: `{"Type":99,"Name":"x","Value":"x","Ttl":300}`},
			call{method: "POST", path: z + "/records/1", body: `{"Type":99,"Name":"x","Value":"x","Ttl":300}`},
			call{method: "DELETE", path: z + "/records/1"},
			call{method: "GET", path: z + "/export"},
			call{method: "POST", path: z + "/import", statusVaries: true},
			call{method: "POST", path: z + "/dnssec", statusVaries: true},
			call{method: "DELETE", path: z + "/dnssec", statusVaries: true},
			call{method: "POST", path: z + "/certificate/issue", body: `{"Domain":"not-in-this-zone.example"}`, statusVaries: true},
			call{method: "GET", path: z + "/statistics"},
			call{method: "POST", path: "/dnszone/records/scan", body: `{"ZoneId":` + zone + `}`, statusVaries: true},
			call{method: "GET", path: z + "/records/scan", statusVaries: true},
		)
	}
	return list
}

func (c call) fill(a, b Zone) call {
	r := strings.NewReplacer("{A}", fmt.Sprint(a.ID), "{B}", fmt.Sprint(b.ID),
		"{DOMAIN}", a.Domain, "{MISSING}", fmt.Sprint(missingZone))
	c.path, c.body = r.Replace(c.path), r.Replace(c.body)
	return c
}

// Report is the outcome of a check.
type Report struct {
	Keys, Requests int
	Deleted        int
	Refusals       []string // the different ways in which bunny.net refused a key
	Findings       []string
}

// Markdown renders the report for the job summary. It contains no keys.
func (r *Report) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Scoped bunny.net keys: real API compared with mockbunny\n\n%d keys, %d requests, **%d differences**. "+
		"%d keys of earlier runs deleted.\n\n", r.Keys, r.Requests, len(r.Findings), r.Deleted)
	b.WriteString("## How bunny.net refuses a key\n\n")
	for _, s := range r.Refusals {
		fmt.Fprintf(&b, "- `%s`\n", s)
	}
	b.WriteString("\n## Differences\n\n")
	if len(r.Findings) == 0 {
		b.WriteString("None.\n")
	}
	for _, s := range r.Findings {
		fmt.Fprintf(&b, "- %s\n", s)
	}
	return b.String()
}

type outcome struct {
	real answer
	err  error
	mock answer
}

// Check sends every call with every key to the real API and to a mockbunny
// with the same zones and keys, and reports the differences: whether the key
// is refused, how it is refused, and whether an accepted call gets the same
// status as with the account key.
func Check(ctx context.Context, c *Client, header Header, set *Set, now time.Time) (*Report, error) {
	r := &Report{Keys: len(set.Keys)}
	if left := header.Expires.Sub(now); left < renewBefore {
		r.Findings = append(r.Findings, fmt.Sprintf("the test keys expire on %s: run the workflow \"Create scoped test keys\" again",
			header.Expires.Format(time.DateOnly)))
	}
	for _, z := range []Zone{set.ZoneA, set.ZoneB} {
		found, err := c.zone(ctx, z.Domain)
		if err != nil {
			return nil, err
		}
		if found.ID != z.ID {
			return nil, fmt.Errorf("test zone %s has ID %d, the keys were made for ID %d: run the workflow \"Create scoped test keys\" again", z.Domain, found.ID, z.ID)
		}
	}
	missing, err := c.do(ctx, c.AccountKey, http.MethodGet, fmt.Sprintf("/dnszone/%d", missingZone), "", true)
	if err != nil {
		return nil, err
	}
	if missing.Status != http.StatusNotFound {
		return nil, fmt.Errorf("zone %d should not exist, but GET gives status %d", missingZone, missing.Status)
	}

	mock := mockbunny.New()
	defer mock.Close()
	mockA := Zone{ID: mock.AddZone(set.ZoneA.Domain), Domain: set.ZoneA.Domain}
	mockB := Zone{ID: mock.AddZone(set.ZoneB.Domain), Domain: set.ZoneB.Domain}
	mockClient := &Client{BaseURL: mock.URL()}

	all := calls()
	baseline := make([]answer, len(all))
	for i, cl := range all {
		cl = cl.fill(set.ZoneA, set.ZoneB)
		a, err := c.do(ctx, c.AccountKey, cl.method, cl.path, cl.body, true)
		if err != nil {
			return nil, fmt.Errorf("%s with the account key: %w", cl, err)
		}
		if a.refused() {
			return nil, fmt.Errorf("%s with the account key: status %d %s", cl, a.Status, excerpt(a.Body))
		}
		baseline[i] = a
		r.Requests++
	}

	// A few keys at a time; the calls of one key one after the other.
	outcomes := make([][]outcome, len(set.Keys))
	limit := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, k := range set.Keys {
		mockKey := mockbunny.ScopedKey{Key: "mock-" + k.Name, Permissions: k.Permissions}
		if k.Scope == scopeA {
			mockKey.ZoneIDs = []int64{mockA.ID}
		}
		mock.AddScopedKey(mockKey)
		wg.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()
			for _, cl := range all {
				var o outcome
				rc, mc := cl.fill(set.ZoneA, set.ZoneB), cl.fill(mockA, mockB)
				o.real, o.err = c.do(ctx, k.Key, rc.method, rc.path, rc.body, true)
				if o.err == nil {
					o.mock, o.err = mockClient.do(ctx, mockKey.Key, mc.method, mc.path, mc.body, false)
				}
				outcomes[i] = append(outcomes[i], o)
			}
		})
	}
	wg.Wait()

	for i, k := range set.Keys {
		for j, cl := range all {
			r.Requests++
			r.compare(k, cl, outcomes[i][j], baseline[j])
		}
	}
	slices.Sort(r.Refusals)

	// Keys of batches older than this file are no longer used by anyone.
	r.Deleted, err = c.deleteBatches(ctx, func(batch string) bool { return batch < header.Batch })
	return r, err
}

func (r *Report) compare(k Key, cl call, o outcome, baseline answer) {
	add := func(format string, a ...any) {
		what := fmt.Sprintf("key `%s`, `%s`", k.Name, cl)
		if cl.path == "/dnszone/records/scan" {
			what += " `" + cl.body + "`"
		}
		r.Findings = append(r.Findings, what+": "+fmt.Sprintf(format, a...))
	}
	if o.real.refused() {
		s := fmt.Sprintf("%d %s", o.real.Status, excerpt(o.real.Body))
		if !slices.Contains(r.Refusals, s) {
			r.Refusals = append(r.Refusals, s)
		}
	}
	switch {
	case o.err != nil:
		add("no answer: %v", o.err)
	case o.real.refused() != o.mock.refused():
		word := map[bool]string{true: "refuses", false: "accepts"}
		add("bunny.net %s the key, mockbunny %s it. bunny.net: %d `%s`",
			word[o.real.refused()], word[o.mock.refused()], o.real.Status, excerpt(o.real.Body))
	case o.real.refused():
		if o.real.Status != o.mock.Status || excerpt(o.real.Body) != excerpt(o.mock.Body) {
			add("refused in another way. bunny.net: %d `%s`, mockbunny: %d `%s`",
				o.real.Status, excerpt(o.real.Body), o.mock.Status, excerpt(o.mock.Body))
		}
	case !cl.statusVaries && o.real.Status != baseline.Status:
		add("status %d, but %d with the account key", o.real.Status, baseline.Status)
	}
}
