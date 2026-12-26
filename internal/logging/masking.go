// Package logging provides utilities for secure logging with data masking.
package logging

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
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

// environmentVariables are the names of a record's environment variables:
// bunny.net's spelling, and the correct one.
var environmentVariables = []string{"EnviromentalVariables", "EnvironmentalVariables"}

// maxNameLiteral is the longest way to write such a name in JSON: every
// character as \u0045.
const maxNameLiteral = len(`\u0045`)*len("EnvironmentalVariables") + len(`""`)

// MaskEnvironmentVariables redacts the environment variables of Script records
// in a DNS API body: they are settings of an edge script and can be secrets.
// It works on the text, so that the rest of the body is logged as it was sent,
// also when it is cut off or not valid JSON. The name counts as in Go's JSON
// decoder: in upper or lower case, and with escaped characters. The value is
// redacted whatever it is, except null and an empty list. A name that ends in
// this name after an escaped quote is redacted too: rather that, than missing
// one in a body that is not valid JSON.
func MaskEnvironmentVariables(body []byte) []byte {
	var out []byte
	done := 0 // body[:done] is in out
	for i := 0; i < len(body); i++ {
		if body[i] != '"' {
			continue
		}
		start := environmentVariablesValue(body, i)
		if start < 0 {
			continue
		}
		end := skipJSONValue(body, start)
		switch value := string(bytes.TrimSpace(body[start:end])); {
		case value == "null", value == "", strings.HasPrefix(value, "[") && strings.Trim(value, "[] \t\r\n") == "":
		default:
			out = append(append(out, body[done:start]...), `"`+redacted+`"`...)
			done = end
		}
		i = max(i, end-1)
	}
	if done == 0 {
		return body
	}
	return append(out, body[done:]...)
}

// environmentVariablesValue returns where the value of the environment
// variables starts if their name starts at body[i], or else -1.
func environmentVariablesValue(body []byte, i int) int {
	if i+1 == len(body) || strings.IndexByte(`eE\`, body[i+1]) < 0 {
		return -1 // the usual case, without decoding
	}
	length := bytes.IndexByte(body[i+1:min(len(body), i+maxNameLiteral)], '"')
	if length < 0 {
		return -1
	}
	end := i + 1 + length + 1
	var name string
	if json.Unmarshal(body[i:end], &name) != nil ||
		!slices.ContainsFunc(environmentVariables, func(s string) bool { return strings.EqualFold(s, name) }) {
		return -1
	}
	end = skipSpace(body, end)
	if end == len(body) || body[end] != ':' {
		return -1
	}
	return skipSpace(body, end+1)
}

func skipSpace(body []byte, i int) int {
	for i < len(body) && strings.IndexByte(" \t\r\n", body[i]) >= 0 {
		i++
	}
	return i
}

// skipJSONValue returns the end of the JSON value that starts at body[i]. If
// the value does not end, or is not valid, that is rather too late than too
// early: a bracket that does not fit does not count.
func skipJSONValue(body []byte, i int) int {
	var open []byte // the closing brackets that are still to come
	for i < len(body) {
		switch c := body[i]; c {
		case '"':
			for i++; i < len(body) && body[i] != '"'; i++ {
				if body[i] == '\\' {
					i++
				}
			}
		case '[':
			open = append(open, ']')
		case '{':
			open = append(open, '}')
		case ']', '}':
			if len(open) == 0 {
				return i // of the object around the value
			}
			if c == open[len(open)-1] {
				open = open[:len(open)-1]
			}
		case ',':
			if len(open) == 0 {
				return i
			}
		default:
			i++
			continue
		}
		i++
		if len(open) == 0 {
			return min(i, len(body))
		}
	}
	return len(body)
}

// FormatBinaryData formats binary data for logging.
// Returns a human-readable size indicator.
func FormatBinaryData(data []byte) string {
	size := len(data)
	return fmt.Sprintf("[BINARY: %d bytes]", size)
}
