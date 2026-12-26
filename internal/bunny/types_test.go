package bunny

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func TestBunnyTime_UnmarshalJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{
			name:    "RFC3339 with Z timezone",
			input:   `"2026-02-03T14:07:45Z"`,
			wantErr: false,
		},
		{
			name:    "RFC3339 with offset timezone",
			input:   `"2026-02-03T14:07:45+01:00"`,
			wantErr: false,
		},
		{
			name:    "bunny.net format without timezone (treated as UTC)",
			input:   `"2026-02-03T14:07:45"`,
			wantErr: false,
		},
		{
			name:    "null value",
			input:   `null`,
			wantErr: false,
		},
		{
			name:    "empty string",
			input:   `""`,
			wantErr: false,
		},
		{
			name:    "invalid format",
			input:   `"invalid-timestamp"`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var bt BunnyTime
			err := json.Unmarshal([]byte(tt.input), &bt)
			if (err != nil) != tt.wantErr {
				t.Errorf("UnmarshalJSON() error = %v, wantErr %v", err, tt.wantErr)
			}

			// Verify that timezone-less format is treated as UTC
			if !tt.wantErr && tt.input == `"2026-02-03T14:07:45"` {
				if bt.Location() != time.UTC {
					t.Errorf("Expected timezone-less timestamp to be parsed as UTC, got %v", bt.Location())
				}
			}
		})
	}
}

// FuzzBunnyTime_UnmarshalJSON: what Go's own time.Time reads, BunnyTime reads
// too, as the same time. It also reads a time without a zone, as UTC. What it
// has read, it writes in a form that it reads as the same time again.
//
// Run it with: go test -fuzz FuzzBunnyTime_UnmarshalJSON ./internal/bunny
func FuzzBunnyTime_UnmarshalJSON(f *testing.F) {
	for _, seed := range []string{
		`"2026-02-03T14:07:45Z"`, `"2026-02-03T14:07:45+01:00"`, `"2026-02-03T14:07:45"`, `"2026-02-03T14:07:45.1234567"`,
		`"2026-12-25T22:10:46.2927635+00:00"`, `"0001-01-01T00:00:00"`, `"9999-12-31T23:59:59.9999999"`, `"2026-02-30T00:00:00"`,
		`null`, `""`, `"null"`, `"invalid"`, `"2026-02-03"`, `2026`, `{}`, `[]`, `true`, `"`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if !json.Valid(data) {
			t.Skip("never reaches UnmarshalJSON")
		}
		var got BunnyTime
		err := json.Unmarshal(data, &got)

		var want time.Time
		wantErr := json.Unmarshal(data, &want)
		if text := bytes.TrimSpace(data); wantErr != nil && text[0] == '"' {
			wantErr = json.Unmarshal(append(append([]byte{}, text[:len(text)-1]...), `Z"`...), &want)
		}
		if wantErr == nil && (err != nil || !got.Equal(want)) {
			t.Fatalf("%q: BunnyTime %v (%v), time.Time %v", data, got, err, want)
		}
		if err != nil {
			return
		}

		written, err := json.Marshal(got)
		if err != nil {
			return // a zone offset that JSON does not allow
		}
		var again BunnyTime
		if err := json.Unmarshal(written, &again); err != nil || !again.Equal(got.Time) {
			t.Errorf("%q was read as %v, written as %s, and read as %v (%v)", data, got, written, again, err)
		}
	})
}

func TestBunnyTime_UnmarshalJSON_InStruct(t *testing.T) {
	t.Parallel()
	// Test that BunnyTime works correctly when unmarshaling a full Zone
	zoneJSON := `{
		"Id": 123,
		"Domain": "example.com",
		"Records": [],
		"DateModified": "2026-02-03T14:07:45",
		"DateCreated": "2026-02-03T13:00:00Z",
		"NameserversDetected": true,
		"CustomNameserversEnabled": false,
		"Nameserver1": "ns1.example.com",
		"Nameserver2": "ns2.example.com",
		"SoaEmail": "admin@example.com",
		"LoggingEnabled": false,
		"LoggingIPAnonymizationEnabled": false,
		"LogAnonymizationType": 0,
		"DnsSecEnabled": false,
		"CertificateKeyType": 0
	}`

	var zone Zone
	if err := json.Unmarshal([]byte(zoneJSON), &zone); err != nil {
		t.Fatalf("Failed to unmarshal zone: %v", err)
	}

	// Verify DateModified (no timezone) was treated as UTC
	if zone.DateModified.Location() != time.UTC {
		t.Errorf("Expected DateModified to be UTC, got %v", zone.DateModified.Location())
	}

	// Verify DateCreated (with Z timezone) was parsed correctly
	if zone.DateCreated.Location() != time.UTC {
		t.Errorf("Expected DateCreated to be UTC, got %v", zone.DateCreated.Location())
	}

	// Verify the actual timestamp values
	expectedModified := time.Date(2026, 2, 3, 14, 7, 45, 0, time.UTC)
	if !zone.DateModified.Equal(expectedModified) {
		t.Errorf("DateModified = %v, want %v", zone.DateModified, expectedModified)
	}

	expectedCreated := time.Date(2026, 2, 3, 13, 0, 0, 0, time.UTC)
	if !zone.DateCreated.Equal(expectedCreated) {
		t.Errorf("DateCreated = %v, want %v", zone.DateCreated, expectedCreated)
	}
}

// What ParseRecordRequest reads is what AddRecord and UpdateRecord send.
func TestParseRecordRequest(t *testing.T) {
	t.Parallel()
	for body, want := range map[string]string{
		`{"Type":3,"Ttl":0,"Tag":"","EnviromentalVariables":[]}`: `{"Type":3,"Ttl":0,"Tag":"","EnviromentalVariables":[]}`,
		`{"type":0,"TYPE":3}`:                       `{"Type":3}`,
		`{"Type":3,"Name":null,"Unknown":1,"Id":5}`: `{"Type":3}`,
		`null`:                 `{}`,
		`{"Type":3}{"Type":0}`: "",
		`{"Type":"TXT"}`:       "",
		``:                     "",
	} {
		req, err := ParseRecordRequest([]byte(body))
		if want == "" {
			if err == nil {
				t.Errorf("%s: want an error", body)
			}
			continue
		}
		if sent, _ := json.Marshal(req); err != nil || string(sent) != want {
			t.Errorf("%s: sends %s (%v), want %s", body, sent, err, want)
		}
	}
}

// TestIsKeyRefusal: only a 403 with bunny.net's own error key is about the
// API key.
func TestIsKeyRefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&APIError{StatusCode: 403, ErrorKey: "scopedApiKey.forbidden"}, true},
		{fmt.Errorf("get zone: %w", &APIError{StatusCode: 403, ErrorKey: "ScopedApiKey.Forbidden"}), true},
		{&APIError{StatusCode: 403}, false},
		{&APIError{StatusCode: 403, ErrorKey: "gateway"}, false},
		{&APIError{StatusCode: 400, ErrorKey: "scopedApiKey.forbidden"}, false},
		{ErrForbidden, false},
		{nil, false},
	} {
		if got := IsKeyRefusal(tc.err); got != tc.want {
			t.Errorf("IsKeyRefusal(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
