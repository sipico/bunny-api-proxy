// Package bunny provides types and error handling for the bunny.net API client.
package bunny

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// APIError represents a structured error from the bunny.net API.
type APIError struct {
	StatusCode int
	ErrorKey   string
	Field      string
	Message    string
}

// Error implements the error interface for APIError.
func (e *APIError) Error() string {
	if e.Field != "" {
		return fmt.Sprintf("bunny: %s (field: %s): %s", e.ErrorKey, e.Field, e.Message)
	}
	return fmt.Sprintf("bunny: %s: %s", e.ErrorKey, e.Message)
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
