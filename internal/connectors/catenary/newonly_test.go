package catenary

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Einlanzerous/purser/internal/connector"
)

// A NewOnly invite (SERV-551) must not touch an account that exists: ensure
// would hand out a token for it, and reactivate a deactivated one.
func TestProvision_NewOnlyRefusesAnExistingAccount(t *testing.T) {
	for _, status := range []string{"active", "deactivated"} {
		t.Run(status, func(t *testing.T) {
			fake := newFake(testToken)
			srv := fake.start()
			defer srv.Close()
			fake.seed("ada@example.com", "ada", "Ada").Status = status
			c, err := New(Config{BaseURL: srv.URL, ProvisionToken: testToken})
			if err != nil {
				t.Fatal(err)
			}
			res, err := c.Provision(context.Background(), connector.Input{Email: "Ada@Example.com", NewOnly: true})
			if !errors.Is(err, connector.ErrAccountExists) || res.Secret != "" {
				t.Fatalf("got a secret=%v, err %v", res.Secret != "", err)
			}
			if slices.Contains(fake.Calls, "POST /accounts") {
				t.Errorf("a POST was sent: %v", fake.Calls)
			}
			if got := fake.account("ada@example.com").Status; got != status {
				t.Errorf("status %q, want it left %q", got, status)
			}

			// The CLI path behaves as before.
			if res, err := c.Provision(context.Background(), connector.Input{Email: "ada@example.com"}); err != nil || res.Secret == "" {
				t.Errorf("without NewOnly: err %v", err)
			}
		})
	}
}

func TestProvision_NewOnlyCreatesAnAccountThatIsNew(t *testing.T) {
	fake := newFake(testToken)
	srv := fake.start()
	defer srv.Close()
	c, err := New(Config{BaseURL: srv.URL, ProvisionToken: testToken})
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Provision(context.Background(), connector.Input{Email: "ada@example.com", NewOnly: true})
	if err != nil || res.Secret == "" {
		t.Fatalf("err %v", err)
	}
}

// The account appears between the lookup and the create: the token the answer
// carries is thrown away. So is one from an answer that names no outcome.
func TestProvision_NewOnlyDiscardsATokenForAnAccountItDidNotCreate(t *testing.T) {
	for _, outcome := range []string{"existing", "reactivated", ""} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				writeErr(w, http.StatusNotFound, "no such account")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"account": map[string]any{"id": "a-1"}, "enrollment_token": mintToken(), "outcome": outcome,
			})
		}))
		c, err := New(Config{BaseURL: srv.URL, ProvisionToken: testToken})
		if err != nil {
			t.Fatal(err)
		}
		res, err := c.Provision(context.Background(), connector.Input{Email: "ada@example.com", NewOnly: true})
		if !errors.Is(err, connector.ErrAccountExists) || res.Secret != "" {
			t.Errorf("outcome %q: secret=%v, err %v", outcome, res.Secret != "", err)
		}
		srv.Close()
	}
}

// A lookup that fails is not "no such account".
func TestProvision_NewOnlyDoesNotCreateWhenTheLookupFails(t *testing.T) {
	posted := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posted = posted || r.Method == http.MethodPost
		writeErr(w, http.StatusInternalServerError, "down")
	}))
	defer srv.Close()
	c, err := New(Config{BaseURL: srv.URL, ProvisionToken: testToken})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Provision(context.Background(), connector.Input{Email: "ada@example.com", NewOnly: true}); err == nil || posted {
		t.Errorf("err %v, posted %v", err, posted)
	}
}
