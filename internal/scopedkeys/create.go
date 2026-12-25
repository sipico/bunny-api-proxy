package scopedkeys

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

// The two permanent test zones. They stay in the test account, because a key
// for one zone names the zone's ID.
const (
	domainA = "zone-a-permanent-bunnyproxytest.xyz"
	domainB = "zone-b-permanent-bunnyproxytest.xyz"
)

// IsPermanentZone reports whether a zone belongs in the test account, so that
// tests that want an empty account can leave it out.
func IsPermanentZone(domain string) bool { return domain == domainA || domain == domainB }

// Zone scopes of a key.
const (
	scopeAll   = "all"   // all zones
	scopeA     = "a"     // zone A only
	scopeOther = "other" // no DNS zones, but another product
)

// FullKeyName is the key with every DNS permission for all zones.
const FullKeyName = "all-RUCDS"

const (
	namePrefix   = "bunnyproxytest-"
	keyLifetime  = 365 * 24 * time.Hour
	canaryPolls  = 150 // x 2 seconds
	otherProduct = "PullZone.Read"
)

var dnsPermissions = []struct{ letter, name string }{
	{"R", mockbunny.PermissionRead}, {"U", mockbunny.PermissionUpdate}, {"C", mockbunny.PermissionCreate},
	{"D", mockbunny.PermissionDelete}, {"S", mockbunny.PermissionStatistics},
}

// variants returns every combination of the DNS permissions, for all zones
// and for zone A, and one key without DNS permissions. The most telling ones
// (all permissions, then single ones) come first, in case bunny.net's limit
// on the number of keys is reached.
func variants() []Key {
	var keys []Key
	for mask := 1; mask < 1<<len(dnsPermissions); mask++ {
		letters, perms := "", []string{}
		for i, p := range dnsPermissions {
			if mask&(1<<i) != 0 {
				letters += p.letter
				perms = append(perms, p.name)
			}
		}
		for _, scope := range []string{scopeAll, scopeA} {
			keys = append(keys, Key{Name: scope + "-" + letters, Permissions: perms, Scope: scope})
		}
	}
	keys = append(keys, Key{Name: scopeOther, Permissions: []string{otherProduct}, Scope: scopeOther})
	order := func(k Key) int { return len(k.Permissions) % len(dnsPermissions) } // all five: 0
	slices.SortStableFunc(keys, func(a, b Key) int { return cmp.Compare(order(a), order(b)) })
	return keys
}

// Creation tells what happened while the keys were made.
type Creation struct {
	Created      int
	Refused      []string // keys bunny.net does not want to make, with the reason
	LimitReached bool
	Works        time.Duration // until a new key worked
	Stops        time.Duration // until a deleted key was refused; 0 = still accepted when we stopped waiting
	WildcardOnly []string      // DNS permissions that need all zones, says bunny.net
	Deleted      int           // keys of earlier runs that were removed
}

// Markdown renders the result for the job summary. It contains no keys.
func (r *Creation) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Scoped test keys\n\n- Keys made: %d\n- Unused keys of earlier runs deleted: %d\n", r.Created, r.Deleted)
	fmt.Fprintf(&b, "- A new key worked after %s\n", r.Works.Round(time.Second))
	if r.Stops == 0 {
		b.WriteString("- A deleted key **still worked** when we stopped waiting\n")
	} else {
		fmt.Fprintf(&b, "- A deleted key was refused after %s\n", r.Stops.Round(time.Second))
	}
	fmt.Fprintf(&b, "- Permissions that need all zones, says bunny.net: %s\n", strings.Join(append([]string{}, r.WildcardOnly...), ", "))
	if r.LimitReached {
		b.WriteString("- **bunny.net's limit on the number of keys was reached**: the set is not complete\n")
	}
	for _, s := range r.Refused {
		fmt.Fprintf(&b, "- Not made: %s\n", s)
	}
	b.WriteString("\nNext: put the file from the artifact in the repository.\n")
	return b.String()
}

// Create makes a new set of keys and returns the sealed file. keepBatch is
// the batch of the file now in use, whose keys must stay until the new file
// replaces it ("" = none); other keys of earlier runs are deleted.
func Create(ctx context.Context, c *Client, now time.Time, keepBatch string) (sealed []byte, result *Creation, err error) {
	result = &Creation{}
	types, err := c.resourceTypes(ctx)
	if err != nil {
		return nil, nil, err
	}
	dns, err := types.resourceOf(mockbunny.PermissionRead)
	if err != nil {
		return nil, nil, err
	}
	other, err := types.resourceOf(otherProduct)
	if err != nil {
		return nil, nil, err
	}
	for name, p := range types[dns].Permissions {
		if p.WildcardOnly {
			result.WildcardOnly = append(result.WildcardOnly, name)
		}
	}
	slices.Sort(result.WildcardOnly)

	if result.Deleted, err = c.deleteBatches(ctx, func(batch string) bool { return batch != keepBatch }); err != nil {
		return nil, nil, err
	}
	set := &Set{}
	if set.ZoneA, err = c.ensureZone(ctx, domainA); err != nil {
		return nil, nil, err
	}
	if set.ZoneB, err = c.ensureZone(ctx, domainB); err != nil {
		return nil, nil, err
	}

	batch := now.UTC().Format("20060102150405")
	expires := now.UTC().Add(keyLifetime).Truncate(time.Second)
	defer func() {
		if err != nil { // the keys are lost: do not leave them behind
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			defer cancel()
			_, cleanupErr := c.deleteBatches(cctx, func(b string) bool { return b == batch })
			err = errors.Join(err, cleanupErr)
		}
	}()

	// One key first, to see that keys work at all before making the rest.
	if err = c.canary(ctx, namePrefix+batch+"-canary", expires, dns, result); err != nil {
		return nil, nil, err
	}

	for _, k := range variants() {
		resource, ids := dns, []string{"*"}
		switch k.Scope {
		case scopeA:
			ids = []string{strconv.FormatInt(set.ZoneA.ID, 10)}
		case scopeOther:
			resource = other
		}
		var created createdKey
		created, err = c.createKey(ctx, namePrefix+batch+"-"+k.Name, expires, k.Permissions, resource, ids)
		var refusal *apiError
		if errors.As(err, &refusal) && refusal.Key == "scopedapikey.limit_reached" {
			result.LimitReached = true
			break
		}
		if errors.As(err, &refusal) && refusal.Key == "scopedapikey.validation" {
			result.Refused = append(result.Refused, k.Name+": "+refusal.Body)
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		k.Key = created.Key
		set.Keys = append(set.Keys, k)
		result.Created++
	}
	sealed, err = Seal(c.AccountKey, Header{Batch: batch, Expires: expires}, set)
	return sealed, result, err
}

// canary makes a key with all DNS permissions, measures how long it takes to
// work, deletes it and measures how long it keeps working.
func (c *Client) canary(ctx context.Context, name string, expires time.Time, dns string, result *Creation) error {
	perms := make([]string, 0, len(dnsPermissions))
	for _, p := range dnsPermissions {
		perms = append(perms, p.name)
	}
	k, err := c.createKey(ctx, name, expires, perms, dns, []string{"*"})
	if err != nil {
		return err
	}
	start := time.Now()
	if ok, last := c.waitFor(ctx, k.Key, answer.ok); !ok {
		return fmt.Errorf("a new key with all DNS permissions does not work: GET /dnszone gives %d %s", last.Status, excerpt(last.Body))
	}
	result.Works = max(time.Since(start), 1)
	if err := c.deleteKey(ctx, k.ID); err != nil {
		return err
	}
	start = time.Now()
	if ok, _ := c.waitFor(ctx, k.Key, answer.refused); ok {
		result.Stops = max(time.Since(start), 1)
	}
	return ctx.Err()
}

func (c *Client) waitFor(ctx context.Context, key string, done func(answer) bool) (bool, answer) {
	var last answer
	for range canaryPolls {
		a, err := c.do(ctx, key, http.MethodGet, "/dnszone?perPage=5", "", false)
		if err == nil && done(a) {
			return true, a
		}
		last = a
		if c.pause(ctx, 1) != nil {
			break
		}
	}
	return false, last
}

// deleteBatches deletes the test keys (and only those) of the batches that
// match.
func (c *Client) deleteBatches(ctx context.Context, match func(batch string) bool) (int, error) {
	keys, err := c.listKeys(ctx)
	if err != nil {
		return 0, err
	}
	deleted := 0
	for _, k := range keys {
		rest, ours := strings.CutPrefix(strings.ToLower(k.Name), namePrefix)
		batch, _, named := strings.Cut(rest, "-")
		if !ours || !named || !match(batch) {
			continue
		}
		if err := c.deleteKey(ctx, k.ID); err != nil {
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
}
