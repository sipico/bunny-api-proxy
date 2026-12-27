package mockbunny

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The order of names within a type, as the real API gave it for zones that begin
// with "1-r". The names are created in the order of the measurement.
func TestMeasured_NameOrder(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	for _, tc := range []struct {
		run                    string
		created, list, theZone []string
	}{
		{
			run: "51928068420 and 52020949243",
			created: []string{"update-me", "plain", "_under.score", "a.b.c", "upper-case", "*", "*.wild", "xn--bcher-kva", "", "full", "dot",
				"full-dot", "full-upper", "", "space", "inside", "bücher", "mid.*.star"},
			list: []string{"*", "*.wild", "", "", "a.b.c", "bücher", "dot", "full-dot", "full-upper", "full", "inside", "mid.*.star", "plain",
				"space", "update-me", "upper-case", "xn--bcher-kva", "_under.score"},
			theZone: []string{"*", "*.wild", "_under.score", "", "", "a.b.c", "bücher", "dot", "full", "full-dot", "full-upper", "inside",
				"mid.*.star", "plain", "space", "update-me", "upper-case", "xn--bcher-kva"},
		},
		{
			run: "52023767990",
			created: []string{"x", "", "2", "1-s", "1-q", "10", "1", "0", "9", "1-r", "a2", "a10", "a1", "a", "cop", "coo", "co", "coop", "co-op",
				"co_op", "co.op", "co0p", "co--op", "co*op", "xa", "x_", "x-", "_x", "__x", "_1", "st", "ss", "ß", "f", "ez", "é", "e", "o", "nz",
				"ñ", "n", "*.x", "*", "*._x", "a-b", "ab", "a_b", "a.b", "a.c", "a-c", "ac"},
			list: []string{"*", "*.x", "*._x", "0", "1-q", "1-r", "", "1-s", "1", "10", "2", "9", "a-b", "a-c", "a", "a.b", "a.c", "a1", "a10",
				"a2", "ab", "ac", "a_b", "co*op", "co--op", "co-op", "co", "co.op", "co0p", "coo", "coop", "cop", "co_op", "é", "e", "ez", "f",
				"ñ", "n", "nz", "o", "ß", "ss", "st", "x-", "x", "xa", "x_", "_1", "_x", "__x"},
			theZone: []string{"*._x", "*", "*.x", "__x", "_1", "_x", "0", "1", "10", "1-q", "1-r", "", "1-s", "2", "9", "a", "a.b", "a.c", "a_b",
				"a1", "a10", "a2", "ab", "a-b", "ac", "a-c", "co*op", "co", "co.op", "co_op", "co0p", "coo", "coop", "co-op", "co--op", "cop",
				"e", "é", "ez", "f", "n", "ñ", "nz", "o", "ss", "ß", "st", "x", "x-", "x_", "xa"},
		},
	} {
		records := make([]Record, len(tc.created))
		for i, name := range tc.created {
			records[i] = Record{Type: 3, Name: name}
		}
		// The domain of the run, because the name of the zone itself is compared too.
		zone := s.AddZoneWithRecords("1-r"+tc.run[:11]+"a1-bap.xyz", records)
		checkRecordOrder(t, s, zone, tc.list, tc.theZone)

		// So has the answer to an update of the zone (CI run 52025658313).
		var updated struct{ Records []Record }
		if _, _, body := call(t, s, "POST", fmt.Sprintf("/dnszone/%d", zone), `{}`); json.Unmarshal([]byte(body), &updated) != nil {
			t.Fatalf("update of the zone: no JSON: %q", body)
		}
		if got := recordNames(updated.Records); !slices.Equal(got, tc.theZone) {
			t.Errorf("update of the zone: got %q, want %q", got, tc.theZone)
		}
	}
}

// Names that differ only in hyphens and accents (CI run 52025658313). They were
// created as TXT records in this order and as A records in the opposite order, so
// a different result for the two types means that the order of creation counts.
func TestMeasured_NameOrderTies(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	names := []string{"co--op", "co-op", "coop", "a-bc", "ab-c", "abc", "abc-d", "ab-cd", "a-b-c", "e-z", "éz", "ez", "é-z", "ss", "ß", "x-", "x.a-b", "x-a.b"}
	records := make([]Record, 0, 2*len(names))
	for i, name := range names {
		records = append(records, Record{Type: 3, Name: name}, Record{Type: 0, Name: names[len(names)-1-i]})
	}
	inZone := []string{"abc", "ab-c", "a-bc", "a-b-c", "abc-d", "ab-cd", "coop", "co-op", "co--op", "ez", "e-z", "éz", "é-z"}
	inList := []string{"a-b-c", "a-bc", "ab-c", "ab-cd", "abc-d", "abc", "co--op", "co-op", "coop"}
	checkRecordOrder(t, s, s.AddZoneWithRecords("1-r52025658313a1-bap.xyz", records),
		slices.Concat(inList, []string{"é-z", "e-z", "ez", "éz", "ß", "ss", "x-", "x-a.b", "x.a-b"},
			inList, []string{"e-z", "é-z", "éz", "ez", "ß", "ss", "x-", "x-a.b", "x.a-b"}),
		slices.Concat(inZone, []string{"ß", "ss", "x-", "x.a-b", "x-a.b"}, inZone, []string{"ss", "ß", "x-", "x.a-b", "x-a.b"}))
}

// Not measured, but it follows from the rules in order.go: in a zone that begins
// with a letter, the name of the zone itself is between those letters.
func TestNameOrder_ZoneWithLetter(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	zone := s.AddZoneWithRecords("example.com", []Record{{Name: "f"}, {Name: ""}, {Name: "_u"}, {Name: "d"}, {Name: "1"}})
	checkRecordOrder(t, s, zone, []string{"1", "d", "", "f", "_u"}, []string{"_u", "1", "d", "", "f"})
}

// The export has the order of creation, also for the blocks of the types, and
// "?" for letters that are not ASCII (CI run 52023767990).
func TestMeasured_ExportOrder(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	zone := s.AddZoneWithRecords("example.com", []Record{
		{Type: 3, Name: "x", Value: "v", TTL: 300}, {Type: 3, Name: "ß", Value: "v", TTL: 300}, {Type: 0, Name: "same", Value: "192.0.2.2", TTL: 300},
		{Type: 3, Name: "a", Value: "v", TTL: 300}, {Type: 0, Name: "same", Value: "192.0.2.1", TTL: 300}, {Type: 1, Name: "", Value: "2001:db8::1", TTL: 300},
	})
	want := strings.Join([]string{
		";TXT records", "x.example.com.\tIN\t5m\tTXT\t\"v\"\t", "?.example.com.\tIN\t5m\tTXT\t\"v\"\t", "a.example.com.\tIN\t5m\tTXT\t\"v\"\t", "",
		";A records", "same.example.com.\tIN\t5m\tA\t192.0.2.2\t", "same.example.com.\tIN\t5m\tA\t192.0.2.1\t", "",
		";AAAA records", "example.com.\tIN\t5m\tAAAA\t2001:db8::1\t", "", "",
	}, "\r\n")
	if _, _, got := call(t, s, "GET", fmt.Sprintf("/dnszone/%d/export", zone), ""); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
