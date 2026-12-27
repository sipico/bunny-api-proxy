package proxy

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// namedTXTRequest is scopedTXTRequest for a token that may only use these names.
func namedTXTRequest(method, path, body string, params map[string]string, names ...string) *http.Request {
	r := scopedTXTRequest(method, path, strings.NewReader(body), params)
	return r.WithContext(auth.WithPermissions(r.Context(), []*storage.Permission{{
		ZoneID: 1, AllowedActions: []string{"add_record", "update_record"}, RecordTypes: []string{"TXT"},
		RecordNames: names,
	}}))
}

// TestUpdateRecord_Scoped checks the parts of an update by a scoped token that
// depend on the zone: the new name, and the admin-only fields. A refused
// update never reaches bunny.net.
func TestUpdateRecord_Scoped(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, recordID, body string
		status               int
		answer               string // part of it
	}{
		{"allowed", "10", `{"Name":"_acme-challenge","Value":"x"}`, http.StatusNoContent, ""},
		{"without a name", "10", `{"Value":"x"}`, http.StatusNoContent, ""},
		{"another name", "10", `{"Name":"www","Value":"x"}`, http.StatusForbidden, "permission denied"},
		{"allowed, with a subdomain", "10", `{"Name":"_acme-challenge.www"}`, http.StatusNoContent, ""},
		{"the domain in the name", "10", `{"Name":"_acme-challenge.example.com"}`, http.StatusForbidden, "permission denied"},
		{"another name, record not in the zone", "99", `{"Name":"www"}`, http.StatusForbidden, "permission denied"},
		{"record with another name", "12", `{"Value":"x"}`, http.StatusNotFound, "resource not found"},
		{"admin-only field with the value of the record", "10", `{"Accelerated":false}`, http.StatusNoContent, ""},
		{"admin-only fields changed", "10", `{"Accelerated":true,"MonitorType":1}`, http.StatusBadRequest,
			"Only an admin token may set these fields: Accelerated, MonitorType."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var sent *bunny.AddRecordRequest
			h := NewHandler(&mockBunnyClient{
				getZoneFunc: func(context.Context, int64) (*bunny.Zone, error) {
					zone := zoneWithTXTAndA()
					zone.Records = append(zone.Records, bunny.Record{ID: 12, Type: 3, Name: new("www"), Value: new("v")})
					return zone, nil
				},
				updateRecordFunc: func(_ context.Context, _, _ int64, req *bunny.AddRecordRequest) (*bunny.Record, error) {
					sent = req
					return nil, nil
				},
			}, slog.New(slog.DiscardHandler))
			w := httptest.NewRecorder()
			h.HandleUpdateRecord(w, namedTXTRequest(http.MethodPost, "/dnszone/1/records/"+tt.recordID, tt.body,
				map[string]string{"zoneID": "1", "recordID": tt.recordID}, "_acme-challenge", "_acme-challenge.*"))
			if w.Code != tt.status || !strings.Contains(w.Body.String(), tt.answer) {
				t.Errorf("answer %d %s, want %d %q", w.Code, w.Body, tt.status, tt.answer)
			}
			if (sent != nil) != (tt.status == http.StatusNoContent) {
				t.Errorf("sent to bunny.net: %+v", sent)
			}
			if sent != nil && sent.Accelerated != nil {
				t.Error("an admin-only field was sent to bunny.net")
			}
		})
	}
}

// TestAnswerRecord checks what a token sees of the record that bunny.net
// returns after an add or an update.
func TestAnswerRecord(t *testing.T) {
	t.Parallel()
	record := func(recordType int, name *string) *bunny.Record {
		return &bunny.Record{ID: 10, Type: recordType, Name: name, LinkName: new("other resource"),
			EnviromentalVariables: []bunny.RecordVariable{{Name: new("KEY"), Value: new("secret")}}}
	}
	params := map[string]string{"zoneID": "1"}
	admin := newTestRequest(http.MethodPut, "/dnszone/1/records", nil, params)
	anyName := scopedTXTRequest(http.MethodPut, "/dnszone/1/records", nil, params)
	oneName := namedTXTRequest(http.MethodPut, "/dnszone/1/records", "", params, "_acme-challenge")
	zoneItself := namedTXTRequest(http.MethodPut, "/dnszone/1/records", "", params, "@")

	for _, tt := range []struct {
		name          string
		r             *http.Request
		zoneID        int64
		record        *bunny.Record
		wrong, hidden bool // an error; the fields about other resources are left out
	}{
		{"admin sees everything", admin, 1, record(0, new("www")), false, false},
		{"no record in the answer", anyName, 1, nil, false, false},
		{"own record", anyName, 1, record(3, new("www")), false, true},
		{"own record of the zone itself", anyName, 1, record(3, nil), false, true},
		{"another type", anyName, 1, record(0, new("www")), true, false},
		{"another zone", anyName, 2, record(3, new("www")), true, false},
		{"own name", oneName, 1, record(3, new("_acme-challenge")), false, true},
		{"another name", oneName, 1, record(3, new("www")), true, false},
		{"only the zone itself", zoneItself, 1, record(3, nil), false, true},
		{"the zone itself is another name", oneName, 1, record(3, nil), true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := answerRecord(tt.r, tt.zoneID, tt.record, http.StatusCreated)
			if tt.wrong {
				w := httptest.NewRecorder()
				if got != nil || err == nil {
					t.Fatalf("got %+v, %v, want an error", got, err)
				}
				handleBunnyError(w, tt.r, err)
				checkError(t, w, http.StatusBadGateway, "bunny.net returned an unexpected answer (HTTP 201). "+mayHaveBeenApplied)
				return
			}
			if err != nil || (got == nil) != (tt.record == nil) {
				t.Fatalf("got %+v, %v", got, err)
			}
			if got == nil {
				return
			}
			if got.ID != 10 || (got.LinkName == nil) != tt.hidden || (got.EnviromentalVariables == nil) != tt.hidden {
				t.Errorf("got %+v, fields left out: want %v", got, tt.hidden)
			}
			if (got.Name == nil) != (tt.record.Name == nil) {
				t.Errorf("name = %v, want the one of bunny.net", got.Name)
			}
		})
	}
}
