package scopedkeys

import (
	"context"
	"errors"
	"fmt"
	"maps"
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
// {DOMAIN} and {DOMAIN_B} for their domains, {MISSING} for the ID of a zone that is not in
// the account.
//
// No call has a lasting effect: where the endpoint would, the request is one
// that bunny.net can only refuse for its content (a record type that does not
// exist, a domain that is taken), so all keys see the same zones. Whether the
// *key* is refused shows all the same. Deleting really is in deletions.
type call struct {
	method, path, body string
	// The status depends on what ran before (a scan that is still busy), so
	// only whether the key is refused is compared.
	statusVaries bool
}

func (c call) String() string { return c.method + " " + c.path }

// label is the call as it is shown in the report.
func (c call) label() string {
	if c.path == "/dnszone/records/scan" { // two calls differ only in the body
		return fmt.Sprintf("`%s` `%s`", c, c.body)
	}
	return fmt.Sprintf("`%s`", c)
}

func calls() []call {
	list := make([]call, 0, 35)
	list = append(list, []call{
		{method: "GET", path: "/dnszone"},
		{method: "POST", path: "/dnszone", body: `{"Domain":"{DOMAIN}"}`},
		{method: "POST", path: "/dnszone/checkavailability", body: `{"Name":"{DOMAIN}"}`},
		{method: "POST", path: "/dnszone/records/scan", body: `{"Domain":"{DOMAIN}"}`, statusVaries: true},
		{method: "POST", path: "/dnszone/records/scan", body: `{"Domain":"{DOMAIN_B}"}`, statusVaries: true},
		{method: "POST", path: "/dnszone/records/scan", body: `{"Domain":"not-in-the-account.example"}`, statusVaries: true},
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

// deletions run last, in this order, with the named keys: a key for zone A
// may delete zone A only.
var deletions = []struct {
	key string
	call
}{
	{scopeA + "-D", call{method: "DELETE", path: "/dnszone/{B}", statusVaries: true}},
	{scopeA + "-D", call{method: "DELETE", path: "/dnszone/{A}"}},
	{scopeAll + "-D", call{method: "DELETE", path: "/dnszone/{B}"}},
}

func (c call) fill(a, b zone) call {
	r := strings.NewReplacer("{A}", fmt.Sprint(a.ID), "{B}", fmt.Sprint(b.ID),
		"{DOMAIN}", a.Domain, "{DOMAIN_B}", b.Domain, "{MISSING}", fmt.Sprint(missingZone))
	c.path, c.body = r.Replace(c.path), r.Replace(c.body)
	return c
}

// Report is the outcome of a check.
type Report struct {
	Keys, Requests int
	Deleted        int
	Refusals       []string // the different ways in which bunny.net refused a key
	Findings       []string

	otherRefusals map[string][]string // refusals that differ from mockbunny's: the calls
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

	skipped bool // see giveUpAfter
}

// checker is one running check.
type checker struct {
	*Report
	c      *Client
	a, b   zone // at bunny.net
	mock   *mockbunny.Server
	mockC  *Client
	mA, mB zone // the same zones at mockbunny

	mu       sync.Mutex
	noAnswer map[call]int // how often a call got no usable answer
}

// giveUpAfter is how often a call may get no usable answer, each time after
// many attempts, before it is skipped for the other keys.
const giveUpAfter = 3

// Check sends every call with every key to the real API and to a mockbunny
// with the same zones and keys, and reports the differences: whether the key
// is refused, how it is refused, and whether an accepted call gets the same
// status as with the account key.
//
// It makes two temporary zones, and keys for one of them, and deletes them.
// With an error there can also be a report: when only the clean-up failed.
func Check(ctx context.Context, c *Client, header Header, set *Set, now time.Time) (report *Report, err error) {
	oneWrite := *c
	oneWrite.writes = &sync.Mutex{}
	c = &oneWrite
	r := &Report{otherRefusals: map[string][]string{}}
	if left := header.Expires.Sub(now); left < renewBefore {
		r.Findings = append(r.Findings, fmt.Sprintf("the test keys expire on %s: run the workflow \"Create scoped test keys\" again",
			header.Expires.Format(time.DateOnly)))
	}
	missing, err := c.do(ctx, c.AccountKey, http.MethodGet, fmt.Sprintf("/dnszone/%d", missingZone), "", true)
	if err != nil {
		return nil, err
	}
	if missing.Status != http.StatusNotFound {
		return nil, fmt.Errorf("zone %d should not exist, but GET gives status %d", missingZone, missing.Status)
	}

	// Leftovers of an interrupted check first; our own at the end.
	if err := c.cleanUp(ctx); err != nil {
		return nil, err
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if cleanupErr := c.cleanUp(cctx); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("clean-up: %w", cleanupErr))
		}
	}()

	batch := now.UTC().Format("20060102150405")
	mock := mockbunny.New()
	defer mock.Close()
	ch := &checker{Report: r, c: c, mock: mock, mockC: &Client{BaseURL: mock.URL()}, noAnswer: map[call]int{}}
	if ch.a, err = c.createZone(ctx, "a-"+batch+zoneSuffix); err != nil {
		return nil, err
	}
	if ch.b, err = c.createZone(ctx, "b-"+batch+zoneSuffix); err != nil {
		return nil, err
	}
	ch.mA = zone{ID: mock.AddZone(ch.a.Domain), Domain: ch.a.Domain}
	ch.mB = zone{ID: mock.AddZone(ch.b.Domain), Domain: ch.b.Domain}

	// Before making keys, which costs e-mails.
	all, baseline, err := ch.baseline(ctx)
	if err != nil {
		return nil, err
	}
	zoneKeys, err := ch.makeZoneKeys(ctx, batch, now)
	if err != nil {
		return nil, err
	}
	keys := slices.Concat(set.Keys, zoneKeys)
	r.Keys = len(keys)
	for _, k := range keys {
		mockKey := mockbunny.ScopedKey{Key: mockKeyName(k), Permissions: k.Permissions}
		if k.Scope == scopeA {
			mockKey.ZoneIDs = []int64{ch.mA.ID}
		}
		mock.AddScopedKey(mockKey)
	}

	ch.compareCalls(ctx, keys, all, baseline)
	for _, d := range deletions {
		i := slices.IndexFunc(keys, func(k Key) bool { return k.Name == d.key })
		if i < 0 {
			continue // bunny.net did not want to make this key
		}
		r.compare(keys[i], d.call, ch.both(ctx, keys[i], d.call), answer{Status: http.StatusNoContent})
	}
	slices.Sort(r.Refusals)
	for _, text := range slices.Sorted(maps.Keys(r.otherRefusals)) {
		list := r.otherRefusals[text]
		n := len(list)
		slices.Sort(list)
		r.Findings = append(r.Findings, fmt.Sprintf("refused in another way, %d times. %s. Calls: %s", n, text, strings.Join(slices.Compact(list), ", ")))
	}
	for _, cl := range all {
		if n := ch.noAnswer[cl]; n >= giveUpAfter {
			r.Findings = append(r.Findings, fmt.Sprintf("%s: skipped for the other keys, after no usable answer for %d", cl.label(), n))
		}
	}

	// Keys of batches older than this file are no longer used by anyone.
	r.Deleted, err = c.deleteKeys(ctx, namePrefix, func(b string) bool { return b < header.Batch })
	return r, err
}

// cleanUp deletes the temporary keys and zones of all checks.
func (c *Client) cleanUp(ctx context.Context) error {
	_, err := c.deleteKeys(ctx, zonePrefix, func(string) bool { return true })
	return errors.Join(err, c.deleteCheckZones(ctx))
}

// makeZoneKeys makes the keys for zone A and waits until they work. They are
// deleted within minutes; the long expiry prevents an extra e-mail from
// bunny.net that they are about to expire.
func (ch *checker) makeZoneKeys(ctx context.Context, batch string, now time.Time) ([]Key, error) {
	types, err := ch.c.resourceTypes(ctx)
	if err != nil {
		return nil, err
	}
	dns, err := types.resourceOf(mockbunny.PermissionRead)
	if err != nil {
		return nil, err
	}
	var keys []Key
	for _, k := range zoneVariants() {
		created, err := ch.c.createKey(ctx, zonePrefix+batch+"-"+k.Name, now.Add(keyLifetime), k.Permissions, dns, []string{fmt.Sprint(ch.a.ID)})
		var refusal *apiError
		if errors.As(err, &refusal) && (refusal.Key == "scopedapikey.validation" || refusal.Key == "scopedapikey.limit_reached") {
			ch.Findings = append(ch.Findings, fmt.Sprintf("key `%s` for one zone was not made, so it is not compared: `%s`", k.Name, refusal.Body))
			continue
		}
		if err != nil {
			return nil, err
		}
		k.Key = created.Key
		keys = append(keys, k)
	}
	for _, k := range keys {
		// 401: not known yet. 403: known, but not allowed to list zones.
		if ok, last := ch.c.waitFor(ctx, k.Key, func(a answer) bool { return a.ok() || a.Status == http.StatusForbidden }); !ok {
			return nil, fmt.Errorf("new key %s does not work: status %d %s", k.Name, last.Status, excerpt(last.Body))
		}
	}
	return keys, nil
}

func mockKeyName(k Key) string { return "mock-" + k.Name }

// both sends a call to bunny.net and to mockbunny.
func (ch *checker) both(ctx context.Context, k Key, cl call) outcome {
	var o outcome
	rc, mc := cl.fill(ch.a, ch.b), cl.fill(ch.mA, ch.mB)
	ch.mu.Lock()
	o.skipped = ch.noAnswer[cl] >= giveUpAfter
	ch.mu.Unlock()
	if o.skipped {
		return o
	}
	o.real, o.err = ch.c.do(ctx, k.Key, rc.method, rc.path, rc.body, true)
	if o.err != nil {
		ch.mu.Lock()
		ch.noAnswer[cl]++
		ch.mu.Unlock()
	} else {
		o.mock, o.err = ch.mockC.do(ctx, mockKeyName(k), mc.method, mc.path, mc.body, false)
	}
	return o
}

// baseline sends every call with the account key. It returns the calls that
// got a usable answer, with the answers; the others are findings.
func (ch *checker) baseline(ctx context.Context) ([]call, []answer, error) {
	var usable []call
	var answers []answer
	for _, cl := range calls() {
		ch.Requests++
		f := cl.fill(ch.a, ch.b)
		a, err := ch.c.do(ctx, ch.c.AccountKey, f.method, f.path, f.body, true)
		switch {
		case ctx.Err() != nil:
			return nil, nil, ctx.Err()
		case err != nil:
			ch.Findings = append(ch.Findings, fmt.Sprintf("`%s` has no usable answer with the account key, so it is not compared: %v", cl, err))
		case a.refused():
			ch.Findings = append(ch.Findings, fmt.Sprintf("`%s` is refused with the account key, so it is not compared: %d `%s`", cl, a.Status, excerpt(a.Body)))
		default:
			usable, answers = append(usable, cl), append(answers, a)
		}
	}
	if len(usable) == 0 {
		return nil, nil, errors.New("no call works with the account key")
	}
	return usable, answers, nil
}

// compareCalls compares the calls for all keys, and with the account key.
func (ch *checker) compareCalls(ctx context.Context, keys []Key, all []call, baseline []answer) {
	// A few keys at a time; the calls of one key one after the other.
	outcomes := make([][]outcome, len(keys))
	limit := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, k := range keys {
		wg.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()
			for _, cl := range all {
				outcomes[i] = append(outcomes[i], ch.both(ctx, k, cl))
			}
		})
	}
	wg.Wait()
	for i, k := range keys {
		for j, cl := range all {
			ch.compare(k, cl, outcomes[i][j], baseline[j])
		}
	}
}

func (r *Report) compare(k Key, cl call, o outcome, baseline answer) {
	if o.skipped {
		return
	}
	r.Requests++
	add := func(format string, a ...any) {
		r.Findings = append(r.Findings, fmt.Sprintf("key `%s`, %s: ", k.Name, cl.label())+fmt.Sprintf(format, a...))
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
		word := map[bool]string{true: "refuses", false: "does not refuse"}
		add("bunny.net %s the key, mockbunny %s it. bunny.net: %d `%s`",
			word[o.real.refused()], word[o.mock.refused()], o.real.Status, excerpt(o.real.Body))
	case o.real.refused():
		if o.real.Status != o.mock.Status || excerpt(o.real.Body) != excerpt(o.mock.Body) {
			text := fmt.Sprintf("bunny.net: %d `%s`, mockbunny: %d `%s`",
				o.real.Status, excerpt(o.real.Body), o.mock.Status, excerpt(o.mock.Body))
			r.otherRefusals[text] = append(r.otherRefusals[text], cl.label())
		}
	case !cl.statusVaries && o.real.Status != baseline.Status:
		add("status %d, but %d with the account key", o.real.Status, baseline.Status)
	}
}
