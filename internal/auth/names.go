package auth

import (
	"slices"
	"strings"

	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// Record names (issue #537). A permission can be limited to names, written
// relative to the zone, as in bunny.net's Name:
//
//	_acme-challenge    exactly that name
//	_acme-challenge.*  every name that starts with "_acme-challenge."
//	@                  the zone itself, for which bunny.net's Name is empty
//	*, *.dev           exactly the wildcard record with that name
//
// bunny.net stores many spellings of a name as another name. For a new record
// it removes spaces, a dot at the end and the domain of the zone, and changes
// upper to lower case (measured, see TestE2E_RecordNames_Stored). It documents
// none of this. So that a name cannot become another one there, a token with a
// limit can only use names that need no change, except for upper case; see
// recordNameProblem and nameContainsZone.

// ValidateRecordNames returns the first entry that cannot be used to limit a
// permission, and why. problem is empty if all are valid.
func ValidateRecordNames(entries []string) (invalid, problem string) {
	for _, entry := range entries {
		if problem := nameEntryProblem(entry); problem != "" {
			return entry, problem
		}
	}
	return "", ""
}

// nameEntryProblem says what is wrong with an entry of a limit, or "".
func nameEntryProblem(entry string) string {
	base, isPattern := strings.CutSuffix(entry, ".*")
	if isPattern && (base == "" || base == "@" || strings.HasPrefix(base, "*")) {
		return `".*" must come after a name, as in "_acme-challenge.*". Without a limit, leave record_names out.`
	}
	return recordNameProblem(base)
}

// recordNameProblem says why a name is not a plain record name, or "". It
// looks at bytes, so that no other character counts as a letter.
func recordNameProblem(name string) string {
	if name == "@" {
		return ""
	}
	if name == "" {
		return `The name is empty. The zone itself is "@".`
	}
	if len(name) > 253 {
		return "The name is longer than 253 characters."
	}
	for i, label := range strings.Split(name, ".") {
		switch {
		case label == "":
			return "A name cannot start or end with a dot, or have two dots in a row."
		case len(label) > 63:
			return "A part between two dots is longer than 63 characters."
		case label == "*" && i == 0:
			continue
		case strings.Contains(label, "*"):
			return `"*" is only possible as the first part ("*", "*.dev"), or as ".*" at the end ("_acme-challenge.*").`
		}
		for _, c := range []byte(label) {
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' {
				return `Only letters (a-z), digits, "-", "_" and dots are possible. Write other letters in punycode ("xn--...").`
			}
		}
	}
	return ""
}

// nameAllowed reports whether a permission allows a record name; "" is the
// zone itself. An entry that the admin API would refuse, which only another
// program can have stored, allows nothing.
func nameAllowed(perm *storage.Permission, name string) bool {
	if perm.RecordNames == nil {
		return true
	}
	if name == "" {
		name = "@"
	}
	if recordNameProblem(name) != "" {
		return false
	}
	name = strings.ToLower(name)
	return slices.ContainsFunc(perm.RecordNames, func(entry string) bool {
		if nameEntryProblem(entry) != "" {
			return false
		}
		base, isPattern := strings.CutSuffix(strings.ToLower(entry), ".*")
		if isPattern {
			return strings.HasPrefix(name, base+".")
		}
		return name == base
	})
}

// LimitsRecordNames reports whether the key may only use certain names in the
// zone. A new name then also needs NewNameAllowed.
func LimitsRecordNames(keyInfo *KeyInfo, zoneID int64) bool {
	if keyInfo == nil {
		return false
	}
	perm := findZonePermission(keyInfo, zoneID)
	return perm == nil || perm.RecordNames != nil
}

// NewNameAllowed reports whether the key may give a record this name (nil and
// "" are the zone itself), in a zone with this domain. With a limit, a name
// with the domain in it is refused: bunny.net removes the domain, so that
// "_acme-challenge.example.com" becomes "_acme-challenge".
//
// An update has the same check, although bunny.net does not change the name of
// a record in an update (measured, in the same test). It does not document that
// either, and answers as if it did change the name.
func NewNameAllowed(keyInfo *KeyInfo, zoneID int64, name *string, domain string) bool {
	if !LimitsRecordNames(keyInfo, zoneID) {
		return true
	}
	if name == nil {
		name = new("")
	}
	perm := findZonePermission(keyInfo, zoneID)
	return perm != nil && nameAllowed(perm, *name) && !nameContainsZone(*name, domain)
}

// nameContainsZone is for a name that passed nameAllowed. If the domain is not
// written in plain letters, a name could have it in punycode; then every name
// with punycode counts. An empty domain counts as in every name.
func nameContainsZone(name, domain string) bool {
	name, domain = strings.ToLower(name), strings.TrimSuffix(domain, ".")
	if domain != "" && recordNameProblem(domain) != "" {
		return strings.Contains(name, "xn--")
	}
	return strings.Contains(name, strings.ToLower(domain))
}
