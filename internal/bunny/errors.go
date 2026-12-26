// Package bunny provides types and error handling for the bunny.net API client.
package bunny

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// APIError represents a structured error from the bunny.net API.
type APIError struct {
	StatusCode int
	ErrorKey   string
	Field      string
	Message    string
}

// Error implements the error interface for APIError. It leaves out Message:
// errors are logged, and bunny.net or a gateway can repeat the request in it,
// with the API key and the values of a record.
func (e *APIError) Error() string {
	if e.Field != "" {
		return fmt.Sprintf("bunny: %s (status %d, field: %s)", e.ErrorKey, e.StatusCode, e.Field)
	}
	return fmt.Sprintf("bunny: %s (status %d)", e.ErrorKey, e.StatusCode)
}

// Is makes every 403 answer match ErrForbidden.
func (e *APIError) Is(target error) bool {
	return target == ErrForbidden && e.StatusCode == http.StatusForbidden
}

// ServerError is a 5xx answer from bunny.net without a structured error
// body (for example an HTML page from a gateway). A 5xx with a structured
// body is an *APIError with that StatusCode.
type ServerError struct {
	StatusCode int
}

// Error implements the error interface for ServerError.
func (e *ServerError) Error() string {
	return fmt.Sprintf("bunny: server error (status %d)", e.StatusCode)
}

// UnusableStatusError is an answer with a 1xx or 3xx status. The Client does
// not follow redirects.
type UnusableStatusError struct {
	StatusCode int
}

// Error implements the error interface for UnusableStatusError.
func (e *UnusableStatusError) Error() string {
	return fmt.Sprintf("bunny: unexpected status %d", e.StatusCode)
}

// TooLargeError is an answer with more than MaxResponseSize bytes.
type TooLargeError struct {
	StatusCode int
}

// Error implements the error interface for TooLargeError.
func (e *TooLargeError) Error() string {
	return fmt.Sprintf("bunny: answer larger than %d bytes (status %d)", MaxResponseSize, e.StatusCode)
}

// RateLimitError is a 429 answer: bunny.net did not carry out the request,
// because there were too many.
type RateLimitError struct {
	RetryAfter string // a valid Retry-After value, or empty
}

// Error implements the error interface for RateLimitError.
func (e *RateLimitError) Error() string {
	return "bunny: too many requests (status 429)"
}

// maxRetryAfter is the longest wait that checkedRetryAfter believes.
const maxRetryAfter = 24 * time.Hour

// checkedRetryAfter returns the value of a Retry-After header, written anew
// from what was read: a number of seconds or an HTTP date. It returns an empty
// text for anything else, and for more than maxRetryAfter.
func checkedRetryAfter(value string) string {
	if seconds, err := strconv.ParseUint(value, 10, 32); err == nil { // digits only
		if seconds > uint64(maxRetryAfter/time.Second) {
			return ""
		}
		return strconv.FormatUint(seconds, 10)
	}
	date, err := http.ParseTime(value)
	if err != nil || time.Until(date) > maxRetryAfter {
		return ""
	}
	return date.UTC().Format(http.TimeFormat)
}

// UnexpectedStatusError is an answer without an error message whose status
// the Client does not expect. A 5xx is a *ServerError.
type UnexpectedStatusError struct {
	StatusCode int
	ErrorKey   string // as bunny.net sent it, often empty
}

// Error implements the error interface for UnexpectedStatusError.
func (e *UnexpectedStatusError) Error() string {
	return fmt.Sprintf("bunny: request failed (status %d)", e.StatusCode)
}

// UnreadableAnswerError is an answer with a success status whose body is not
// the JSON that the endpoint should send. A change was probably applied.
type UnreadableAnswerError struct {
	StatusCode int
	Err        error // for the log
}

// Error implements the error interface for UnreadableAnswerError.
func (e *UnreadableAnswerError) Error() string {
	return fmt.Sprintf("bunny: cannot read the answer (status %d): %v", e.StatusCode, e.Err)
}

// Sentinel errors for common API error cases.
var (
	ErrUnauthorized = errors.New("bunny: unauthorized (invalid API key)")
	ErrNotFound     = errors.New("bunny: resource not found")
	// ErrForbidden matches (errors.Is) every 403 from bunny.net: the API key is
	// valid, but lacks a permission or zone, or may not be used from this IP
	// address. The error itself is an *APIError with bunny.net's own text.
	ErrForbidden = errors.New("bunny: forbidden (the API key is not allowed to do this)")
)

// IsKeyRefusal reports bunny.net's own refusal of a scoped API key: it lacks
// the permission or the zone. A 403 without this error key comes from
// something else, such as a gateway, and says nothing about the zone.
func IsKeyRefusal(err error) bool {
	var apiErr *APIError
	return errors.Is(err, ErrForbidden) && errors.As(err, &apiErr) &&
		strings.EqualFold(apiErr.ErrorKey, "scopedApiKey.forbidden")
}
