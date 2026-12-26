// Package logging provides utilities for secure logging with data masking.
package logging

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// redacted replaces a secret in the log.
const redacted = "[REDACTED]"

// secretNames are parts of the names of headers and query parameters that
// hold a secret.
var secretNames = []string{"authorization", "cookie", "key", "password", "secret", "token"}

// MaskHeader returns the value of a header for the log: "[REDACTED]", without
// any part of the value, if the name says that it is a secret (see
// secretNames), or else the value itself.
func MaskHeader(name, value string) string {
	lowerName := strings.ToLower(name)
	if slices.ContainsFunc(secretNames, func(s string) bool { return strings.Contains(lowerName, s) }) {
		return redacted
	}
	return value
}

// MaskQuery redacts the values of parameters in a raw query by the same rule.
func MaskQuery(query string) string {
	params := strings.Split(query, "&")
	for i, param := range params {
		name, value, _ := strings.Cut(param, "=")
		if plain, err := url.QueryUnescape(name); err != nil || MaskHeader(plain, value) != value {
			params[i] = name + "=" + redacted
		}
	}
	return strings.Join(params, "&")
}

// MaskJSONBody redacts non-allowlisted fields in a JSON body.
// Uses an allowlist approach for security.
//
// If allowlist is nil, returns the body unchanged (everything allowed).
// If allowlist is non-nil, only fields in the allowlist are preserved.
// All other fields are replaced with "[REDACTED]".
//
// Returns the masked JSON as bytes, or the original if parsing fails.
func MaskJSONBody(body []byte, allowlist []string) []byte {
	// If allowlist is nil, return body unchanged
	if allowlist == nil {
		return body
	}

	// Empty body - return as is
	if len(body) == 0 {
		return body
	}

	// Parse JSON
	var data any
	if err := json.Unmarshal(body, &data); err != nil {
		// Parsing failed - return original
		return body
	}

	// Create allowlist map for O(1) lookup
	allowlistMap := make(map[string]bool)
	for _, field := range allowlist {
		allowlistMap[field] = true
	}

	// Process the data recursively
	masked := maskJSONValue(data, allowlistMap)

	// Re-serialize to JSON
	result, err := json.Marshal(masked)
	if err != nil {
		// Serialization failed - return original
		return body
	}

	return result
}

// maskJSONValue recursively masks JSON values based on allowlist
func maskJSONValue(value any, allowlist map[string]bool) any {
	switch v := value.(type) {
	case map[string]any:
		// Process object - always recurse, apply allowlist to each field
		result := make(map[string]any)
		for key, val := range v {
			if allowlist[key] {
				// Field is in allowlist - keep it, and recursively process its value
				result[key] = maskJSONValue(val, allowlist)
			} else {
				// Field not in allowlist
				switch val.(type) {
				case map[string]any, []any:
					// For objects/arrays: still recurse to process nested fields
					result[key] = maskJSONValue(val, allowlist)
				default:
					// For primitives: redact them
					result[key] = "[REDACTED]"
				}
			}
		}
		return result
	case []any:
		// Process array - keep structure, redact non-allowlisted fields
		result := make([]any, len(v))
		for i, item := range v {
			result[i] = maskJSONValue(item, allowlist)
		}
		return result
	default:
		// Primitive values - return unchanged
		return value
	}
}

// environmentVariables matches the EnviromentalVariables of a record (bunny.net's
// spelling, or the correct one) up to the end of the array, or of a body that was cut off.
var environmentVariables = regexp.MustCompile(
	`(?is)("Environ?mentalVariables"\s*:\s*)\[(?:[^\]"]|"(?:[^"\\]|\\.)*(?:"|\\?$))+(?:\]|$)`)

// MaskEnvironmentVariables redacts the environment variables of Script records
// in a DNS API body: they are settings of an edge script and can be secrets.
// It works on the text, so that the rest of the body is logged as it was sent,
// also when it is cut off.
func MaskEnvironmentVariables(body []byte) []byte {
	return environmentVariables.ReplaceAll(body, []byte(`${1}"[REDACTED]"`))
}

// FormatBinaryData formats binary data for logging.
// Returns a human-readable size indicator.
func FormatBinaryData(data []byte) string {
	size := len(data)
	return fmt.Sprintf("[BINARY: %d bytes]", size)
}
