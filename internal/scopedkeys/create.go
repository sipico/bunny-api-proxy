package scopedkeys

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

// Zone scopes of a key.
const (
	scopeAll   = "all"   // all zones
	scopeA     = "a"     // the check's temporary zone A only
	scopeOther = "other" // no DNS zones, but another product
)

// FullKeyName is the key with every DNS permission for all zones.
const FullKeyName = "all-RUCDS"

const (
	namePrefix   = "bunnyproxytest-"     // keys in the file
	zonePrefix   = "bunnyproxytestzone-" // temporary keys of the check, for one zone
	keyLifetime  = 365 * 24 * time.Hour
	canaryPolls  = 150 // x 2 seconds
	spareKeys    = 5   // room for zoneVariants when bunny.net's limit is reached
	otherProduct = "PullZone.Read"
)

var dnsPermissions = []struct{ letter, name string }{
	{"R", mockbunny.PermissionRead}, {"U", mockbunny.PermissionUpdate}, {"C", mockbunny.PermissionCreate},
	{"D", mockbunny.PermissionDelete}, {"S", mockbunny.PermissionStatistics},
}

// variants returns the keys for the file: every combination of the DNS
// permissions for all zones, and one key without DNS permissions. The most
// telling ones (all permissions, then single ones) come first, in case
// bunny.net's limit on the number of keys is reached.
//
// Keys for one zone cannot be in the file: they name the zone's ID, and the
// test account has no zones that stay. See zoneVariants.
func variants() []Key {
	keys := make([]Key, 0, 1<<len(dnsPermissions))
	for mask := 1; mask < 1<<len(dnsPermissions); mask++ {
		letters, perms := "", []string{}
		for i, p := range dnsPermissions {
			if mask&(1<<i) != 0 {
				letters += p.letter
				perms = append(perms, p.name)
			}
		}
		keys = append(keys, Key{Name: scopeAll + "-" + letters, Permissions: perms, Scope: scopeAll})
	}
	keys = append(keys, Key{Name: scopeOther, Permissions: []string{otherProduct}, Scope: scopeOther})
	order := func(k Key) int { return len(k.Permissions) % len(dnsPermissions) } // all five: 0
	slices.SortStableFunc(keys, func(a, b Key) int { return cmp.Compare(order(a), order(b)) })
	return keys
}

// zoneVariants returns the keys for zone A that every check makes and deletes
// again: one per DNS permission. bunny.net sends an e-mail for each, and
// accepts a key that has any one of the permissions an endpoint lists, so
// combinations would add e-mails but no knowledge.
func zoneVariants() []Key {
	keys := make([]Key, 0, len(dnsPermissions))
	for _, p := range dnsPermissions {
		keys = append(keys, Key{Name: scopeA + "-" + p.letter, Permissions: []string{p.name}, Scope: scopeA})
	}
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

	if result.Deleted, err = c.deleteKeys(ctx, namePrefix, func(batch string) bool { return batch != keepBatch }); err != nil {
		return nil, nil, err
	}
	set := &Set{}
	batch := now.UTC().Format("20060102150405")
	expires := now.UTC().Add(keyLifetime).Truncate(time.Second)
	defer func() {
		if err != nil { // the keys are lost: do not leave them behind
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			defer cancel()
			_, cleanupErr := c.deleteKeys(cctx, namePrefix, func(b string) bool { return b == batch })
			err = errors.Join(err, cleanupErr)
		}
	}()

	// One key first, to see that keys work at all before making the rest.
	if err = c.canary(ctx, namePrefix+batch+"-canary", expires, dns, result); err != nil {
		return nil, nil, err
	}

	var ids []string
	for _, k := range variants() {
		resource := dns
		if k.Scope == scopeOther {
			resource = other
		}
		var created createdKey
		created, err = c.createKey(ctx, namePrefix+batch+"-"+k.Name, expires, k.Permissions, resource, []string{"*"})
		var refusal *apiError
		if errors.As(err, &refusal) && refusal.Key == "scopedapikey.limit_reached" {
			result.LimitReached = true
			// Leave room for the keys of the check. The least telling ones go.
			for range min(spareKeys, len(ids)-1) {
				last := len(ids) - 1
				if err = c.deleteKey(ctx, ids[last]); err != nil {
					return nil, nil, err
				}
				ids, set.Keys = ids[:last], set.Keys[:last]
				result.Created--
			}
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
		ids = append(ids, created.ID)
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

// deleteKeys deletes the test keys with this name prefix (and only those) of
// the batches that match. It goes on after an error.
func (c *Client) deleteKeys(ctx context.Context, prefix string, match func(batch string) bool) (int, error) {
	keys, err := c.listKeys(ctx)
	if err != nil {
		return 0, err
	}
	deleted := 0
	var errs []error
	for _, k := range keys {
		rest, ours := strings.CutPrefix(strings.ToLower(k.Name), prefix)
		batch, _, named := strings.Cut(rest, "-")
		if !ours || !named || !match(batch) {
			continue
		}
		if err := c.deleteKey(ctx, k.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		deleted++
	}
	return deleted, errors.Join(errs...)
}

// CleanCheck deletes the temporary zones and keys of an interrupted Check.
func CleanCheck(ctx context.Context, c *Client) error { return c.cleanUp(ctx) }

// CleanCreate deletes the keys of an interrupted Create: all except those of
// keepBatch, the batch in use. It does not touch a check that is running.
func CleanCreate(ctx context.Context, c *Client, keepBatch string) error {
	_, err := c.deleteKeys(ctx, namePrefix, func(batch string) bool { return batch != keepBatch })
	return err
}
