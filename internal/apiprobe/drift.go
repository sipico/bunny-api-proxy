package apiprobe

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// dnsPathPrefix selects the part of bunny.net's API this project uses.
const dnsPathPrefix = "/dnszone"

// apiKeyPathPrefix selects bunny.net's API key management. The proxy does not
// call it, but new or removed endpoints there (such as the scoped API keys
// added in November 2026) change what the proxy is for, so they are reported.
const apiKeyPathPrefix = "/apikey"

var httpMethods = []string{"get", "put", "post", "delete", "patch"}

// SpecDrift lists what changed in the DNS part of the API between two
// OpenAPI documents: paths, operations, parameters, request bodies,
// response codes, security requirements, summaries and descriptions, the
// security schemes, and every schema those operations use (directly or
// through $ref). It also lists new and removed API key management paths.
// Descriptions and examples inside schemas are ignored: they change often and
// say nothing about behaviour. An operation's description is not ignored:
// bunny.net uses it to name the scoped API key permission the call needs.
func SpecDrift(oldSpec, newSpec []byte) ([]string, error) {
	var o, n map[string]any
	if err := json.Unmarshal(oldSpec, &o); err != nil {
		return nil, fmt.Errorf("parse old spec: %w", err)
	}
	if err := json.Unmarshal(newSpec, &n); err != nil {
		return nil, fmt.Errorf("parse new spec: %w", err)
	}
	op, np := dnsPaths(o), dnsPaths(n)
	var out []string

	oa, na := pathsWithPrefix(o, apiKeyPathPrefix), pathsWithPrefix(n, apiKeyPathPrefix)
	for _, p := range sortedKeys(na) {
		if _, ok := oa[p]; !ok {
			out = append(out, fmt.Sprintf("new path %s (%s)", p, strings.Join(methodsOf(na[p]), ", ")))
		}
	}
	for _, p := range sortedKeys(oa) {
		if _, ok := na[p]; !ok {
			out = append(out, "removed path "+p)
		}
	}

	for _, p := range sortedKeys(np) {
		if _, ok := op[p]; !ok {
			out = append(out, fmt.Sprintf("new path %s (%s)", p, strings.Join(methodsOf(np[p]), ", ")))
		}
	}
	for _, p := range sortedKeys(op) {
		if _, ok := np[p]; !ok {
			out = append(out, fmt.Sprintf("removed path %s", p))
		}
	}
	for _, p := range sortedKeys(np) {
		oldPath, ok := op[p]
		if !ok {
			continue
		}
		newPath := np[p]
		for _, m := range httpMethods {
			oldOp, inOld := oldPath[m].(map[string]any)
			newOp, inNew := newPath[m].(map[string]any)
			label := strings.ToUpper(m) + " " + p
			switch {
			case inNew && !inOld:
				out = append(out, "new operation "+label)
			case inOld && !inNew:
				out = append(out, "removed operation "+label)
			case inOld && inNew:
				out = append(out, operationDrift(label, oldOp, newOp)...)
				if a, b := securityOf(oldOp, o), securityOf(newOp, n); a != b {
					out = append(out, fmt.Sprintf("%s: security %s -> %s", label, a, b))
				}
			}
		}
	}

	oldSchemas, newSchemas := schemasOf(o), schemasOf(n)
	used := schemaClosure(np, newSchemas)
	for name := range schemaClosure(op, oldSchemas) {
		used[name] = true
	}
	for _, name := range sortedKeys(used) {
		oldS, inOld := oldSchemas[name].(map[string]any)
		newS, inNew := newSchemas[name].(map[string]any)
		switch {
		case inNew && !inOld:
			out = append(out, "new schema "+name)
		case inOld && !inNew:
			out = append(out, "removed schema "+name)
		case inOld && inNew:
			out = append(out, schemaDrift(name, oldS, newS)...)
		}
	}
	return append(out, securitySchemeDrift(o, n)...), nil
}

// securitySchemeDrift lists added, removed and changed security schemes.
// Only a scheme's description changing is not reported.
func securitySchemeDrift(o, n map[string]any) []string {
	var out []string
	os, ns := securitySchemesOf(o), securitySchemesOf(n)
	for _, name := range sortedKeys(ns) {
		if _, ok := os[name]; !ok {
			out = append(out, "new security scheme "+name)
		}
	}
	for _, name := range sortedKeys(os) {
		if _, ok := ns[name]; !ok {
			out = append(out, "removed security scheme "+name)
		}
	}
	for _, name := range sortedKeys(ns) {
		if ov, ok := os[name]; ok && !reflect.DeepEqual(shape(ov), shape(ns[name])) {
			out = append(out, fmt.Sprintf("security scheme %s changed: %s -> %s", name, compact(shape(ov)), compact(shape(ns[name]))))
		}
	}
	return out
}

// securityOf returns the security requirement that applies to an operation,
// as text: alternatives separated by " | ", schemes required together by
// " + ". An operation without its own "security" uses the document's; an
// empty list means no authentication, shown as "(none)".
func securityOf(op, spec map[string]any) string {
	sec, ok := op["security"]
	if !ok {
		sec = spec["security"]
	}
	reqs, _ := sec.([]any) //nolint:errcheck // missing means no requirement
	alts := make([]string, 0, len(reqs))
	for _, r := range reqs {
		names := sortedKeys(asMap(r))
		if len(names) == 0 {
			names = []string{"(anonymous)"}
		}
		alts = append(alts, strings.Join(names, " + "))
	}
	if len(alts) == 0 {
		return "(none)"
	}
	return "[" + strings.Join(alts, " | ") + "]"
}

// textDrift reports a changed operation summary or description, with the new
// text on one line so the report shows what bunny.net now says.
func textDrift(label, key string, o, n map[string]any) []string {
	a, _ := o[key].(string) //nolint:errcheck // missing means empty
	b, _ := n[key].(string) //nolint:errcheck // missing means empty
	a, b = strings.Join(strings.Fields(a), " "), strings.Join(strings.Fields(b), " ")
	switch {
	case a == b:
		return nil
	case b == "":
		return []string{fmt.Sprintf("%s: %s removed", label, key)}
	}
	if r := []rune(b); len(r) > 200 {
		b = string(r[:200]) + "…"
	}
	return []string{fmt.Sprintf("%s: %s changed: %s", label, key, b)}
}

func operationDrift(label string, o, n map[string]any) []string {
	var out []string
	if a, b := paramNames(o), paramNames(n); !reflect.DeepEqual(a, b) {
		out = append(out, fmt.Sprintf("%s: query/path parameters %v -> %v", label, a, b))
	}
	if a, b := sortedKeys(asMap(o["responses"])), sortedKeys(asMap(n["responses"])); !reflect.DeepEqual(a, b) {
		out = append(out, fmt.Sprintf("%s: response codes %v -> %v", label, a, b))
	}
	if a, b := sortedKeys(asMap(asMap(o["requestBody"])["content"])), sortedKeys(asMap(asMap(n["requestBody"])["content"])); !reflect.DeepEqual(a, b) {
		out = append(out, fmt.Sprintf("%s: request content types %v -> %v", label, a, b))
	}
	out = append(out, textDrift(label, "summary", o, n)...)
	return append(out, textDrift(label, "description", o, n)...)
}

func schemaDrift(name string, o, n map[string]any) []string {
	var out []string
	op, np := asMap(o["properties"]), asMap(n["properties"])
	for _, k := range sortedKeys(np) {
		if _, ok := op[k]; !ok {
			out = append(out, fmt.Sprintf("schema %s: new field %s", name, k))
		}
	}
	for _, k := range sortedKeys(op) {
		if _, ok := np[k]; !ok {
			out = append(out, fmt.Sprintf("schema %s: removed field %s", name, k))
		}
	}
	for _, k := range sortedKeys(np) {
		if ov, ok := op[k]; ok && !reflect.DeepEqual(shape(ov), shape(np[k])) {
			out = append(out, fmt.Sprintf("schema %s: field %s changed: %s -> %s", name, k, compact(shape(ov)), compact(shape(np[k]))))
		}
	}
	for _, key := range []string{"type", "enum", "x-enumNames", "required", "additionalProperties"} {
		if !reflect.DeepEqual(o[key], n[key]) {
			out = append(out, fmt.Sprintf("schema %s: %s %s -> %s", name, key, compact(o[key]), compact(n[key])))
		}
	}
	return out
}

// shape drops documentation-only keys so wording changes are not reported.
func shape(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, val := range t {
			if k == "description" || k == "example" || k == "examples" || k == "title" {
				continue
			}
			out[k] = shape(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i := range t {
			out[i] = shape(t[i])
		}
		return out
	default:
		return v
	}
}

func compact(v any) string {
	if v == nil {
		return "(none)"
	}
	b, _ := json.Marshal(v) //nolint:errcheck // values came from json.Unmarshal
	s := string(b)
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

func dnsPaths(spec map[string]any) map[string]map[string]any {
	return pathsWithPrefix(spec, dnsPathPrefix)
}

func pathsWithPrefix(spec map[string]any, prefix string) map[string]map[string]any {
	out := map[string]map[string]any{}
	for p, v := range asMap(spec["paths"]) {
		if strings.HasPrefix(strings.ToLower(p), prefix) {
			out[p] = asMap(v)
		}
	}
	return out
}

func securitySchemesOf(spec map[string]any) map[string]any {
	return asMap(asMap(spec["components"])["securitySchemes"])
}

func schemasOf(spec map[string]any) map[string]any {
	return asMap(asMap(spec["components"])["schemas"])
}

// schemaClosure returns every schema reachable from the given paths.
func schemaClosure(paths map[string]map[string]any, schemas map[string]any) map[string]bool {
	seen := map[string]bool{}
	var todo []string
	for _, p := range paths {
		todo = append(todo, refsIn(p)...)
	}
	for len(todo) > 0 {
		name := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if seen[name] {
			continue
		}
		seen[name] = true
		todo = append(todo, refsIn(schemas[name])...)
	}
	return seen
}

func refsIn(v any) []string {
	var out []string
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if s, ok := val.(string); ok && k == "$ref" {
				out = append(out, s[strings.LastIndex(s, "/")+1:])
				continue
			}
			out = append(out, refsIn(val)...)
		}
	case []any:
		for _, val := range t {
			out = append(out, refsIn(val)...)
		}
	}
	return out
}

func paramNames(op map[string]any) []string {
	params, _ := op["parameters"].([]any) //nolint:errcheck // missing means no parameters
	out := make([]string, 0, len(params))
	for _, p := range params {
		m := asMap(p)
		out = append(out, fmt.Sprintf("%v:%v", m["in"], m["name"]))
	}
	sort.Strings(out)
	return out
}

func methodsOf(path map[string]any) []string {
	var out []string
	for _, m := range httpMethods {
		if _, ok := path[m]; ok {
			out = append(out, strings.ToUpper(m))
		}
	}
	return out
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any) //nolint:errcheck // a missing or non-object value is an empty map
	return m
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
