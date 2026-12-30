package switchyard

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Einlanzerous/purser/internal/connector"
)

// A NewOnly invite (SERV-551) stops at the create conflict: no lookup, no token
// for the existing user, no project membership.
func TestProvision_NewOnlyRefusesAnExistingUser(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusConflict)
	}))
	defer srv.Close()
	c, err := New(Config{BaseURL: srv.URL, Token: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Provision(context.Background(), connector.Input{
		PersonName: "Ada", Email: "ada@example.com", NewOnly: true,
		Projects: []connector.ProjectGrant{{Key: "*", Role: "user"}},
	})
	if !errors.Is(err, connector.ErrAccountExists) || res.Secret != "" {
		t.Fatalf("secret=%v, err %v", res.Secret != "", err)
	}
	if len(calls) != 1 || calls[0] != "POST /v1/users" {
		t.Errorf("calls = %v, want the create alone", calls)
	}
}
