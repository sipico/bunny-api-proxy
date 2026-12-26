package mockbunny

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// exportRecords writes the zone file of a zone, one block per record type. An
// empty zone gives an empty file.
//
// The format is measured for A, AAAA, CNAME, TXT, MX, SRV, CAA, PTR, NS and
// TLSA, and that a Redirect record is left out (API probe). Measured in CI run
// 52023767990: records are in the order of creation, not by name, the block of
// the type that was added first comes first, and a letter in a name that is not
// ASCII is written as "?". Not known, so assumed here:
//   - the same "?" in a value, and one for a character outside the BMP
//   - a TTL that is not whole minutes is written in seconds, and one of an
//     hour or more in minutes
//   - SVCB and HTTPS records are written with their value as it is
//   - PullZone and Script records are left out like Redirect: DNS has no such
//     types
//   - quotes inside a value are not escaped
func exportRecords(zone *Zone) string {
	var types []int              // in the order of their first record
	blocks := map[int][]string{} // the lines of each type
	for _, rec := range zone.recordsByAge() {
		data, ok := exportData(rec)
		if !ok {
			continue
		}
		name := withDot(zone.Domain)
		if rec.Name != "" {
			name = rec.Name + "." + name
		}
		ttl := strconv.Itoa(int(rec.TTL))
		if rec.TTL > 0 && rec.TTL%60 == 0 {
			ttl = strconv.Itoa(int(rec.TTL/60)) + "m"
		}
		if blocks[rec.Type] == nil {
			types = append(types, rec.Type)
		}
		blocks[rec.Type] = append(blocks[rec.Type],
			fmt.Sprintf("%s\tIN\t%s\t%s\t%s\t\r\n", name, ttl, recordTypeName(rec.Type), data))
	}
	var sb strings.Builder
	for _, t := range types {
		fmt.Fprintf(&sb, ";%s records\r\n%s\r\n", recordTypeName(t), strings.Join(blocks[t], ""))
	}
	return strings.Map(func(r rune) rune {
		if r > unicode.MaxASCII {
			return '?'
		}
		return r
	}, sb.String())
}

// exportData returns what follows the type in a line of the zone file, or
// false for a type that is left out.
func exportData(rec Record) (string, bool) {
	switch recordTypeName(rec.Type) {
	case "A", "AAAA", "SVCB", "HTTPS":
		return rec.Value, true
	case "CNAME", "PTR", "NS":
		return withDot(rec.Value), true
	case "TXT":
		return `"` + rec.Value + `"`, true
	case "MX":
		return fmt.Sprintf("%d\t%s", rec.Priority, withDot(rec.Value)), true
	case "SRV":
		return fmt.Sprintf("%d\t%d\t%d\t%s", rec.Priority, rec.Weight, rec.Port, withDot(rec.Value)), true
	case "CAA":
		return fmt.Sprintf("%d\t%s\t\"%s\"", rec.Flags, rec.Tag, rec.Value), true
	case "TLSA":
		return strings.Join(strings.Fields(rec.Value), "\t"), true
	default:
		return "", false
	}
}

// withDot returns a host name with exactly one dot at the end.
func withDot(name string) string {
	return strings.TrimSuffix(name, ".") + "."
}

// zoneFileField is a field of a line: quoted text, or text without spaces.
var zoneFileField = regexp.MustCompile(`"[^"]*"|[^\s"]+`)

// parseZoneFileLine reads one record: name, TTL, IN, type and data. The TTL and
// IN can be in either order, so that the mock can import its own export. It
// returns false for a line it cannot read.
//
// Measured (CI run 51858283828): the zone's own name becomes an empty name, and
// a TXT value loses its quotes. Not measured, so assumed here:
//   - a name is stored as in a new record, see recordName; one that ends with
//     a dot and is outside the zone loses only the dot
//   - the quoted parts of a TXT value are joined without a space, as in DNS
//   - priority, weight, port, flags and tag go to their own fields, and host
//     names lose the dot at the end: the reverse of the export
func parseZoneFileLine(domain, line string) (addRecordRequestInput, bool) {
	fields := zoneFileField.FindAllString(line, -1)
	if len(fields) < 5 {
		return addRecordRequestInput{}, false
	}
	ttlField, class := fields[1], fields[2]
	if strings.EqualFold(ttlField, "IN") {
		ttlField, class = class, ttlField
	}
	ttl, ok := parseTTL(ttlField)
	if !ok || !strings.EqualFold(class, "IN") {
		return addRecordRequestInput{}, false
	}

	name, ok := recordName(fields[0], domain)
	if !ok {
		return addRecordRequestInput{}, false
	}
	rec := addRecordRequestInput{
		Type: recordTypeStringToInt(strings.ToUpper(fields[3])),
		Name: name,
		TTL:  ttl,
	}
	return rec, rec.Type >= 0 && parseData(&rec, fields[4:])
}

// parseTTL reads a TTL in seconds ("300") or, like in an export, minutes ("5m").
func parseTTL(s string) (int32, bool) {
	number, minutes := strings.CutSuffix(s, "m")
	n, err := strconv.ParseInt(number, 10, 32)
	if err != nil || n < 0 || (minutes && n > math.MaxInt32/60) {
		return 0, false
	}
	ttl := int32(n)
	if minutes {
		ttl *= 60
	}
	return ttl, true
}

// parseData reads the fields after the type into the record. It returns false
// if they do not fit the type.
func parseData(rec *addRecordRequestInput, data []string) bool {
	host := strings.TrimSuffix(data[len(data)-1], ".")
	switch recordTypeName(rec.Type) {
	case "CNAME", "PTR", "NS":
		rec.Value = host
		return len(data) == 1
	case "TXT":
		for _, part := range data {
			rec.Value += strings.Trim(part, `"`)
		}
		return true
	case "MX":
		rec.Value = host
		return len(data) == 2 && parseNumbers(data, &rec.Priority)
	case "SRV":
		rec.Value = host
		return len(data) == 4 && parseNumbers(data, &rec.Priority, &rec.Weight, &rec.Port)
	case "CAA":
		var flags int32
		if len(data) != 3 || !parseNumbers(data, &flags) {
			return false
		}
		rec.Flags, rec.Tag, rec.Value = int(flags), data[1], strings.Trim(data[2], `"`)
		return true
	default:
		rec.Value = strings.Join(data, " ")
		return true
	}
}

// parseNumbers reads the first fields as numbers.
func parseNumbers(data []string, numbers ...*int32) bool {
	for i, number := range numbers {
		n, err := strconv.ParseInt(data[i], 10, 32)
		if err != nil {
			return false
		}
		*number = int32(n)
	}
	return true
}
