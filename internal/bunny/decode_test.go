package bunny

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// oldRecord reads a Record as the proxy did before, with UnmarshalJSON. The
// Record has a name here: if it were embedded, oldRecord would also have its
// UnmarshalJSONFrom, which encoding/json prefers.
type oldRecord struct{ record Record }

func (r *oldRecord) UnmarshalJSON(b []byte) error {
	type plain Record
	p := plain{Type: -1}
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	r.record = Record(p)
	return nil
}

// TestDecodeAnswer_SameRules verifies that decodeAnswer, readInto and Record read
// an answer as json.Unmarshal and a normal UnmarshalJSON do. The package behind them
// has other rules of its own: with those, a field in other capitals or a double
// one would be read differently, and the type and the name of a record decide who
// may see it.
func TestDecodeAnswer_SameRules(t *testing.T) {
	t.Parallel()
	type oldList struct {
		CurrentPage, TotalItems int
		HasMoreItems            bool
		Items                   []oldRecord
	}
	for name, body := range map[string]string{
		"complete":                `{"CurrentPage":1,"TotalItems":2,"HasMoreItems":true,"Items":[{"Id":1,"Type":3,"Name":"n","Value":"v","Ttl":300},{"Id":2,"Type":0,"Name":null}]}`,
		"no type":                 `{"Items":[{"Id":1,"Name":"n"}]}`,
		"type is null":            `{"Items":[{"Id":1,"Type":null}]}`,
		"record is null":          `{"Items":[null,{"Id":2,"Type":3}]}`,
		"empty record":            `{"Items":[{}]}`,
		"other capitals":          `{"items":[{"ID":1,"tYPE":3,"NAME":"n","value":"v"}]}`,
		"field is there twice":    `{"Items":[{"Id":1,"Type":3,"Type":0,"Name":"a","name":"b","Type":null}]}`,
		"list is there twice":     `{"Items":[{"Id":1,"Type":3,"Name":"n"}],"Items":[{"Id":2}]}`,
		"unknown fields":          `{"New":{"a":[1,{"Type":3}]},"Items":[{"Id":1,"Type":3,"New":[{"Type":0}]}]}`,
		"nested":                  `{"Items":[{"Type":11,"EnviromentalVariables":[{"Name":"a","Value":null},null],"GeolocationInfo":{"country":"NL","Latitude":1.5},"IPGeoLocationInfo":null}]}`,
		"not UTF-8":               "{\"Items\":[{\"Type\":3,\"Name\":\"a\xffb\"}]}",
		"half a surrogate":        `{"Items":[{"Type":3,"Name":"\ud800x","Value":"\u00e9<>&"}]}`,
		"list is null":            `{"Items":null}`,
		"list is empty":           `{"Items":[]}`,
		"white space":             " \r\n\t{ \"Items\" : [ { \"Type\" : 3 } ] } \n",
		"null":                    `null`,
		"text after it":           `{"Items":[]} x`,
		"second value":            `{"Items":[]}{}`,
		"cut off":                 `{"Items":[{"Id":1,"Type":3}`,
		"cut off in a record":     `{"Items":[{"Id":1,"Type":3,"Na`,
		"empty":                   ``,
		"type is a text":          `{"Items":[{"Type":"3"}]}`,
		"type is a fraction":      `{"Items":[{"Type":3.5}]}`,
		"type is too large":       `{"Items":[{"Type":99999999999999999999}]}`,
		"name is a number":        `{"Items":[{"Type":3,"Name":5}]}`,
		"record is a list":        `{"Items":[[]]}`,
		"list is an object":       `{"Items":{}}`,
		"not JSON in a new field": `{"New":[1,],"Items":[]}`,
		"HTML":                    `<html>`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var want oldList
			wantErr := json.Unmarshal([]byte(body), &want)
			if strings.TrimSpace(body) != "null" { // decodeAnswer refuses it, see its other tests
				var got ListRecordsResponse
				err := decodeAnswer(200, []byte(body), &got)
				if (err == nil) != (wantErr == nil) {
					t.Fatalf("error %v, want %v", err, wantErr)
				}
				if err != nil {
					if unreadable := new(UnreadableAnswerError); !errors.As(err, &unreadable) {
						t.Errorf("error %v is not an UnreadableAnswerError", err)
					}
					return
				}
				if (got.Items == nil) != (want.Items == nil) || len(got.Items) != len(want.Items) ||
					got.CurrentPage != want.CurrentPage || got.TotalItems != want.TotalItems || got.HasMoreItems != want.HasMoreItems {
					t.Fatalf("got %+v, want %+v", got, want)
				}
				for i, record := range got.Items {
					if !reflect.DeepEqual(record, want.Items[i].record) {
						t.Errorf("record %d: got %+v, want %+v", i, record, want.Items[i].record)
					}
				}
			}

			// The same as a part of a large answer, which is read while it comes in
			if rest, ok := strings.CutPrefix(body, `{"`); ok {
				var got ListRecordsResponse
				large := `{"New":"` + strings.Repeat("x", wholeAnswer) + `","` + rest
				err := NewClient("key").readInto(httptest.NewRequest(http.MethodGet, "/", nil),
					&http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(large))}, &got, false)
				if (err == nil) != (wantErr == nil) {
					t.Fatalf("large: error %v, want %v", err, wantErr)
				}
				if unreadable := new(UnreadableAnswerError); err != nil && !errors.As(err, &unreadable) {
					t.Errorf("large: error %v is not an UnreadableAnswerError", err)
				}
				var small ListRecordsResponse
				if err == nil && (json.Unmarshal([]byte(body), &small) != nil || !reflect.DeepEqual(got, small)) {
					t.Errorf("large: got %+v, want %+v", got, small)
				}
			}

			// With json.Unmarshal, as other programs of this repository do
			var plain ListRecordsResponse
			if err := json.Unmarshal([]byte(body), &plain); (err == nil) != (wantErr == nil) || len(plain.Items) != len(want.Items) && err == nil {
				t.Errorf("json.Unmarshal: %+v, %v; want %+v, %v", plain, err, want, wantErr)
			}
		})
	}
}

// BenchmarkDecodeAnswer reads a zone with 20 records.
func BenchmarkDecodeAnswer(b *testing.B) {
	record := `{"Id":1,"Type":3,"Ttl":300,"Value":"some text","Name":"_acme-challenge","Weight":0,"Priority":0,"Port":0,"Flags":0,"Tag":"","Accelerated":false,"AcceleratedPullZoneId":0,"LinkName":"","IPGeoLocationInfo":null,"GeolocationInfo":null,"MonitorStatus":0,"MonitorType":0,"GeolocationLatitude":0,"GeolocationLongitude":0,"EnviromentalVariables":[],"LatencyZone":null,"SmartRoutingType":0,"Disabled":false,"Comment":null,"AutoSslIssuance":true,"AccelerationStatus":0}`
	body := []byte(`{"Id":1,"Domain":"example.com","Records":[` + strings.Repeat(record+",", 19) + record + `]}`)
	b.Run("decodeAnswer", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var zone Zone
			if err := decodeAnswer(200, body, &zone); err != nil || len(zone.Records) != 20 {
				b.Fatal(err)
			}
		}
	})
	b.Run("before", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var zone struct {
				Zone
				Records []oldRecord // instead of the one in Zone
			}
			if err := json.Unmarshal(body, &zone); err != nil || len(zone.Records) != 20 {
				b.Fatal(err)
			}
		}
	})
}

// TestClient_GetZoneKeeping: a zone with some of its records is the zone of GetZone
// without the others, also for unusual JSON, and fails for the same answers.
func TestClient_GetZoneKeeping(t *testing.T) {
	t.Parallel()
	const one, two, three = `{"Id":1,"Type":3,"Name":"n","Value":"v"}`, `{"Id":2,"Type":0,"Name":null}`, `{"Id":3,"Type":3,"Comment":"c"}`
	for name, body := range map[string]string{
		"complete":             `{"Id":5,"Records":[` + one + `,` + two + `,` + three + `],"Domain":"a.example"}`,
		"domain first":         `{"Domain":"a.example","Id":5,"Records":[` + two + `,` + three + `]}`,
		"none to keep":         `{"Id":5,"Records":[` + two + `]}`,
		"no records":           `{"Id":5,"Records":[]}`,
		"records are null":     `{"Id":5,"Records":null}`,
		"no list":              `{"Id":5}`,
		"record is null":       `{"Id":5,"Records":[` + one + `,null,` + three + `]}`,
		"fields missing":       `{"Id":5,"Records":[` + one + `,{"Id":4},{"Type":3}]}`,
		"other capitals":       `{"ID":5,"records":[` + one + `,{"id":6,"TYPE":3}]}`,
		"list is there twice":  `{"Id":5,"Records":[` + one + `,` + three + `],"Records":[` + three + `]}`,
		"and in other letters": `{"Id":5,"Records":[` + one + `,` + three + `],"RECORDS":[` + two + `]}`,
		"zone is null":         `null`,
		"list is an object":    `{"Id":5,"Records":{}}`,
		"list is a text":       `{"Id":5,"Records":"x"}`,
		"record is a text":     `{"Id":5,"Records":[` + one + `,"x"]}`,
		"record is broken":     `{"Id":5,"Records":[` + one + `,{"Id":]}`,
		"list is broken":       `{"Id":5,"Records":[` + one + ` ` + three + `]}`,
		"cut off":              `{"Id":5,"Records":[` + one,
		"text after it":        `{"Id":5,"Records":[]}]`,
	} {
		keep := func(r *Record) bool { return r.Type == 3 }
		want, wantErr := answerClient(strings.NewReader(body)).GetZone(t.Context(), 5)
		all, err := answerClient(strings.NewReader(body)).GetZoneKeeping(t.Context(), 5, nil, false)
		if !reflect.DeepEqual(all, want) || (err == nil) != (wantErr == nil) {
			t.Errorf("%s: all records: %+v, %v; want %+v, %v", name, all, err, want, wantErr)
		}
		got, err := answerClient(strings.NewReader(body)).GetZoneKeeping(t.Context(), 5, keep, false)
		if wantErr != nil {
			if unreadable := new(UnreadableAnswerError); got != nil || !errors.As(err, &unreadable) {
				t.Errorf("%s: %+v, error %v, want %v", name, got, err, wantErr)
			}
			continue
		}
		if want.Records != nil {
			want.Records = slices.DeleteFunc(want.Records, func(r Record) bool { return !keep(&r) })
		}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, %v; want %+v", name, got, err, want)
		}
	}

	// keep may change the record
	got, err := answerClient(strings.NewReader(`{"Id":5,"Records":[`+one+`]}`)).GetZoneKeeping(t.Context(), 5, func(r *Record) bool {
		r.Weight = 9
		return true
	}, false)
	if err != nil || got.Records[0].Weight != 9 {
		t.Errorf("changed record: %+v, %v", got, err)
	}
}

// TestClient_GetZoneKeeping_Few: a caller that keeps almost no records does not wait
// for memory, and gets the same result and errors for large answers.
func TestClient_GetZoneKeeping_Few(t *testing.T) {
	t.Parallel()
	zone := func(size int) string {
		const start, end = `{"Id":5,"Records":[{"Id":1,"Value":"`, `"},{"Id":2,"Value":"v"}]}`
		return start + strings.Repeat("x", size-len(start)-len(end)) + end
	}
	var tooLarge *TooLargeError
	var unreadable *UnreadableAnswerError
	for _, tc := range []struct {
		name, body string
		want       any // type of the error, for errors.As; nil for none
	}{
		{"small", zone(1000), nil},
		{"middle", zone(2 * smallAnswer), nil},
		{"at the limit", zone(MaxResponseSize), nil},
		{"over the limit", zone(MaxResponseSize + 1), &tooLarge},
		{"over the limit, after the JSON", zone(MaxResponseSize) + " ", &tooLarge},
		{"ends too early", zone(2 * wholeAnswer)[:wholeAnswer], &unreadable},
	} {
		wait := errors.New("must not wait")
		c := answerClient(strings.NewReader(tc.body), WithLargeAnswers(
			func(context.Context) (func(), error) { return nil, wait },
			func(context.Context) error { return wait }))
		got, err := c.GetZoneKeeping(t.Context(), 5, func(r *Record) bool { return r.ID == 2 }, true)
		switch {
		case tc.want != nil:
			if got != nil || !errors.As(err, tc.want) {
				t.Errorf("%s: %+v, error %v, want %T", tc.name, got, err, tc.want)
			}
		case err != nil || got.ID != 5 || len(got.Records) != 1 || got.Records[0].ID != 2:
			t.Errorf("%s: %+v, %v", tc.name, got, err)
		}
	}
}
