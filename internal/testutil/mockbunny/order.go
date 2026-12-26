package mockbunny

import (
	"cmp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// The real API has three orders for the records of a zone. They were measured
// with the names in TestMeasured_NameOrder and TestMeasured_NameOrderTies (CI runs
// 51928068420, 52020949243, 52023767990 and 52025658313). The names of the sort orders below are conclusions from that,
// not documented by bunny.net.
//
//   - The record list (GET /dnszone/{id}/records): by type number, then by full
//     name with the zone, then by creation. See listKey.
//   - The zone (GET /dnszone/{id}, GET /dnszone and the answer to an update of the
//     zone): also by type
//     number, but names are compared in another way. See zoneKey.
//   - The export: the order of creation, see exportRecords.

// sortRecords puts the records in the order of the record list, in which the
// mock keeps them.
func (z *Zone) sortRecords() {
	z.Records = z.sorted(func(name string) []string { return []string{listKey(name)} })
}

// recordsInZone returns the records in the order of GET /dnszone/{id}.
func (z *Zone) recordsInZone() []Record {
	return z.sorted(zoneKey)
}

// recordsByAge returns the records in the order of creation.
func (z *Zone) recordsByAge() []Record {
	return slices.SortedFunc(slices.Values(z.Records), func(a, b Record) int { return cmp.Compare(a.ID, b.ID) })
}

// sorted returns a copy of the records, sorted by type, by the key of the full
// name, and in the order of creation.
func (z *Zone) sorted(key func(fullName string) []string) []Record {
	type keyed struct {
		record Record
		key    []string
	}
	all := make([]keyed, len(z.Records))
	for i, r := range z.Records {
		all[i] = keyed{r, key(strings.ToLower(strings.TrimPrefix(r.Name+"."+z.Domain, ".")))}
	}
	slices.SortFunc(all, func(a, b keyed) int {
		return cmp.Or(cmp.Compare(a.record.Type, b.record.Type), slices.Compare(a.key, b.key), cmp.Compare(a.record.ID, b.record.ID))
	})
	out := make([]Record, len(all))
	for i, k := range all {
		out[i] = k.record
	}
	return out
}

// listKey fits the collation utf8mb4_general_ci of MySQL: letters are capitals
// without accents, and "ß" is one "S". So "-" is before ".", "_" is after all
// letters, and "é" and "e" are equal.
func listKey(fullName string) string {
	return strings.ToUpper(strings.ReplaceAll(withoutAccents(fullName), "ß", "s"))
}

// zoneKey fits the way Windows compares texts: "*", ".", "_", digits, letters,
// with "ß" as "ss". Only for names that are the same up to there, accents count
// ("e" before "é"), and after that hyphens: at the first difference, the name
// with the hyphen is later ("coop", "coo-p", "co-op", "co--op").
func zoneKey(fullName string) []string {
	fullName = strings.ReplaceAll(fullName, "ß", "ss")
	noHyphens := strings.ReplaceAll(fullName, "-", "")
	letters := strings.NewReplacer("*", "\x01", ".", "\x02", "_", "\x03").Replace(withoutAccents(noHyphens))
	hyphensLast := strings.ReplaceAll(fullName, "-", string(unicode.MaxRune))
	return []string{letters, noHyphens, hyphensLast}
}

// withoutAccents turns "é" into "e".
func withoutAccents(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, norm.NFD.String(s))
}
