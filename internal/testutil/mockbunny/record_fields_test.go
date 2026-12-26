package mockbunny

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"reflect"
	"slices"
	"testing"
)

// The mock reads and answers with every field of a record in bunny.net's spec.
func TestRecordFields_MatchSpec(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../../docs/bunny-api-official-docs/openapi-v3.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]any `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	for schema, v := range map[string]any{
		"DnsRecordModel":                     Record{},
		"DnsRecordEnviromentalVariableModel": RecordVariable{},
		"AddDnsRecordModel":                  AddRecordRequest{},
		// Also has the record's Id, which the mock ignores.
		"UpdateDnsRecordModel": struct {
			AddRecordRequest
			ID int64 `json:"Id"`
		}{},
	} {
		var got []string
		for _, f := range reflect.VisibleFields(reflect.TypeOf(v)) {
			if !f.Anonymous {
				got = append(got, f.Tag.Get("json"))
			}
		}
		slices.Sort(got)
		if want := slices.Sorted(maps.Keys(spec.Components.Schemas[schema].Properties)); !slices.Equal(got, want) {
			t.Errorf("%s: fields = %v, want those of the spec %v", schema, got, want)
		}
	}
}

// What the client sent is in the record, also after an update. An update that
// leaves out the Comment erases it. See applyTo for what is measured.
func TestRecordFields_AddAndUpdate(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	id := s.AddZone("example.com")
	records := fmt.Sprintf("/dnszone/%d/records", id)

	// Measured: the real API's answer to these fields with a Ttl (API probe),
	// and that the Ttl is 0 without one (CI run 51865336919).
	status, _, body := call(t, s, "PUT", records, `{"Type":3,"Name":"a","Value":"v"}`)
	want := `{"Id":1,"Type":3,"Ttl":0,"Value":"v","Name":"a","Weight":0,"Priority":0,"Port":0,"Flags":0,"Tag":"","Accelerated":false,"AcceleratedPullZoneId":0,` +
		`"LinkName":"","IPGeoLocationInfo":null,"GeolocationInfo":null,"MonitorStatus":0,"MonitorType":0,"GeolocationLatitude":0,"GeolocationLongitude":0,` +
		`"EnviromentalVariables":[],"LatencyZone":null,"SmartRoutingType":0,"Disabled":false,"Comment":null,"AutoSslIssuance":true,"AccelerationStatus":0}`
	if status != http.StatusCreated || body != want {
		t.Errorf("add: got %d %s\nwant 201 %s", status, body, want)
	}

	// Type and Name are not in the list: an update does not change them.
	const all = `"Ttl":60,"Value":"w","Weight":1,"Priority":2,"Port":3,"Flags":4,"Tag":"t","Accelerated":true,"MonitorType":1,` +
		`"GeolocationLatitude":1.5,"GeolocationLongitude":2.5,"EnviromentalVariables":[{"Name":"K","Value":"V"}],"LatencyZone":"DE",` +
		`"SmartRoutingType":1,"Disabled":true,"Comment":"c","AutoSslIssuance":false`
	fields := func() map[string]any {
		t.Helper()
		var list struct{ Items []map[string]any }
		_, _, body := call(t, s, "GET", records, "")
		if err := json.Unmarshal([]byte(body), &list); err != nil || len(list.Items) != 1 {
			t.Fatalf("%v: %s", err, body)
		}
		return list.Items[0]
	}
	check := func(changed string) {
		t.Helper()
		var want map[string]any
		if err := json.Unmarshal([]byte("{"+all+changed+"}"), &want); err != nil {
			t.Fatal(err)
		}
		got := fields()
		for name, v := range want {
			if !reflect.DeepEqual(got[name], v) {
				t.Errorf("after the update %s: %s = %v, want %v", changed, name, got[name], v)
			}
		}
		if got["Type"] != 3.0 || got["Name"] != "a" {
			t.Errorf("Type %v, Name %v, want 3 and a", got["Type"], got["Name"])
		}
	}
	for _, update := range []struct{ body, changed string }{
		{`{"Type":0,"Name":"b",` + all + `}`, ""},
		{`{}`, `,"Comment":null`},
		{`{"Comment":"d"}`, `,"Comment":"d"`},
		{`{"Type":3,"Value":"x"}`, `,"Value":"x","Comment":null`},
		{`{"Comment":"e"}`, `,"Value":"x","Comment":"e"`},
		{`{"Comment":null,"Ttl":null}`, `,"Value":"x","Comment":null`},
		{`{"Value":"","Ttl":0,"Disabled":false,"EnviromentalVariables":[],"Comment":""}`, `,"Value":"","Ttl":0,"Disabled":false,"EnviromentalVariables":[],"Comment":""`},
	} {
		if status, _, body := call(t, s, "POST", records+"/1", update.body); status != http.StatusNoContent {
			t.Errorf("update %s: %d %s, want 204", update.body, status, body)
		}
		check(update.changed)
	}
}

// GeolocationInfo is there for geolocation routing only. Measured (CI runs
// 51879940128 and 51881562339): the first two adds, and the first record after
// an update with other fields only. The rest is assumed.
func TestRecordFields_GeolocationInfo(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	info := func(body string) string {
		t.Helper()
		var rec struct{ GeolocationInfo json.RawMessage }
		if err := json.Unmarshal([]byte(body), &rec); err != nil {
			t.Fatalf("%v: %s", err, body)
		}
		return string(rec.GeolocationInfo)
	}
	const (
		coordinates = `"GeolocationLatitude":52.5,"GeolocationLongitude":13.25`
		place       = `{"Country":"DE","City":"Grunewald","Latitude":52.5,"Longitude":13.25}`
		add         = `{"Type":0,"Name":"a","Value":"192.0.2.1",`
	)
	zone := s.AddZone("example.com")
	records := fmt.Sprintf("/dnszone/%d/records", zone)
	stored := func() string {
		t.Helper()
		rec, err := json.Marshal(s.GetZone(zone).Records[0])
		if err != nil {
			t.Fatal(err)
		}
		return info(string(rec))
	}
	for _, tt := range []struct{ body, want string }{
		{add + `"SmartRoutingType":2,` + coordinates + `}`, place},
		{add + `"SmartRoutingType":1,"LatencyZone":"DE"}`, "null"},
		{add + `"SmartRoutingType":0,` + coordinates + `}`, "null"},
		{add + `"SmartRoutingType":1,` + coordinates + `}`, "null"},
	} {
		if status, _, body := call(t, s, "PUT", records, tt.body); status != http.StatusCreated || info(body) != tt.want {
			t.Errorf("add %s: got %d %s, want GeolocationInfo %s", tt.body, status, body, tt.want)
		}
	}
	// The first record, which stays the first one of the list.
	for _, tt := range []struct{ body, want string }{
		{`{"Type":0,"Name":"a","Value":"192.0.2.1","Ttl":120}`, place},
		{`{"GeolocationLatitude":-1.5}`, `{"Country":"DE","City":"Grunewald","Latitude":-1.5,"Longitude":13.25}`},
		{`{"SmartRoutingType":1}`, "null"},
		{`{"SmartRoutingType":2,` + coordinates + `}`, place},
		{`{"SmartRoutingType":0}`, "null"},
	} {
		if status, _, body := call(t, s, "POST", records+"/1", tt.body); status != http.StatusNoContent || stored() != tt.want {
			t.Errorf("update %s: got %d %s, GeolocationInfo %s, want %s", tt.body, status, body, stored(), tt.want)
		}
	}

	zone = s.AddZoneWithRecords("seeded.example", []Record{{Name: "a", SmartRoutingType: 2, GeolocationLatitude: 52.5, GeolocationLongitude: 13.25}})
	if got := stored(); got != place {
		t.Errorf("AddZoneWithRecords: got %s, want %s", got, place)
	}
}

// Assumed, not measured.
func TestRecordFields_AddChecks(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	records := fmt.Sprintf("/dnszone/%d/records", s.AddZone("example.com"))
	for body, want := range map[string]int{
		`{"Name":"a","Value":"v"}`:             http.StatusBadRequest, // no Type
		`{"Type":7,"Name":"a"}`:                http.StatusBadRequest,
		`{"Type":7,"Name":"a","PullZoneId":1}`: http.StatusCreated,
		`{"Type":11,"Name":"a","ScriptId":1}`:  http.StatusCreated,
	} {
		if status, _, answer := call(t, s, "PUT", records, body); status != want {
			t.Errorf("%s: %d %s, want %d", body, status, answer, want)
		}
	}
}

// Measured in CI run 51858283828 (issue #505): an imported record has the
// latency zone DE, a record added with PUT has none.
func TestMeasured_ImportedRecordHasLatencyZone(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	id, _ := importInto(t, s, "www 300 IN A 192.0.2.1", 0)
	rec := s.GetZone(id).Records[0]
	if rec.LatencyZone == nil || *rec.LatencyZone != "DE" || rec.Comment != nil {
		t.Errorf("LatencyZone = %v, Comment = %v, want DE and null", rec.LatencyZone, rec.Comment)
	}
}
