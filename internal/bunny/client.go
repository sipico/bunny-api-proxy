// Package bunny provides types and error handling for the bunny.net API client.
package bunny

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	// DefaultBaseURL is the default base URL for the bunny.net API.
	DefaultBaseURL = "https://api.bunny.net"

	// MaxResponseSize is the largest answer the Client reads, in bytes and
	// after decompression. bunny.net sends about 470 bytes for a DNS record,
	// so this is enough for about 70,000 records in one answer: a full page of
	// 1000 zones with 70 records each. An exported record is much smaller.
	MaxResponseSize = 32 << 20

	// smallAnswer is the size of the start of a list or zone that the Client reads
	// without asking, see WithLargeAnswers: about 140 records.
	smallAnswer = 64 << 10
	// wholeAnswer is up to which size it has the whole text in memory before it
	// reads the JSON in it. That is faster than reading it while it comes in.
	wholeAnswer = 1 << 20
)

// Client is an HTTP client for the bunny.net DNS API.
type Client struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
	waitRead   func(context.Context) (done func(), err error)
	waitLarge  func(context.Context) error
}

// Option configures a Client.
type Option func(*Client)

// WithBaseURL sets a custom base URL (useful for testing with mock server).
func WithBaseURL(url string) Option {
	return func(c *Client) {
		c.baseURL = url
	}
}

// WithHTTPClient sets a custom HTTP client. The Client uses a copy of it that
// does not follow redirects.
func WithHTTPClient(client *http.Client) Option {
	return func(c *Client) {
		c.httpClient = client
	}
}

// WithLargeAnswers sets two functions that can wait until there is enough memory
// for an answer with a list or zone. The Client calls read before it reads more
// than the first 64 KB, and done when it does not need the text any more. For more
// than 1 MB, it also calls large. If one of them returns an error, the call returns
// the same.
func WithLargeAnswers(read func(context.Context) (done func(), err error), large func(context.Context) error) Option {
	return func(c *Client) {
		c.waitRead, c.waitLarge = read, large
	}
}

// NewClient creates a new bunny.net API client.
func NewClient(apiKey string, opts ...Option) *Client {
	c := &Client{
		baseURL:    DefaultBaseURL,
		apiKey:     apiKey,
		httpClient: http.DefaultClient,
		waitRead:   func(context.Context) (func(), error) { return func() {}, nil },
		waitLarge:  func(context.Context) error { return nil },
	}

	for _, opt := range opts {
		opt(c)
	}
	c.httpClient = NoRedirects(c.httpClient)

	return c
}

// NoRedirects returns a copy of client that returns a redirect as it is
// instead of following it. Use it for every request with a bunny.net key:
// http.Client removes Authorization when it follows a redirect to another
// host, but not the AccessKey header. bunny.net's API does not redirect.
func NoRedirects(client *http.Client) *http.Client {
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

// readBody reads the whole answer to req.
//   - A status that is not an answer of the API (see isUnusable) gives an
//     *UnusableStatusError, without reading the body.
//   - A 429 gives a *RateLimitError, without reading the body.
//   - An answer above MaxResponseSize gives a *TooLargeError, never a part of
//     the answer.
//   - An answer that breaks off gives a *url.Error, the type http.Client uses
//     for every other failure of the connection. The errors below it depend on
//     the HTTP version: HTTP/2 has its own, unexported types.
func readBody(req *http.Request, resp *http.Response) ([]byte, error) {
	if isUnusable(resp.StatusCode) {
		return nil, &UnusableStatusError{StatusCode: resp.StatusCode}
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &RateLimitError{RetryAfter: checkedRetryAfter(resp.Header.Get("Retry-After"))}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseSize+1))
	if err != nil {
		return nil, &url.Error{Op: req.Method, URL: urlForLog(req), Err: err}
	}
	if len(body) > MaxResponseSize {
		return nil, &TooLargeError{StatusCode: resp.StatusCode}
	}
	return body, nil
}

// urlForLog returns the URL of req without the query, for the log and for
// errors that end up there: a search text can be the value of a record. A
// password in BUNNY_API_URL is masked.
func urlForLog(req *http.Request) string {
	u := *req.URL
	u.RawQuery = ""
	return u.Redacted()
}

// answerRules are the rules of json.Unmarshal, except that the text is not
// checked completely before it is read: that takes almost as long as reading it.
// So an error can leave a value that is half filled.
var answerRules = jsonv2.JoinOptions(json.DefaultOptionsV1(), json.ReportErrorsWithLegacySemantics(false))

// decodeAnswer reads the JSON body of an answer into the value v points to. It
// returns an *UnreadableAnswerError if it cannot; do not use v then.
func decodeAnswer(statusCode int, body []byte, v any) error {
	err := jsonv2.Unmarshal(body, v, answerRules)
	if err != nil {
		// The error of json.Unmarshal says which field it is, in the usual words
		if same := json.Unmarshal(body, v); same != nil {
			err = same
		}
	} else if string(bytes.TrimSpace(body)) == "null" { // leaves v as it is
		err = errors.New("the answer is null")
	}
	if err != nil {
		return &UnreadableAnswerError{StatusCode: statusCode, Err: err}
	}
	return nil
}

// readInto reads an answer with a list or zone into the value v points to, with
// the same errors as readBody and decodeAnswer. It never has the whole text of a
// large answer in memory: that is several times the size of the records in it.
// few says that v needs little memory for an answer of any size.
func (c *Client) readInto(req *http.Request, resp *http.Response, v any, few bool) error {
	broken := func(err error) error {
		return &url.Error{Op: req.Method, URL: urlForLog(req), Err: err}
	}
	start, err := io.ReadAll(io.LimitReader(resp.Body, smallAnswer))
	if err != nil {
		return broken(err)
	}
	if len(start) < smallAnswer {
		return decodeAnswer(resp.StatusCode, start, v)
	}

	if !few {
		done, err := c.waitRead(req.Context())
		if err != nil {
			return err
		}
		defer done()
		more, err := io.ReadAll(io.LimitReader(resp.Body, wholeAnswer-smallAnswer))
		if err != nil {
			return broken(err)
		}
		if start = append(start, more...); len(start) < wholeAnswer {
			return decodeAnswer(resp.StatusCode, start, v)
		}
		if err := c.waitLarge(req.Context()); err != nil {
			return err
		}
	}

	rest := &answerRest{body: resp.Body, left: MaxResponseSize - len(start)}
	err = jsonv2.UnmarshalRead(io.MultiReader(bytes.NewReader(start), rest), v, answerRules)
	switch {
	case rest.left < 0:
		return &TooLargeError{StatusCode: resp.StatusCode}
	case rest.err != nil:
		return broken(rest.err)
	case err == nil && len(bytes.TrimSpace(start)) == 0: // so not checked for null
		err = errors.New("the answer starts with too much white space")
	}
	if err != nil {
		return &UnreadableAnswerError{StatusCode: resp.StatusCode, Err: err}
	}
	return nil
}

// answerRest is the rest of a large answer. It remembers why it ended: the error
// of the JSON decoder does not say it.
type answerRest struct {
	body io.Reader
	left int   // below 0: the answer is larger than MaxResponseSize
	err  error // of the connection
}

// Read implements io.Reader.
func (r *answerRest) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	r.left -= n
	if r.left < 0 {
		return 0, &TooLargeError{}
	}
	if err != nil && !errors.Is(err, io.EOF) {
		r.err = err
	}
	return n, err
}

// isUnusable returns true for a status with which bunny.net's API never
// answers: every 3xx, and 1xx. The only 1xx that http.Client returns is 101
// (Switching Protocols). Its body is the open connection, which no deadline
// ends.
func isUnusable(statusCode int) bool {
	return statusCode < 200 || (statusCode >= 300 && statusCode < 400)
}

// request is one call of a bunny.net endpoint, see Client.do.
type request struct {
	method, path string
	query        url.Values

	// The body: json is encoded, raw is sent as it is with contentType, if
	// any. Without both the request has no body.
	json        any
	raw         io.Reader
	contentType string

	// into is for a list or zone: the value that gets the JSON of a successful
	// answer, see readInto. The answer then has no body. few says that it needs
	// little memory for an answer of any size.
	into any
	few  bool

	// action is what the log says when the request cannot be sent: "failed to
	// <action>". With it, errors about encoding or creating the request and
	// about reading the answer get such a text in front too ("failed to read
	// response"). Without it, no error of do gets one.
	action string
	// plain404 is for an endpoint without a zone: a 404 is an error like any
	// other, with bunny.net's own text, not ErrNotFound.
	plain404 bool
}

// answer is an answer with a status that the caller of Client.do expects.
type answer struct {
	statusCode int
	header     http.Header
	body       []byte
}

// do sends a request once and reads the whole answer. Any status that is not
// in success gives an error, see readBody and parseError.
func (c *Client) do(ctx context.Context, r request, success ...int) (*answer, error) {
	failed := func(action string, err error) error {
		if r.action == "" {
			return err
		}
		return fmt.Errorf("failed to %s: %w", action, err)
	}

	body, contentType := r.raw, r.contentType
	if r.json != nil {
		encoded, err := json.Marshal(r.json)
		if err != nil {
			return nil, failed("marshal request", err)
		}
		body, contentType = bytes.NewReader(encoded), "application/json"
	}
	endpoint := c.baseURL + r.path
	if len(r.query) > 0 {
		endpoint += "?" + r.query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, r.method, endpoint, body)
	if err != nil {
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			urlErr.URL = r.path // without BUNNY_API_URL, which can have a password
		}
		return nil, failed("create request", err)
	}
	req.Header.Set("AccessKey", c.apiKey)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			urlErr.URL = urlForLog(req)
		}
		return nil, failed(r.action, err)
	}
	defer func() {
		//nolint:errcheck
		resp.Body.Close()
	}()
	if r.into != nil && slices.Contains(success, resp.StatusCode) {
		if err := c.readInto(req, resp, r.into, r.few); err != nil {
			return nil, failed("read response", err)
		}
		return &answer{statusCode: resp.StatusCode, header: resp.Header}, nil
	}
	respBody, err := readBody(req, resp)
	if err != nil {
		return nil, failed("read response", err)
	}

	switch {
	case slices.Contains(success, resp.StatusCode):
		return &answer{resp.StatusCode, resp.Header, respBody}, nil
	case resp.StatusCode == http.StatusNotFound && !r.plain404:
		return nil, ErrNotFound
	}
	return nil, c.errorWithoutKey(parseError(resp.StatusCode, respBody))
}

// errorWithoutKey removes the key from all texts of bunny.net in an error of
// parseError. They end up in the log and, for most 4xx, in the answer to the
// client. This is only an extra safety measure, in case something between the
// proxy and bunny.net repeats the request in its answer.
func (c *Client) errorWithoutKey(err error) error {
	if apiErr, ok := errors.AsType[*APIError](err); ok {
		apiErr.ErrorKey = c.withoutKey(apiErr.ErrorKey)
		apiErr.Field = c.withoutKey(apiErr.Field)
		apiErr.Message = c.withoutKey(apiErr.Message)
	} else if unexpected, ok := errors.AsType[*UnexpectedStatusError](err); ok {
		unexpected.ErrorKey = c.withoutKey(unexpected.ErrorKey)
	}
	return err
}

// minKey is the length from which withoutKey replaces a key. bunny.net's are
// longer; replacing a short one from a test would damage normal texts.
const minKey = 16

// withoutKey replaces the client's own key in text by [REDACTED], in capitals
// or small letters. Use it for a text of bunny.net that is passed on and is
// not the owner's data, such as the value of a record or a zone file.
func (c *Client) withoutKey(text string) string {
	key := strings.TrimSpace(c.apiKey) // as net/http sends it
	if len(key) < minKey {
		return text
	}
	// The conversion to runes replaces bytes that are not UTF-8, which a
	// regular expression cannot have.
	pattern := regexp.MustCompile("(?i)" + regexp.QuoteMeta(string([]rune(key))))
	return pattern.ReplaceAllLiteralString(text, "[REDACTED]")
}

// parseError parses API error responses and returns an appropriate error.
func parseError(statusCode int, body []byte) error {
	switch statusCode {
	case http.StatusUnauthorized:
		return ErrUnauthorized
	case http.StatusForbidden:
		// Always an *APIError, which matches ErrForbidden. Without a
		// structured body it has no error key and message.
		var apiErr APIError
		if err := json.Unmarshal(body, &apiErr); err != nil {
			apiErr = APIError{}
		}
		apiErr.StatusCode = statusCode
		return &apiErr
	case http.StatusInternalServerError, http.StatusServiceUnavailable:
		// Try to parse as structured error
		var apiErr APIError
		if err := json.Unmarshal(body, &apiErr); err == nil && apiErr.Message != "" {
			apiErr.StatusCode = statusCode
			return &apiErr
		}
		// Fall back to a server error without details
		return &ServerError{StatusCode: statusCode}
	default:
		// Try to parse as structured error
		var apiErr APIError
		if err := json.Unmarshal(body, &apiErr); err != nil {
			apiErr = APIError{}
		}
		if apiErr.Message != "" {
			apiErr.StatusCode = statusCode
			return &apiErr
		}
		// Fall back to an error with only the status and the key, if any
		if statusCode >= 500 {
			return &ServerError{StatusCode: statusCode}
		}
		return &UnexpectedStatusError{StatusCode: statusCode, ErrorKey: apiErr.ErrorKey}
	}
}

// decoded turns the result of Client.do into the value in its JSON body.
func decoded[T any](a *answer, err error) (*T, error) {
	if err != nil {
		return nil, err
	}
	var v T
	if err := decodeAnswer(a.statusCode, a.body, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

// get sends a request for a list or zone.
func get[T any](ctx context.Context, c *Client, r request) (*T, error) {
	v := new(T)
	r.method, r.into = http.MethodGet, v
	if _, err := c.do(ctx, r, http.StatusOK); err != nil {
		return nil, err
	}
	return v, nil
}

// listQuery returns the query parameters that the lists of zones and records
// share. It leaves out what is not given.
func listQuery(page, perPage int, search string) url.Values {
	query := url.Values{}
	if page > 0 {
		query.Set("page", strconv.Itoa(page))
	}
	if perPage > 0 {
		query.Set("perPage", strconv.Itoa(perPage))
	}
	if search != "" {
		query.Set("search", search)
	}
	return query
}

// ListZones retrieves all DNS zones, optionally filtered.
// Returns the full paginated response.
func (c *Client) ListZones(ctx context.Context, opts *ListZonesOptions) (*ListZonesResponse, error) {
	if opts == nil {
		opts = &ListZonesOptions{}
	}
	return get[ListZonesResponse](ctx, c, request{
		path:     "/dnszone",
		query:    listQuery(opts.Page, opts.PerPage, opts.Search),
		plain404: true,
	})
}

// ListRecords retrieves one page of a zone's DNS records with bunny.net's
// GET /dnszone/{zoneId}/records, optionally filtered by type and search text.
func (c *Client) ListRecords(ctx context.Context, zoneID int64, opts *ListRecordsOptions) (*ListRecordsResponse, error) {
	if opts == nil {
		opts = &ListRecordsOptions{}
	}
	query := listQuery(opts.Page, opts.PerPage, opts.Search)
	if opts.Type != nil {
		query.Set("type", strconv.Itoa(*opts.Type))
	}
	return get[ListRecordsResponse](ctx, c, request{
		path:  fmt.Sprintf("/dnszone/%d/records", zoneID),
		query: query,
	})
}

// GetZone retrieves a single DNS zone by ID, including all its records.
func (c *Client) GetZone(ctx context.Context, id int64) (*Zone, error) {
	return get[Zone](ctx, c, request{path: fmt.Sprintf("/dnszone/%d", id)})
}

// GetZoneKeeping is GetZone for a caller that needs only some of the records:
// those for which keep returns true, which may also change them. The others are
// never in memory together. nil keeps all. few says that it keeps almost none: then
// it needs little memory for a zone of any size, and does not call the functions of
// WithLargeAnswers.
func (c *Client) GetZoneKeeping(ctx context.Context, id int64, keep func(*Record) bool, few bool) (*Zone, error) {
	if keep == nil {
		return c.GetZone(ctx, id)
	}
	zone := new(Zone)
	_, err := c.do(ctx, request{
		method: http.MethodGet,
		path:   fmt.Sprintf("/dnszone/%d", id),
		into:   &zoneKeeping{zone, recordsKeeping{&zone.Records, keep}},
		few:    few,
	}, http.StatusOK)
	if err != nil {
		return nil, err
	}
	return zone, nil
}

// AddRecord adds a new DNS record to a zone.
func (c *Client) AddRecord(ctx context.Context, zoneID int64, req *AddRecordRequest) (*Record, error) {
	return decoded[Record](c.do(ctx, request{
		method: http.MethodPut,
		path:   fmt.Sprintf("/dnszone/%d/records", zoneID),
		json:   req,
	}, http.StatusCreated))
}

// UpdateRecord updates an existing DNS record in a zone. The spec has the
// record's ID in the body too; only the one in the path is sent, and the real
// API accepts that. The real API answers 204 without a body; the result is
// then nil.
func (c *Client) UpdateRecord(ctx context.Context, zoneID, recordID int64, req *AddRecordRequest) (*Record, error) {
	a, err := c.do(ctx, request{
		method: http.MethodPost,
		path:   fmt.Sprintf("/dnszone/%d/records/%d", zoneID, recordID),
		json:   req,
	}, http.StatusOK, http.StatusNoContent)
	if err == nil && a.statusCode == http.StatusNoContent {
		return nil, nil
	}
	return decoded[Record](a, err)
}

// DeleteRecord removes a DNS record from the specified zone.
func (c *Client) DeleteRecord(ctx context.Context, zoneID, recordID int64) error {
	_, err := c.do(ctx, request{
		method: http.MethodDelete,
		path:   fmt.Sprintf("/dnszone/%d/records/%d", zoneID, recordID),
	}, http.StatusNoContent)
	return err
}

// CreateZone creates a new DNS zone.
// POST /dnszone
func (c *Client) CreateZone(ctx context.Context, domain string) (*Zone, error) {
	return decoded[Zone](c.do(ctx, request{
		method:   http.MethodPost,
		path:     "/dnszone",
		json:     CreateZoneRequest{Domain: domain},
		plain404: true,
	}, http.StatusCreated))
}

// DeleteZone deletes a DNS zone by ID.
// DELETE /dnszone/{id}
func (c *Client) DeleteZone(ctx context.Context, id int64) error {
	_, err := c.do(ctx, request{
		method: http.MethodDelete,
		path:   fmt.Sprintf("/dnszone/%d", id),
	}, http.StatusNoContent)
	return err
}

// UpdateZone updates zone-level settings.
func (c *Client) UpdateZone(ctx context.Context, id int64, req *UpdateZoneRequest) (*Zone, error) {
	return decoded[Zone](c.do(ctx, request{
		method: http.MethodPost,
		path:   fmt.Sprintf("/dnszone/%d", id),
		json:   req,
		action: "update zone",
	}, http.StatusOK))
}

// CheckZoneAvailability checks if a domain name is available to be added as a DNS zone.
func (c *Client) CheckZoneAvailability(ctx context.Context, name string) (*CheckAvailabilityResponse, error) {
	return decoded[CheckAvailabilityResponse](c.do(ctx, request{
		method:   http.MethodPost,
		path:     "/dnszone/checkavailability",
		json:     CheckAvailabilityRequest{Name: name},
		action:   "check availability",
		plain404: true,
	}, http.StatusOK))
}

// ImportRecords imports DNS records from BIND zone file format.
// The body is forwarded as-is to the bunny.net API.
func (c *Client) ImportRecords(ctx context.Context, zoneID int64, body io.Reader, contentType string) (*ImportRecordsResponse, error) {
	return decoded[ImportRecordsResponse](c.do(ctx, request{
		method:      http.MethodPost,
		path:        fmt.Sprintf("/dnszone/%d/import", zoneID),
		raw:         body,
		contentType: contentType,
		action:      "import records",
	}, http.StatusOK))
}

// ExportRecords exports DNS records in BIND zone file format.
func (c *Client) ExportRecords(ctx context.Context, zoneID int64) (*ExportRecordsResponse, error) {
	a, err := c.do(ctx, request{
		method: http.MethodGet,
		path:   fmt.Sprintf("/dnszone/%d/export", zoneID),
		action: "export records",
	}, http.StatusOK)
	if err != nil {
		return nil, err
	}
	return &ExportRecordsResponse{ZoneFile: a.body, ContentDisposition: a.header.Get("Content-Disposition")}, nil
}

// EnableDNSSEC enables DNSSEC for a DNS zone.
func (c *Client) EnableDNSSEC(ctx context.Context, zoneID int64) (*DNSSECResponse, error) {
	return decoded[DNSSECResponse](c.do(ctx, request{
		method: http.MethodPost,
		path:   fmt.Sprintf("/dnszone/%d/dnssec", zoneID),
		action: "enable DNSSEC",
	}, http.StatusOK))
}

// DisableDNSSEC disables DNSSEC for a DNS zone.
func (c *Client) DisableDNSSEC(ctx context.Context, zoneID int64) (*DNSSECResponse, error) {
	return decoded[DNSSECResponse](c.do(ctx, request{
		method: http.MethodDelete,
		path:   fmt.Sprintf("/dnszone/%d/dnssec", zoneID),
		action: "disable DNSSEC",
	}, http.StatusOK))
}

// IssueCertificate triggers issuance of a wildcard SSL certificate for a zone.
func (c *Client) IssueCertificate(ctx context.Context, zoneID int64, domain string) error {
	_, err := c.do(ctx, request{
		method: http.MethodPost,
		path:   fmt.Sprintf("/dnszone/%d/certificate/issue", zoneID),
		json: struct {
			Domain string `json:"Domain"`
		}{domain},
		action: "issue certificate",
	}, http.StatusOK)
	return err
}

// GetZoneStatistics retrieves DNS query statistics for a zone.
func (c *Client) GetZoneStatistics(ctx context.Context, zoneID int64, dateFrom, dateTo string) (*ZoneStatisticsResponse, error) {
	query := url.Values{}
	if dateFrom != "" {
		query.Set("dateFrom", dateFrom)
	}
	if dateTo != "" {
		query.Set("dateTo", dateTo)
	}
	return decoded[ZoneStatisticsResponse](c.do(ctx, request{
		method: http.MethodGet,
		path:   fmt.Sprintf("/dnszone/%d/statistics", zoneID),
		query:  query,
		action: "get statistics",
	}, http.StatusOK))
}

// TriggerDNSScan starts a DNS record scan of a zone or a domain.
func (c *Client) TriggerDNSScan(ctx context.Context, req *DNSScanRequest) (*DNSScanTriggerResponse, error) {
	return decoded[DNSScanTriggerResponse](c.do(ctx, request{
		method: http.MethodPost,
		path:   "/dnszone/records/scan",
		json:   req,
		action: "trigger DNS scan",
	}, http.StatusOK))
}

// GetDNSScanResult retrieves the latest DNS record scan result.
func (c *Client) GetDNSScanResult(ctx context.Context, zoneID int64) (*DNSScanResult, error) {
	result, err := decoded[DNSScanResult](c.do(ctx, request{
		method: http.MethodGet,
		path:   fmt.Sprintf("/dnszone/%d/records/scan", zoneID),
		action: "get scan result",
	}, http.StatusOK))
	if err == nil && result.Error != nil {
		*result.Error = c.withoutKey(*result.Error)
	}
	return result, err
}
