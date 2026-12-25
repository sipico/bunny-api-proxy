package scopedkeys

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
)

// Client talks to the bunny.net API (or mockbunny).
type Client struct {
	BaseURL    string
	AccountKey string
	HTTP       *http.Client  // nil = a client with a timeout
	Pause      time.Duration // wait between polls and retries; 0 = 2 seconds

	// writes, when set, lets one change through at a time: bunny.net answers
	// 409 to changes of one zone at the same time.
	writes *sync.Mutex
}

const (
	maxAttempts   = 6
	maxRetryAfter = time.Minute
)

var defaultHTTPClient = &http.Client{Timeout: 30 * time.Second}

type answer struct {
	Status     int
	Body       []byte
	retryAfter time.Duration
}

func (a answer) ok() bool { return a.Status >= 200 && a.Status < 300 }

// refused reports whether bunny.net refused the key, not the request.
func (a answer) refused() bool {
	return a.Status == http.StatusUnauthorized || a.Status == http.StatusForbidden
}

// temporary reports whether the answer says nothing about the request itself.
// 409: "being modified by another request. Retry shortly."
func (a answer) temporary() bool {
	return a.Status == http.StatusConflict || a.Status == http.StatusTooManyRequests || a.Status >= http.StatusInternalServerError
}

func (a answer) errorKey() string {
	var e struct{ ErrorKey string }
	_ = json.Unmarshal(a.Body, &e) //nolint:errcheck // no JSON: no key
	return e.ErrorKey
}

func (c *Client) pause(ctx context.Context, times int) error {
	d := c.Pause
	if d == 0 {
		d = 2 * time.Second
	}
	return sleep(ctx, d*time.Duration(times))
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// do sends a request with the given key, and repeats it when there is no
// answer or a temporary one. After the last attempt a temporary answer is an
// error. When repeat is false, only 429 is repeated: any other answer leaves
// open whether the request was carried out.
func (c *Client) do(ctx context.Context, key, method, path, body string, repeat bool) (answer, error) {
	for attempt := 1; ; attempt++ {
		a, err := c.once(ctx, key, method, path, body)
		if err == nil && !a.temporary() {
			return a, nil
		}
		again := repeat || err == nil && a.Status == http.StatusTooManyRequests
		if !again || attempt == maxAttempts {
			if err == nil {
				err = &apiError{Method: method, Path: path, Status: a.Status, Key: a.errorKey(), Body: excerpt(a.Body)}
			}
			return a, err
		}
		if err := c.pause(ctx, attempt); err != nil {
			return a, err
		}
		if err := sleep(ctx, min(a.retryAfter, maxRetryAfter)); err != nil {
			return a, err
		}
	}
}

func (c *Client) once(ctx context.Context, key, method, path, body string) (answer, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, strings.NewReader(body))
	if err != nil {
		return answer{}, err
	}
	req.Header.Set("AccessKey", key)
	req.Header.Set("Accept", "application/json")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.writes != nil && method != http.MethodGet {
		c.writes.Lock()
		defer c.writes.Unlock()
	}
	client := c.HTTP
	if client == nil {
		client = defaultHTTPClient
	}
	resp, err := bunny.NoRedirects(client).Do(req) // the key goes only to BaseURL
	if err != nil {
		return answer{}, err
	}
	defer resp.Body.Close() //nolint:errcheck
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	seconds, _ := strconv.Atoi(resp.Header.Get("Retry-After")) //nolint:errcheck // absent or a date: 0
	return answer{Status: resp.StatusCode, Body: b, retryAfter: time.Duration(seconds) * time.Second}, err
}

// account sends a request with the account key and decodes the answer.
// The error never contains a successful answer: that can hold a new key.
func (c *Client) account(ctx context.Context, method, path string, body, into any) error {
	var payload string
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil { // coverage-ignore: plain structs
			return err
		}
		payload = string(b)
	}
	// A repeated POST could make something twice.
	a, err := c.do(ctx, c.AccountKey, method, path, payload, method != http.MethodPost)
	if err != nil {
		return err
	}
	if method == http.MethodDelete && a.Status == http.StatusNotFound {
		return nil // gone already, for example by an attempt whose answer got lost
	}
	if !a.ok() {
		return &apiError{Method: method, Path: path, Status: a.Status, Key: a.errorKey(), Body: excerpt(a.Body)}
	}
	if into == nil {
		return nil
	}
	if err := json.Unmarshal(a.Body, into); err != nil {
		return fmt.Errorf("%s %s: status %d, but the answer is not the expected JSON", method, path, a.Status)
	}
	return nil
}

type apiError struct {
	Method, Path string
	Status       int
	Key          string
	Body         string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%s %s: status %d: %s", e.Method, e.Path, e.Status, e.Body)
}

func excerpt(b []byte) string {
	const limit = 300
	b = bytes.Join(bytes.Fields(b), []byte(" "))
	if len(b) > limit {
		b = append(b[:limit:limit], "..."...)
	}
	return string(b)
}

// zone is one of the two temporary zones of a check.
type zone struct {
	ID     int64 `json:"Id"`
	Domain string
}

// zoneSuffix marks the temporary zones of a check.
const zoneSuffix = "-bapkeys.xyz"

// IsCheckZone reports whether a zone is a temporary zone of a running check,
// so that other tests that want an empty account can leave it out.
func IsCheckZone(domain string) bool { return strings.HasSuffix(domain, zoneSuffix) }

func (c *Client) createZone(ctx context.Context, domain string) (zone, error) {
	z := zone{}
	err := c.account(ctx, http.MethodPost, "/dnszone", map[string]string{"Domain": domain}, &z)
	if err == nil && z.ID == 0 {
		err = fmt.Errorf("bunny.net created %s without an ID", domain)
	}
	z.Domain = domain
	return z, err
}

// deleteCheckZones deletes the zones of this check and of earlier ones that
// were interrupted, and no others. It goes on after an error.
func (c *Client) deleteCheckZones(ctx context.Context) error {
	var list struct{ Items []zone }
	if err := c.account(ctx, http.MethodGet, "/dnszone?perPage=1000", nil, &list); err != nil {
		return err
	}
	var errs []error
	for _, z := range list.Items {
		if IsCheckZone(z.Domain) {
			errs = append(errs, c.account(ctx, http.MethodDelete, fmt.Sprintf("/dnszone/%d", z.ID), nil, nil))
		}
	}
	return errors.Join(errs...)
}

type resourceTypes map[string]struct {
	Permissions map[string]struct{ WildcardOnly bool }
}

// resourceOf returns the resource type a permission belongs to, for example
// "dnszone" for "DnsZone.Read".
func (r resourceTypes) resourceOf(permission string) (string, error) {
	for typ, info := range r {
		if _, ok := info.Permissions[permission]; ok {
			return typ, nil
		}
	}
	return "", fmt.Errorf("bunny.net does not list the permission %s", permission)
}

func (c *Client) resourceTypes(ctx context.Context) (resourceTypes, error) {
	var r resourceTypes
	return r, c.account(ctx, http.MethodGet, "/apikey/scoped/permissions", nil, &r)
}

type createdKey struct {
	ID  string `json:"Id"`
	Key string
}

func (c *Client) createKey(ctx context.Context, name string, expires time.Time, permissions []string, resource string, ids []string) (createdKey, error) {
	var k createdKey
	err := c.account(ctx, http.MethodPost, "/apikey/scoped", map[string]any{
		"Name":        name,
		"Description": "Test key of the bunny-api-proxy test suite, made by a workflow",
		"Expiry":      expires.UTC().Format(time.RFC3339),
		"Permissions": permissions,
		"Resources":   map[string][]string{resource: ids},
	}, &k)
	if err == nil && (k.ID == "" || k.Key == "") {
		err = fmt.Errorf("bunny.net created key %s without an ID or key", name)
	}
	return k, err
}

func (c *Client) deleteKey(ctx context.Context, id string) error {
	return c.account(ctx, http.MethodDelete, "/apikey/scoped/"+url.PathEscape(id), nil, nil)
}

type listedKey struct {
	ID   string `json:"Id"`
	Name string
}

func (c *Client) listKeys(ctx context.Context) ([]listedKey, error) {
	var all []listedKey
	for page := 1; ; page++ {
		var list struct {
			Items        []listedKey
			HasMoreItems bool
		}
		if err := c.account(ctx, http.MethodGet, fmt.Sprintf("/apikey/scoped?page=%d&perPage=1000", page), nil, &list); err != nil {
			return nil, err
		}
		all = append(all, list.Items...)
		if !list.HasMoreItems || len(list.Items) == 0 {
			return all, nil
		}
	}
}
