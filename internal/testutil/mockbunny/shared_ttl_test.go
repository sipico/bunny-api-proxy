package mockbunny

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
)

// A and AAAA records with the same name share one TTL; other types and other
// names do not (CI runs 52035733557 and 52036126462, #571). TestE2E_SharedTTL
// measures the update of an A without a TTL, and the shared TTL 0.
func TestMeasured_SharedTTL(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	zone := s.AddZone("example.com")
	path := fmt.Sprintf("/dnszone/%d/records", zone)
	add := func(body string) (id int64, ttl int32) {
		t.Helper()
		var record Record
		status, _, answer := call(t, s, "PUT", path, body)
		if status != http.StatusCreated || json.Unmarshal([]byte(answer), &record) != nil {
			t.Fatalf("add %s: got %d %s", body, status, answer)
		}
		return record.ID, record.TTL
	}
	// check compares the TTLs of all records with this name, in the order of creation.
	check := func(step, name string, want ...int32) {
		t.Helper()
		records := s.GetZone(zone).Records
		slices.SortFunc(records, func(a, b Record) int { return int(a.ID - b.ID) })
		var got []int32
		for _, r := range records {
			if r.Name == name {
				got = append(got, r.TTL)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: TTLs of %q are %v, want %v", step, name, got, want)
		}
	}
	update := func(id int64, body string) {
		t.Helper()
		if status, _, answer := call(t, s, "POST", fmt.Sprintf("%s/%d", path, id), body); status != http.StatusNoContent {
			t.Fatalf("update %s: got %d %s", body, status, answer)
		}
	}

	a, _ := add(`{"Type":0,"Name":"same","Value":"192.0.2.1","Ttl":300}`)
	for _, body := range []string{
		`{"Type":0,"Name":"same","Value":"192.0.2.2","Ttl":600}`,
		`{"Type":1,"Name":"same","Value":"2001:db8::1","Ttl":900}`,
		`{"Type":0,"Name":"same","Value":"192.0.2.3"}`,
	} {
		if _, ttl := add(body); ttl != 300 {
			t.Errorf("add %s: the answer has TTL %d, want 300", body, ttl)
		}
	}
	txt, _ := add(`{"Type":3,"Name":"same","Value":"one","Ttl":1200}`)
	add(`{"Type":3,"Name":"same","Value":"two","Ttl":1800}`)
	add(`{"Type":0,"Name":"other","Value":"192.0.2.1","Ttl":2400}`)
	check("new", "same", 300, 300, 300, 300, 1200, 1800)

	update(txt, `{"Type":3,"Value":"one","Ttl":3600}`)
	check("update of a TXT", "same", 300, 300, 300, 300, 3600, 1800)
	update(a, `{"Type":0,"Value":"192.0.2.9"}`)
	check("update without a TTL", "same", 300, 300, 300, 300, 3600, 1800)
	update(a, `{"Type":0,"Value":"192.0.2.9","Ttl":7200}`)
	check("update of an A", "same", 7200, 7200, 7200, 7200, 3600, 1800)
	check("other name", "other", 2400)

	// Also next to a disabled record, and for the zone itself.
	add(`{"Type":0,"Name":"off","Value":"192.0.2.1","Ttl":300,"Disabled":true}`)
	add(`{"Type":0,"Name":"off","Value":"192.0.2.2","Ttl":600}`)
	check("disabled", "off", 300, 300)
	add(`{"Type":0,"Name":"@","Value":"192.0.2.1","Ttl":300}`)
	add(`{"Type":1,"Name":"@","Value":"2001:db8::1","Ttl":600}`)
	check("the zone itself", "", 300, 300)

	// Without another A or AAAA, the TTL of the request counts again.
	gone, _ := add(`{"Type":0,"Name":"gone","Value":"192.0.2.1","Ttl":300}`)
	call(t, s, "DELETE", fmt.Sprintf("%s/%d", path, gone), "")
	add(`{"Type":0,"Name":"gone","Value":"192.0.2.2","Ttl":600}`)
	check("after a delete", "gone", 600)

	// 0, for a record that was added without a TTL, is shared too.
	add(`{"Type":0,"Name":"zero","Value":"192.0.2.1"}`)
	add(`{"Type":0,"Name":"zero","Value":"192.0.2.2","Ttl":600}`)
	check("no TTL", "zero", 0, 0)

	add(`{"Type":0,"Name":"import","Value":"192.0.2.1","Ttl":300}`)
	call(t, s, "POST", fmt.Sprintf("/dnszone/%d/import", zone), "import 600 IN A 192.0.2.2\nimport 900 IN AAAA 2001:db8::1")
	check("import", "import", 300, 300, 300)
}

// Records that a test puts in the mock cannot have what bunny.net cannot have.
func TestSharedTTL_RecordsOfATest(t *testing.T) {
	t.Parallel()
	s := New()
	defer s.Close()
	zone := s.AddZoneWithRecords("example.com", []Record{{Type: 0, Name: "@", TTL: 300}, {Type: 1, Name: "", TTL: 600}, {Type: 0, Name: "x", TTL: 900}})
	call(t, s, "POST", fmt.Sprintf("/admin/zones/%d/records", zone), `{"type":1,"name":"x","value":"2001:db8::1","ttl":1200}`)
	for _, r := range s.GetZone(zone).Records {
		if want := map[string]int32{"": 300, "x": 900}[r.Name]; r.TTL != want {
			t.Errorf("type %d, name %q: got TTL %d, want %d", r.Type, r.Name, r.TTL, want)
		}
	}
}
