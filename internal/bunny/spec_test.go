package bunny

import (
	"encoding/json"
	"maps"
	"os"
	"reflect"
	"slices"
	"testing"
)

// specFields returns the fields of a schema in bunny.net's spec, and for each
// whether it can be null.
func specFields(t *testing.T, schema string) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile("../../docs/bunny-api-official-docs/openapi-v3.json")
	if err != nil {
		t.Fatalf("failed to read spec: %v", err)
	}
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Nullable bool `json:"nullable"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("failed to parse spec: %v", err)
	}
	fields := map[string]bool{}
	for name, p := range spec.Components.Schemas[schema].Properties {
		fields[name] = p.Nullable
	}
	if len(fields) == 0 {
		t.Fatalf("%s not found in the spec", schema)
	}
	return fields
}

// The field names of these answers are those of bunny.net's spec. A wrong or
// missing name is not an error when decoding: the client would silently get a
// zero value or miss the field.
func TestAnswerFields_MatchSpec(t *testing.T) {
	t.Parallel()
	for schema, answer := range map[string]any{
		"DnsRecordModel":                     Record{},
		"DnsRecordEnviromentalVariableModel": RecordVariable{},
		"GeoDnsLocationModel":                IPGeoLocation{},
		"DnsRecordGeoLocationInfo":           RecordGeolocation{},
		"DnsZoneImportResultModel":           ImportRecordsResponse{},
		"DnsSecDsRecordModel":                DNSSECResponse{},
		"DnsZoneRecordScanTriggerResponse":   DNSScanTriggerResponse{},
		"DnsZoneRecordScanJobResponse":       DNSScanResult{},
		"DnsZoneDiscoveredRecordModel":       DNSScanRecord{},
	} {
		spec := specFields(t, schema)
		encoded, err := json.Marshal(answer)
		if err != nil {
			t.Fatalf("failed to encode %s: %v", schema, err)
		}
		var fields map[string]any
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatalf("failed to decode %s: %v", schema, err)
		}
		got, want := slices.Sorted(maps.Keys(fields)), slices.Sorted(maps.Keys(spec))
		if !slices.Equal(got, want) {
			t.Errorf("%s: fields = %v, want those of the spec %v", schema, got, want)
		}
		for name, nullable := range spec {
			if isNull := fields[name] == nil; isNull != nullable {
				t.Errorf("%s.%s: can be null = %v, in the spec %v", schema, name, isNull, nullable)
			}
		}
	}
}

// A field missing in a request struct is lost without an error. A field that
// is not a pointer with omitempty is sent as 0 or "" when the client left it
// out.
func TestRequestFields_MatchSpec(t *testing.T) {
	t.Parallel()
	for schema, tc := range map[string]struct {
		request any
		except  []string // in the spec, but on purpose not in the struct
	}{
		"AddDnsRecordModel": {request: AddRecordRequest{}},
		// The record's ID is in the path; see UpdateRecord.
		"UpdateDnsRecordModel":            {request: AddRecordRequest{}, except: []string{"Id"}},
		"UpdateDnsZoneModel":              {request: UpdateZoneRequest{}},
		"TriggerDnsZoneRecordScanRequest": {request: DNSScanRequest{}},
	} {
		structFields := reflect.VisibleFields(reflect.TypeOf(tc.request))
		got := make([]string, 0, len(structFields))
		for _, f := range structFields {
			tag := f.Tag.Get("json")
			name := tag[:max(0, len(tag)-len(",omitempty"))]
			if name+",omitempty" != tag || f.Type.Kind() != reflect.Pointer {
				t.Errorf("%s: %s %s with tag %q is not a pointer with omitempty", schema, f.Name, f.Type, tag)
			}
			got = append(got, name)
		}
		want := slices.Sorted(maps.Keys(specFields(t, schema)))
		want = slices.DeleteFunc(want, func(name string) bool { return slices.Contains(tc.except, name) })
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: fields = %v, want those of the spec %v", schema, got, want)
		}
	}
}
