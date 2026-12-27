package auth

import (
	"errors"
	"strings"
	"testing"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

func limitedTo(names ...string) *KeyInfo {
	if names == nil {
		names = []string{}
	}
	return &KeyInfo{Permissions: []*storage.Permission{{ZoneID: 1, RecordTypes: []string{"TXT"}, RecordNames: names,
		AllowedActions: []string{"add_record", "update_record"}}}}
}

func TestValidateRecordNames(t *testing.T) {
	t.Parallel()
	label := strings.Repeat("a", 63)
	valid := []string{"_acme-challenge", "_acme-challenge.*", "_ACME-Challenge.WWW", "@", "*", "*.dev", "*.a.dev", "www", "a.b.c", "0", "-", "xn--bcher-kva",
		label, label + "." + label, label + ".*", strings.TrimSuffix(strings.Repeat(label[1:]+".", 4), "."),
		"az", "AZ", "09", strings.Repeat("abc.", 63) + "a"} // the ends of the ranges, and 253 characters
	if invalid, problem := ValidateRecordNames(valid); problem != "" {
		t.Errorf("%q is refused: %s", invalid, problem)
	}
	if _, problem := ValidateRecordNames(nil); problem != "" {
		t.Errorf("no names: %s", problem)
	}
	for entry, want := range map[string]string{
		"": "empty", ".*": "after a name", "@.*": "after a name", "*.*": "after a name", "*.dev.*": "after a name",
		".": "dot", "a.": "dot", ".a": "dot", "a..b": "dot", "a..*": "dot", "@.": "dot",
		"a.*.b": "first part", "a*": "first part", "*a": "first part", "**": "first part", "a.*.*": "first part", "a.b*.*": "first part",
		" a": "letters", "a ": "letters", " ": "letters", "a\tb": "letters", "a\n": "letters", "a.@": "letters", "@@": "letters", "a/b": "letters",
		`a\.b`: "letters", "b\u00fccher": "letters", "\u212a": "letters", "a\u200b": "letters", "\xff": "letters", "a\x00": "letters", "^a$": "letters", "a,b": "letters",
		label + "a": "63", "x." + label + "a.*": "63", strings.Repeat("abc.", 64) + "a": "253",
	} {
		invalid, problem := ValidateRecordNames([]string{"www", entry, ""})
		if invalid != entry || !strings.Contains(problem, want) {
			t.Errorf("%q: %q %q, want a text with %q", entry, invalid, problem, want)
		}
	}
}

// TestRecordNames_Match: the entries against names, as an existing record and
// in a request.
func TestRecordNames_Match(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		entry      string
		yes, never []string
	}{
		{"_acme-challenge", []string{"_acme-challenge", "_ACME-CHALLENGE"},
			[]string{"", "@", "_acme-challenge.www", "www._acme-challenge", "_acme-challenges", "_acme-challeng", "_acme-challenge.", " _acme-challenge", "_acme-challenge\x00"}},
		{"_acme-challenge.*", []string{"_acme-challenge.www", "_acme-challenge.a.b", "_Acme-Challenge.WWW"},
			[]string{"", "@", "_acme-challenge", "_acme-challenge.", "_acme-challenge..a", "_acme-challenge.*", "_acme-challenge.*.a", "_acme-challengex.www", "x._acme-challenge.www", "*._acme-challenge", "_acme-challenge. ", "_acme-challenge.\u00fc"}},
		{"@", []string{"", "@"}, []string{"www", "*", ".", "@.", " ", "@.www"}},
		{"*", []string{"*"}, []string{"", "@", "www", "*.dev", "a.b", "**"}},
		{"*.dev", []string{"*.dev", "*.DEV"}, []string{"dev", "www.dev", "*", "*.www.dev", ".dev"}},
		{"k", []string{"K"}, []string{"\u212a"}},
		{"az09.*", []string{"az09.Z", "AZ09.z", "az09.9"}, nil},
		// Not possible through the API.
		{"", nil, []string{"", "@", "www"}},
		{".*", nil, []string{"", "@", "www", ".www", "*"}},
		{"*.*", nil, []string{"*", "*.dev", "www"}},
		{"@.*", nil, []string{"", "@", "www"}},
		{" www", nil, []string{"www", " www"}},
	} {
		check := func(name string, want bool) {
			t.Helper()
			keyInfo := limitedTo(tc.entry)
			if got := RecordRefusal(keyInfo, 1, &bunny.Record{Type: 3, Name: &name}) == ""; got != want {
				t.Errorf("limit %q, record %q: allowed %v, want %v", tc.entry, name, got, want)
			}
			for _, action := range []Action{ActionAddRecord, ActionUpdateRecord} {
				err := CheckPermission(keyInfo, &Request{Action: action, ZoneID: 1, RecordType: "TXT", RecordName: &name})
				if want && err != nil || !want && !errors.Is(err, ErrForbidden) {
					t.Errorf("limit %q, %s %q: %v, want allowed %v", tc.entry, action, name, err, want)
				}
			}
		}
		for _, name := range tc.yes {
			check(name, true)
		}
		for _, name := range tc.never {
			check(name, false)
		}
	}
}

// TestRecordNames_NoName: a new record without a name is for the zone itself.
// An update without one keeps the name. What null as the name of a record means
// is not known, so it is not allowed.
func TestRecordNames_NoName(t *testing.T) {
	t.Parallel()
	add := &Request{Action: ActionAddRecord, ZoneID: 1, RecordType: "TXT"}
	if err := CheckPermission(limitedTo("www"), add); !errors.Is(err, ErrForbidden) {
		t.Errorf("add without a name, limit www: %v, want ErrForbidden", err)
	}
	if err := CheckPermission(limitedTo("@"), add); err != nil {
		t.Errorf("add without a name, limit @: %v", err)
	}
	if err := CheckPermission(limitedTo("www"), &Request{Action: ActionUpdateRecord, ZoneID: 1, NoRecordType: true}); err != nil {
		t.Errorf("update without a name: %v; the handler checks the record", err)
	}
	if why := RecordRefusal(limitedTo("@"), 1, &bunny.Record{Type: 3}); why != "record name not permitted for this token" {
		t.Errorf("record without a name: %q, want it refused", why)
	}
}

// TestRecordRefusal_TypeAndName: both must be allowed.
func TestRecordRefusal_TypeAndName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		keyInfo *KeyInfo
		typ     int
		name    string
		want    string
	}{
		{limitedTo("www"), 3, "www", ""},
		{limitedTo("www"), 0, "www", "record type not permitted for this token"},
		{limitedTo("www"), 0, "dev", "record type not permitted for this token"},
		{limitedTo("www"), 3, "dev", "record name not permitted for this token"},
		{limitedTo("www", "dev"), 3, "dev", ""},
		{limitedTo(), 3, "www", "record name not permitted for this token"},
		{nil, 99, "\x00", ""}, // admin
	} {
		if got := RecordRefusal(tc.keyInfo, 1, &bunny.Record{Type: tc.typ, Name: &tc.name}); got != tc.want {
			t.Errorf("type %d, name %q: %q, want %q", tc.typ, tc.name, got, tc.want)
		}
	}
}

func TestNewNameAllowed(t *testing.T) {
	t.Parallel()
	names := limitedTo("a.*", "www", "com", "@")
	for _, tc := range []struct {
		keyInfo      *KeyInfo
		name, domain string
		want         bool
	}{
		{names, "a.b", "example.com", true},
		{names, "", "example.com", true},
		{names, "b", "example.com", false},
		{names, "a.example", "example.com", true},
		{names, "com", "example.com", true},
		{names, "a.example.com", "example.com", false},
		{names, "a.EXAMPLE.com", "Example.COM.", false},
		{names, "a.example.com.b", "example.com", false},
		{names, "a.xn--bcher-kva.de", "xn--bcher-kva.de", false},
		{names, "a.xn--bcher-kva", "example.com", true},
		// The domain in other letters: its punycode is not compared.
		{names, "a.xn--bcher-kva.de", "b\u00fccher.de", false},
		{names, "a.b", "b\u00fccher.de", true},
		{names, "a.b", "", false}, // no domain in the answer
		{limitedTo("example.com"), "example.com", "example.com", false},
		{nil, "a.example.com", "example.com", true}, // admin
		{&KeyInfo{}, "a.b", "example.com", false},   // no permission
		{&KeyInfo{Permissions: []*storage.Permission{{ZoneID: 1, RecordNames: []string{}}}}, "a.b", "example.com", false}, // empty list: no name
		{&KeyInfo{Permissions: []*storage.Permission{{ZoneID: 1}}}, "a.example.com", "example.com", true},
	} {
		if got := NewNameAllowed(tc.keyInfo, 1, &tc.name, tc.domain); got != tc.want {
			t.Errorf("%q in %q: %v, want %v", tc.name, tc.domain, got, tc.want)
		}
	}
	if !NewNameAllowed(names, 1, nil, "example.com") || NewNameAllowed(limitedTo("www"), 1, nil, "example.com") {
		t.Error("no name is the zone itself")
	}
}
