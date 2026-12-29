package invite

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Einlanzerous/purser/internal/connector"
	"github.com/Einlanzerous/purser/internal/connectors/catenary"
	"github.com/Einlanzerous/purser/internal/model"
	"github.com/Einlanzerous/purser/internal/store"
)

func (s *fakeStore) RecordReissue(_ context.Context, accountID uuid.UUID, secretHash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, a := range s.accounts {
		if a.ID == accountID && a.Status == model.AccountActive {
			a.SecretHash = secretHash
			s.accounts[k] = a
			return nil
		}
	}
	return store.ErrNotFound
}

const (
	reissueEmail = "ada@example.com"
	reissueToken = "fake-enrollment-token-for-tests-only"
	recordedID   = "cat-account-1"
)

// catenaryWire stands in for the HTTP surface underneath the real connector, so
// these tests see every request that would leave the process.
type catenaryWire struct {
	getStatus  int
	getBody    string
	getErr     error
	postStatus int
	postBody   string
	onPost     func()
	methods    []string
}

func activeWire() *catenaryWire {
	return &catenaryWire{
		getStatus:  200,
		getBody:    `{"id":"` + recordedID + `","handle":"ada","status":"active"}`,
		postStatus: 200,
		postBody:   ensureBody(recordedID, "active", "existing", reissueToken),
	}
}

func ensureBody(id, status, outcome, token string) string {
	return `{"account":{"id":"` + id + `","handle":"ada","status":"` + status + `"},` +
		`"enrollment_token":"` + token + `","enrollment_expires_at":"2030-01-02T03:04:05.000Z",` +
		`"outcome":"` + outcome + `"}`
}

func (w *catenaryWire) RoundTrip(r *http.Request) (*http.Response, error) {
	w.methods = append(w.methods, r.Method)
	status, body := w.getStatus, w.getBody
	if r.Method == http.MethodPost {
		status, body = w.postStatus, w.postBody
		if w.onPost != nil {
			w.onPost()
		}
	} else if w.getErr != nil {
		return nil, w.getErr
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

type fakeMailer struct {
	to, subject, body string
	sends             int
	err               error
}

func (m *fakeMailer) Send(_ context.Context, to, subject, body string) error {
	m.to, m.subject, m.body = to, subject, body
	m.sends++
	return m.err
}

// reissueFixture is a person with an active Catenary account on both sides.
func reissueFixture(t *testing.T, wire *catenaryWire, mailer Emailer) (*Service, *fakeStore, string) {
	t.Helper()
	cat, err := catenary.New(catenary.Config{
		BaseURL: "http://catenary.invalid", ProvisionToken: "not-a-real-provisioning-token",
		HTTPClient: &http.Client{Transport: wire},
	})
	if err != nil {
		t.Fatal(err)
	}
	reg := connector.NewRegistry(cat,
		&fakeConn{key: "switchyard", display: "Switchyard"})
	st := seededStore(t, newFakeStore(), reg)
	p, _, err := st.InsertPersonIfAbsent(context.Background(), "Ada Lovelace", reissueEmail, model.PersonHuman)
	if err != nil {
		t.Fatal(err)
	}
	acct, err := st.UpsertAccount(context.Background(), model.Account{
		PersonID: p.ID, ServiceID: st.services["catenary"].ID, ExternalID: recordedID,
		Username: "ada", SecretHash: "old-hash", Status: model.AccountActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	return New(st, reg, mailer), st, keyOf(acct.PersonID, acct.ServiceID)
}

func reissueReq() ReissueRequest {
	return ReissueRequest{Email: "Ada@Example.com", Service: "catenary"}
}

func TestReissue_CopyPaste(t *testing.T) {
	wire := activeWire()
	svc, st, key := reissueFixture(t, wire, nil)

	res, err := svc.Reissue(context.Background(), reissueReq())
	if err != nil {
		t.Fatalf("Reissue: %v", err)
	}
	if want := []string{"GET", "POST"}; !slices.Equal(wire.methods, want) {
		t.Errorf("calls = %v, want %v", wire.methods, want)
	}
	for _, want := range []string{reissueToken, "replaces any earlier invitation", "expires 2030-01-02 03:04 UTC"} {
		if !strings.Contains(res.CredentialBlock, want) {
			t.Errorf("block lacks %q:\n%s", want, res.CredentialBlock)
		}
	}
	if got := st.accounts[key].SecretHash; got != hashSecret(reissueToken) {
		t.Errorf("secret_hash = %q, want the hash of the new token", got)
	}
	if len(st.invites) != 0 || len(st.tasks) != 0 {
		t.Errorf("reissue wrote %d invites and %d tasks, want none", len(st.invites), len(st.tasks))
	}
}

func TestReissue_Email(t *testing.T) {
	mailer := &fakeMailer{}
	svc, _, _ := reissueFixture(t, activeWire(), mailer)
	req := reissueReq()
	req.Delivery = model.DeliverEmail

	res, err := svc.Reissue(context.Background(), req)
	if err != nil {
		t.Fatalf("Reissue: %v", err)
	}
	if mailer.sends != 1 || mailer.to != reissueEmail || !strings.Contains(mailer.body, reissueToken) {
		t.Errorf("sends=%d to=%q, want one mail to the person carrying the token", mailer.sends, mailer.to)
	}
	if strings.Contains(mailer.subject, reissueToken) {
		t.Error("token in the subject")
	}
	if !res.Delivered || res.CredentialBlock != "" {
		t.Errorf("delivered=%v block=%q, want delivered and no block to print", res.Delivered, res.CredentialBlock)
	}
}

// Every refusal must happen without a POST: on Catenary, the POST reactivates.
func TestReissue_RefusesWithoutPOST(t *testing.T) {
	setAccount := func(status model.AccountStatus) func(*fakeStore, string, *catenaryWire, *ReissueRequest) {
		return func(st *fakeStore, key string, _ *catenaryWire, _ *ReissueRequest) {
			a := st.accounts[key]
			a.Status = status
			st.accounts[key] = a
		}
	}
	get := func(status int, body string) func(*fakeStore, string, *catenaryWire, *ReissueRequest) {
		return func(_ *fakeStore, _ string, w *catenaryWire, _ *ReissueRequest) {
			w.getStatus, w.getBody = status, body
		}
	}
	cases := []struct {
		name  string
		setup func(*fakeStore, string, *catenaryWire, *ReissueRequest)
	}{
		{"unknown person", func(_ *fakeStore, _ string, _ *catenaryWire, r *ReissueRequest) { r.Email = "nobody@example.com" }},
		{"no account row", func(st *fakeStore, key string, _ *catenaryWire, _ *ReissueRequest) { delete(st.accounts, key) }},
		{"Purser deprovisioned", setAccount(model.AccountDeprovisioned)},
		{"Purser stale", setAccount(model.AccountStale)},
		{"Catenary deactivated", get(200, `{"id":"`+recordedID+`","status":"deactivated"}`)},
		{"Catenary unknown status", get(200, `{"id":"`+recordedID+`","status":"suspended"}`)},
		{"Catenary empty answer", get(200, `{}`)},
		{"Catenary unreadable answer", get(200, `<html>`)},
		{"Catenary 404", get(404, `{"error":"no such account"}`)},
		{"Catenary 401", get(401, `{"error":"unauthorized"}`)},
		{"Catenary 500", get(500, ``)},
		{"Catenary unreachable", func(_ *fakeStore, _ string, w *catenaryWire, _ *ReissueRequest) {
			w.getErr = errors.New("connection refused")
		}},
		{"Catenary resolves another account", get(200, `{"id":"cat-account-2","status":"active"}`)},
		{"Catenary answers no id", get(200, `{"status":"active"}`)},
		{"unknown service", func(_ *fakeStore, _ string, _ *catenaryWire, r *ReissueRequest) { r.Service = "nope" }},
		{"service that cannot reissue", func(_ *fakeStore, _ string, _ *catenaryWire, r *ReissueRequest) { r.Service = "switchyard" }},
		{"bad email", func(_ *fakeStore, _ string, _ *catenaryWire, r *ReissueRequest) { r.Email = "ada" }},
		{"email without SMTP", func(_ *fakeStore, _ string, _ *catenaryWire, r *ReissueRequest) { r.Delivery = model.DeliverEmail }},
		{"unknown delivery", func(_ *fakeStore, _ string, _ *catenaryWire, r *ReissueRequest) { r.Delivery = "pigeon" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire := activeWire()
			svc, st, key := reissueFixture(t, wire, nil)
			req := reissueReq()
			tc.setup(st, key, wire, &req)
			before := st.accounts[key]

			res, err := svc.Reissue(context.Background(), req)
			if err == nil || res != nil {
				t.Fatalf("res=%v err=%v, want a refusal", res, err)
			}
			if slices.Contains(wire.methods, http.MethodPost) {
				t.Errorf("a refusal made a POST: %v", wire.methods)
			}
			if st.accounts[key] != before {
				t.Error("a refusal changed the account row")
			}
		})
	}
}

func TestReissue_UnconfiguredConnectorRefuses(t *testing.T) {
	reg := connector.NewRegistry(connector.NewUnavailable("catenary", "Catenary", "unset"))
	svc := New(seededStore(t, newFakeStore(), reg), reg, nil)
	if _, err := svc.Reissue(context.Background(), reissueReq()); !errors.Is(err, ErrReissueRefused) {
		t.Fatalf("err = %v, want ErrReissueRefused", err)
	}
}

// After the POST, anything that does not confirm the recorded account was active
// throughout withholds the token, and no error carries it.
func TestReissue_WithholdsAfterPOST(t *testing.T) {
	post := func(status int, body string) func(*fakeStore, string, *catenaryWire) {
		return func(_ *fakeStore, _ string, w *catenaryWire) { w.postStatus, w.postBody = status, body }
	}
	cases := []struct {
		name  string
		setup func(*fakeStore, string, *catenaryWire)
	}{
		{"reactivated", post(200, ensureBody(recordedID, "active", "reactivated", reissueToken))},
		{"created", post(201, ensureBody("cat-account-2", "active", "created", reissueToken))},
		{"unknown outcome", post(200, ensureBody(recordedID, "active", "merged", reissueToken))},
		{"another account", post(200, ensureBody("cat-account-2", "active", "existing", reissueToken))},
		{"not active", post(200, ensureBody(recordedID, "deactivated", "existing", reissueToken))},
		{"no token", post(200, ensureBody(recordedID, "active", "existing", ""))},
		{"unexpected status with a token in the body", post(202, reissueToken)},
		{"unreadable answer", post(200, reissueToken)},
		{"offboarded in Purser meanwhile", func(st *fakeStore, key string, w *catenaryWire) {
			w.onPost = func() {
				a := st.accounts[key]
				a.Status = model.AccountDeprovisioned
				st.accounts[key] = a
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire := activeWire()
			mailer := &fakeMailer{}
			svc, st, key := reissueFixture(t, wire, mailer)
			tc.setup(st, key, wire)
			req := reissueReq()
			req.Delivery = model.DeliverEmail

			res, err := svc.Reissue(context.Background(), req)
			if err == nil || res != nil {
				t.Fatalf("res=%v err=%v, want an error", res, err)
			}
			if strings.Contains(err.Error(), reissueToken) {
				t.Errorf("token in the error: %v", err)
			}
			if !strings.Contains(err.Error(), "may already be replaced") {
				t.Errorf("error does not say an invitation may be replaced: %v", err)
			}
			if mailer.sends != 0 {
				t.Error("a withheld token was emailed")
			}
			if st.accounts[key].SecretHash != "old-hash" {
				t.Error("a withheld token was recorded")
			}
		})
	}
}

func TestReissue_FailedEmailDoesNotLeakTheToken(t *testing.T) {
	svc, _, _ := reissueFixture(t, activeWire(), &fakeMailer{err: errors.New("relay down")})
	req := reissueReq()
	req.Delivery = model.DeliverEmail
	_, err := svc.Reissue(context.Background(), req)
	if err == nil || strings.Contains(err.Error(), reissueToken) {
		t.Fatalf("err = %v, want a failure without the token", err)
	}
}
