package store_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Einlanzerous/purser/internal/api"
	"github.com/Einlanzerous/purser/internal/apitoken"
	"github.com/Einlanzerous/purser/internal/connector"
	"github.com/Einlanzerous/purser/internal/invite"
	"github.com/Einlanzerous/purser/internal/model"
	"github.com/Einlanzerous/purser/internal/spinup"
	"github.com/Einlanzerous/purser/internal/store"
	"github.com/Einlanzerous/purser/internal/testdb"
)

func ownStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	pool, err := store.Connect(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return store.New(pool)
}

func issue(t *testing.T, st *store.Store, name string, scope model.TokenScope) string {
	t.Helper()
	value, err := apitoken.Generate(scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InsertAPIToken(context.Background(), name, scope, apitoken.Hash(value)); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestAPITokens(t *testing.T) {
	st := ownStore(t)
	ctx := context.Background()
	value := issue(t, st, "n8n", model.ScopeInvite)

	// The table holds the hash and nowhere the plaintext.
	var stored, whole string
	if err := st.Pool().QueryRow(ctx,
		`SELECT token_sha256, row_to_json(t)::text FROM api_token t`).Scan(&stored, &whole); err != nil {
		t.Fatal(err)
	}
	if stored != apitoken.Hash(value) || strings.Contains(whole, value) {
		t.Error("the row is not the hash alone")
	}

	// One live token per name and scope; another scope is another slot.
	second := apitoken.Hash(value + "x")
	if err := st.InsertAPIToken(ctx, "n8n", model.ScopeInvite, second); !errors.Is(err, store.ErrTokenExists) {
		t.Errorf("a second live invite token: %v", err)
	}
	issue(t, st, "n8n", model.ScopeRead)
	// No error quotes a hash.
	err := st.InsertAPIToken(ctx, "other", model.ScopeRead, apitoken.Hash(value))
	if err == nil || strings.Contains(err.Error(), apitoken.Hash(value)) {
		t.Errorf("duplicate hash: %v", err)
	}

	if err := st.RevokeAPIToken(ctx, "n8n", model.ScopeInvite); err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeAPIToken(ctx, "n8n", model.ScopeInvite); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("revoking twice: %v", err)
	}
	issue(t, st, "n8n", model.ScopeInvite) // the slot is free again

	list, err := st.ListAPITokens(ctx)
	if err != nil {
		t.Fatal(err)
	}
	digests, err := st.APITokenDigests(ctx)
	if err != nil {
		t.Fatal(err)
	}
	revoked := 0
	for _, d := range digests {
		if d.Revoked {
			revoked++
		}
	}
	if len(list) != 3 || len(digests) != 3 || revoked != 1 {
		t.Errorf("listed %d, digests %d, revoked %d", len(list), len(digests), revoked)
	}
}

type okConn struct{}

func (okConn) Key() string         { return "switchyard" }
func (okConn) DisplayName() string { return "Switchyard" }
func (okConn) Icon() string        { return "" }
func (okConn) Provision(context.Context, connector.Input) (connector.Result, error) {
	return connector.Result{ExternalID: "u-1"}, nil
}
func (okConn) Reconcile(context.Context, connector.Input) (connector.ReconcileResult, error) {
	return connector.ReconcileResult{}, nil
}
func (okConn) Deprovision(context.Context, connector.Input) error { return nil }

type okProv struct{ kind model.ResourceKind }

func (p okProv) Kind() model.ResourceKind { return p.kind }
func (p okProv) DisplayName() string      { return string(p.kind) }
func (p okProv) Inspect(context.Context, spinup.Target) (spinup.State, error) {
	return spinup.State{}, nil
}
func (p okProv) Ensure(context.Context, spinup.Target) (spinup.Resource, error) {
	return spinup.Resource{ExternalID: "id-" + string(p.kind)}, nil
}
func (p okProv) Teardown(context.Context, spinup.Target, model.ServiceResource) (spinup.Removal, error) {
	return spinup.Removal{}, nil
}

// Rows made over the API carry the token's name, rows made as the CLI carry
// cli, and a later change or teardown keeps created_by and moves changed_by.
// Through the real API, orchestrators and database.
func TestAttribution(t *testing.T) {
	st := ownStore(t)
	ctx := context.Background()
	reg := connector.NewRegistry(okConn{})
	if _, err := st.EnsureService(ctx, "switchyard", "Switchyard"); err != nil {
		t.Fatal(err)
	}
	svc := invite.New(st, reg, nil)
	spin := spinup.New(st, spinup.NewRegistry(
		okProv{model.ResourceDNSRecord}, okProv{model.ResourceAccessApp}, okProv{model.ResourceTunnelRoute}))
	srv := httptest.NewServer(api.New(svc, spin, st, api.Auth{Tokens: st}).Handler())
	t.Cleanup(srv.Close)

	inviter := issue(t, st, "inviter", model.ScopeInvite)
	reader := issue(t, st, "reader", model.ScopeRead)
	deployer := issue(t, st, "deployer", model.ScopeEdge)
	remover := issue(t, st, "remover", model.ScopeEdge)

	do := func(method, path, bearer, body string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out bytes.Buffer
		_, _ = io.Copy(&out, resp.Body)
		return resp.StatusCode, out.Bytes()
	}

	code, body := do("POST", "/v1/invites", inviter,
		`{"name":"Ada","email":"ada@example.com","services":["switchyard"]}`)
	if code != 200 {
		t.Fatalf("invite: %d %s", code, body)
	}
	var made struct {
		InviteID uuid.UUID `json:"invite_id"`
	}
	if err := json.Unmarshal(body, &made); err != nil {
		t.Fatal(err)
	}
	code, body = do("GET", "/v1/invites/"+made.InviteID.String(), reader, "")
	if code != 200 || !bytes.Contains(body, []byte(`"created_by":"inviter"`)) {
		t.Errorf("status: %d %s", code, body)
	}

	const host = "interlock.example.com"
	spec := `{"service":"interlock","hostname":"` + host + `","mode":"direct","upstream":"100.64.0.7","access":"self","apply":true}`
	if code, body := do("POST", "/v1/spinups", deployer, spec); code != 200 {
		t.Fatalf("spin-up: %d %s", code, body)
	}
	check := func(createdBy, changedBy string, status model.ResourceStatus) {
		t.Helper()
		rows, err := st.ServiceResourcesForHostname(ctx, host)
		if err != nil || len(rows) == 0 {
			t.Fatalf("rows: %d, %v", len(rows), err)
		}
		for _, r := range rows {
			if r.CreatedBy != createdBy || r.ChangedBy != changedBy || r.Status != status {
				t.Errorf("%s: created_by %q changed_by %q %s, want %q %q %s",
					r.Kind, r.CreatedBy, r.ChangedBy, r.Status, createdBy, changedBy, status)
			}
		}
	}
	check("deployer", "deployer", model.ResourceActive)

	// A later write, as the CLI makes it.
	rows, _ := st.ServiceResourcesForHostname(ctx, host)
	for _, r := range rows {
		if _, err := st.UpsertServiceResource(ctx, model.ActorCLI, r); err != nil {
			t.Fatal(err)
		}
	}
	check("deployer", "cli", model.ResourceActive)

	if code, body := do("POST", "/v1/teardowns", remover,
		`{"service":"interlock","hostname":"`+host+`","apply":true}`); code != 200 {
		t.Fatalf("teardown: %d %s", code, body)
	}
	check("deployer", "remover", model.ResourceRemoved)

	// A revoke reaches the next request, and revoking all never reopens /v1.
	for name, scope := range map[string]model.TokenScope{
		"inviter": model.ScopeInvite, "reader": model.ScopeRead,
		"deployer": model.ScopeEdge, "remover": model.ScopeEdge,
	} {
		if err := st.RevokeAPIToken(ctx, name, scope); err != nil {
			t.Fatal(err)
		}
	}
	if code, _ := do("GET", "/v1/invites/"+made.InviteID.String(), reader, ""); code != 401 {
		t.Errorf("revoked token: %d", code)
	}
	openSrv := httptest.NewServer(api.New(svc, spin, st, api.Auth{Tokens: st, AllowNoToken: true}).Handler())
	defer openSrv.Close()
	resp, err := openSrv.Client().Get(openSrv.URL + "/v1/invites/" + made.InviteID.String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 401 {
		t.Errorf("all revoked, no header, allow set: %d", resp.StatusCode)
	}
}

// The store refuses a write with nobody named on it.
func TestWritesNeedAnActor(t *testing.T) {
	st := ownStore(t)
	ctx := context.Background()
	if _, err := st.CreateInvite(ctx, "", uuid.New(), model.DeliverCopyPaste, ""); err == nil {
		t.Error("CreateInvite")
	}
	if _, err := st.UpsertServiceResource(ctx, "", model.ServiceResource{Hostname: "a.example.com"}); err == nil {
		t.Error("UpsertServiceResource")
	}
	if err := st.MarkServiceResourceRemoved(ctx, "", uuid.New()); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Error("MarkServiceResourceRemoved")
	}
}
