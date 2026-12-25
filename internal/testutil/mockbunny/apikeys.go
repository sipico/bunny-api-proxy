package mockbunny

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// The /apikey/scoped endpoints, for the account key only, following
// bunny.net's spec (docs/bunny-api-official-docs/openapi-v3.json).

const zoneResource = "dnszone"

type scopedPermissionInfo struct {
	WildcardOnly bool `json:"WildcardOnly"`
}

type scopedResourceInfo struct {
	DisplayName string                          `json:"DisplayName"`
	Description string                          `json:"Description"`
	Permissions map[string]scopedPermissionInfo `json:"Permissions"`
}

// scopedResources is the answer of GET /apikey/scoped/permissions, for the
// products the mock knows. That only DnsZone.Create is "wildcard only" (needs
// a key for all zones) is our assumption: the spec shows no values.
var scopedResources = map[string]scopedResourceInfo{
	zoneResource: {DisplayName: "DNS", Permissions: map[string]scopedPermissionInfo{
		PermissionRead: {}, PermissionUpdate: {}, PermissionCreate: {WildcardOnly: true},
		PermissionDelete: {}, PermissionStatistics: {},
	}},
	"pullzone": {DisplayName: "CDN", Permissions: map[string]scopedPermissionInfo{
		"PullZone.Read": {}, "PullZone.Update": {},
	}},
}

type scopedResourceName struct {
	ID   string  `json:"Id"`
	Name *string `json:"Name"`
}

type scopedKeyResponse struct {
	ID          string                          `json:"Id"`
	Name        string                          `json:"Name"`
	Expiry      *time.Time                      `json:"Expiry"`
	Permissions []string                        `json:"Permissions"`
	Resources   map[string][]scopedResourceName `json:"Resources"`
	GlobalAllow bool                            `json:"GlobalAllow"`
}

// SetScopedKeyLimit makes POST /apikey/scoped refuse more than n keys.
// 0 means no limit. This method is thread-safe.
func (s *Server) SetScopedKeyLimit(n int) {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	s.state.scopedKeyLimit = n
}

func (s *Server) handleScopedKeyPermissions(w http.ResponseWriter, _ *http.Request) {
	writeJSONBody(w, http.StatusOK, scopedResources)
}

func (s *Server) handleListScopedKeys(w http.ResponseWriter, _ *http.Request) {
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()
	items := []scopedKeyResponse{}
	for _, k := range s.state.scopedKeys {
		if k == nil {
			continue
		}
		item := scopedKeyResponse{ID: k.id, Name: k.name, Permissions: []string{}, Resources: map[string][]scopedResourceName{}}
		if !k.ExpiresAt.IsZero() {
			item.Expiry = &k.ExpiresAt
		}
		for _, p := range k.Permissions {
			item.Permissions = append(item.Permissions, strings.ToLower(p))
		}
		for typ, ids := range k.resources {
			for _, id := range ids {
				item.Resources[typ] = append(item.Resources[typ], scopedResourceName{ID: id})
			}
		}
		items = append(items, item)
	}
	slices.SortFunc(items, func(a, b scopedKeyResponse) int { return cmp.Compare(a.ID, b.ID) })
	writeJSONBody(w, http.StatusOK, map[string]any{
		"Items": items, "CurrentPage": 1, "TotalItems": len(items), "HasMoreItems": false,
	})
}

func (s *Server) handleCreateScopedKey(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string
		Expiry      time.Time
		Permissions []string
		Resources   map[string][]string
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" {
		writeKeyError(w, http.StatusBadRequest, "model.invalid", "The request is invalid.")
		return
	}
	key := &ScopedKey{Permissions: req.Permissions, ExpiresAt: req.Expiry, name: req.Name, resources: req.Resources}
	if !key.fillZones() || (!req.Expiry.IsZero() && !req.Expiry.After(time.Now())) {
		writeKeyError(w, http.StatusBadRequest, "scopedapikey.validation", "The scoped API key is not valid.")
		return
	}

	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	count := 0
	for _, k := range s.state.scopedKeys {
		if k == nil {
			continue
		}
		count++
		if strings.EqualFold(k.name, strings.TrimSpace(req.Name)) {
			writeKeyError(w, http.StatusBadRequest, "scopedapikey.duplicate_name", "A key with this name already exists.")
			return
		}
	}
	if s.state.scopedKeyLimit > 0 && count >= s.state.scopedKeyLimit {
		writeKeyError(w, http.StatusBadRequest, "scopedapikey.limit_reached", "The scoped API key limit was reached.")
		return
	}
	key.id = rand.Text()
	key.Key = "bnyscpd_" + rand.Text()
	s.state.scopedKeys[key.Key] = key
	writeJSONBody(w, http.StatusOK, map[string]string{"Id": key.id, "Key": key.Key})
}

// fillZones checks the permissions and resources and derives ZoneIDs. It
// reports false when one of them does not exist.
func (k *ScopedKey) fillZones() bool {
	for _, p := range k.Permissions {
		known := false
		for _, info := range scopedResources {
			_, ok := info.Permissions[p]
			known = known || ok
		}
		if !known {
			return false
		}
	}
	for typ := range k.resources {
		if _, ok := scopedResources[typ]; !ok {
			return false
		}
	}
	zones := k.resources[zoneResource]
	k.noZones = len(zones) == 0
	if slices.Contains(zones, "*") {
		return true
	}
	for _, z := range zones {
		id, err := strconv.ParseInt(z, 10, 64)
		if err != nil {
			return false
		}
		k.ZoneIDs = append(k.ZoneIDs, id)
	}
	return true
}

func (s *Server) handleDeleteScopedKey(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	for key, k := range s.state.scopedKeys {
		if k != nil && k.id == id {
			s.state.scopedKeys[key] = nil // see RevokeScopedKey
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	writeKeyError(w, http.StatusNotFound, "scopedapikey.not_found", "The scoped API key was not found.")
}

func writeKeyError(w http.ResponseWriter, status int, key, message string) {
	writeJSONBody(w, status, ErrorResponse{ErrorKey: key, Message: message})
}

func writeJSONBody(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	//nolint:errcheck // Test responses are best effort
	json.NewEncoder(w).Encode(body)
}
