package argosy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Einlanzerous/purser/internal/connector"
)

// A NewOnly invite (SERV-551) reports a conflict as a failure, so no account is
// recorded. The CLI path still treats it as already provisioned.
func TestProvision_NewOnlyRefusesAnExistingAccount(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
	}))
	defer srv.Close()
	c, err := New(Config{BaseURL: srv.URL, ProvisionToken: "provision"})
	if err != nil {
		t.Fatal(err)
	}
	in := connector.Input{PersonName: "Ada", Email: "ada@example.com", NewOnly: true}
	if _, err := c.Provision(context.Background(), in); !errors.Is(err, connector.ErrAccountExists) {
		t.Errorf("NewOnly: %v", err)
	}
	in.NewOnly = false
	if _, err := c.Provision(context.Background(), in); err != nil {
		t.Errorf("without NewOnly: %v", err)
	}
}
