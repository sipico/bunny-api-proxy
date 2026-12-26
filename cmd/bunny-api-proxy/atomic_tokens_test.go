package main

// Creating and deleting tokens is atomic (issue #471): requests at the same
// time, through the real stack with a database file. For clients that
// disconnect, see internal/admin/atomic_test.go.

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/config"
	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

const newAdminBody = `{"name":"admin","is_admin":true}`

// atTheSameTime runs all requests together and returns their status codes.
func atTheSameTime(requests ...func() int) []int {
	statuses := make([]int, len(requests))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, request := range requests {
		wg.Go(func() {
			<-start
			statuses[i] = request()
		})
	}
	close(start)
	wg.Wait()
	return statuses
}

// adminIDs returns the IDs of the admin tokens in the database.
func (e *matrixEnv) adminIDs(t *testing.T) []int64 {
	t.Helper()
	tokens, err := e.store.ListTokens(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, token := range tokens {
		if token.IsAdmin {
			ids = append(ids, token.ID)
		}
	}
	return ids
}

// TestAtomicTokens_AdminsDeleteEachOther: without an admin token, the proxy
// would accept the bunny.net key of its configuration again.
func TestAtomicTokens_AdminsDeleteEachOther(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newMatrixEnv(t)
	ids := e.adminIDs(t)
	if len(ids) != 1 {
		t.Fatalf("admin tokens %v, want one", ids)
	}
	first := createdToken{ID: ids[0], Token: e.tokens[roleAdmin]}
	for round := range 100 {
		second := e.createToken(t, first.Token, newAdminBody)
		e.tokens["first"], e.tokens["second"] = first.Token, second.Token
		statuses := atTheSameTime(
			func() int { return e.deleteToken("first", second.ID) },
			func() int { return e.deleteToken("second", first.ID) },
		)
		left := e.adminIDs(t)
		if len(left) != 1 {
			t.Fatalf("round %d: admin tokens %v after the answers %v, want one", round, left, statuses)
		}
		deleted := slices.Index(statuses, http.StatusNoContent)
		if deleted < 0 || (statuses[1-deleted] != http.StatusConflict && statuses[1-deleted] != http.StatusUnauthorized) {
			t.Fatalf("round %d: answers %v, want one 204 and one 409 or 401", round, statuses)
		}
		if left[0] == second.ID {
			first = second
		}
	}
}

func (e *matrixEnv) deleteToken(role string, id int64) int {
	status, _ := e.do(role, http.MethodDelete, fmt.Sprintf("/admin/api/tokens/%d", id), "")
	return status
}

// TestAtomicTokens_Bootstrap: only one request with the bunny.net key can
// create a token. The others get the same answer as after the bootstrap.
func TestAtomicTokens_Bootstrap(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	mock := mockbunny.New()
	t.Cleanup(mock.Close)
	zone := mock.AddZone("bootstrap.example")
	for round := range 20 {
		c, err := initializeComponents(&config.Config{LogLevel: "error", DatabasePath: t.TempDir() + "/proxy.db",
			BunnyAPIURL: mock.URL(), BunnyAPIKey: matrixMasterKey})
		if err != nil {
			t.Fatal(err)
		}
		e := &matrixEnv{handler: c.mainRouter, store: c.store, tokens: map[string]string{"bootstrap": matrixMasterKey}}
		create := func(body string) func() int {
			return func() int {
				status, answer := e.do("bootstrap", http.MethodPost, "/admin/api/tokens", body)
				if status == http.StatusUnauthorized && string(answer) != `{"error":"invalid_credentials","message":"Invalid token"}`+"\n" {
					t.Errorf("round %d: 401 with %q, want the answer for any invalid key", round, answer)
				}
				return status
			}
		}
		const admins = 6
		requests := make([]func() int, 0, 2*admins)
		for range admins {
			requests = append(requests, create(newAdminBody), create(newTokenBody(zone)))
		}
		statuses := atTheSameTime(requests...)
		created := 0
		for i, status := range statuses {
			isAdmin := i%2 == 0
			switch {
			case isAdmin && status == http.StatusCreated:
				created++
			case status == http.StatusUnauthorized:
			case !isAdmin && status == http.StatusUnprocessableEntity: // before the first admin token
			default:
				t.Errorf("round %d: request %d (admin token: %v) got %d", round, i, isAdmin, status)
			}
		}
		tokens, err := e.store.ListTokens(t.Context())
		if err != nil || created != 1 || len(tokens) != 1 || !tokens[0].IsAdmin {
			t.Errorf("round %d: %d admin tokens created, %d tokens stored (%v), want one admin token", round, created, len(tokens), err)
		}
		if err := c.store.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestAtomicTokens_DeletedDuringZoneCheck deletes the token while a request
// to add a permission waits for bunny.net.
func TestAtomicTokens_DeletedDuringZoneCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTimeoutProxy(t, "error", answerAfter(2*time.Second, http.StatusOK, `{"Id":5}`))
		var status int
		var body string
		done := make(chan struct{})
		go func() {
			defer close(done)
			status, body, _ = p.do(t, p.admin, http.MethodPost, "/admin/api/tokens/2/permissions", newPermissionBody(5))
		}()
		time.Sleep(time.Second)
		if status, body, err := p.do(t, p.admin, http.MethodDelete, "/admin/api/tokens/2", ""); status != http.StatusNoContent {
			t.Errorf("delete: %d %s (%v)", status, body, err)
		}
		<-done
		if status != http.StatusNotFound || !strings.Contains(body, "Token not found") {
			t.Errorf("%d %s, want 404 as for any token that does not exist", status, body)
		}
	})
}

// TestAtomicTokens_InvalidZones: nothing is stored.
func TestAtomicTokens_InvalidZones(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newMatrixEnv(t)
	before, err := e.store.ListTokens(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, zones := range [][]int64{{0}, {-1}, {e.allowedZone, 0}} {
		status, body := e.do(roleAdmin, http.MethodPost, "/admin/api/tokens", newTokenBody(zones...))
		if status != http.StatusBadRequest || !strings.Contains(string(body), "Zone IDs must be greater than 0") {
			t.Errorf("zones %v: %d %s, want 400", zones, status, body)
		}
	}
	if after, err := e.store.ListTokens(t.Context()); err != nil || len(after) != len(before) {
		t.Errorf("%d tokens (%v), want the %d from before", len(after), err, len(before))
	}
}
