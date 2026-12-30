package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/Einlanzerous/purser/internal/apitoken"
	"github.com/Einlanzerous/purser/internal/connector"
	"github.com/Einlanzerous/purser/internal/invite"
	"github.com/Einlanzerous/purser/internal/model"
	"github.com/Einlanzerous/purser/internal/spinup"
)

// Every token here is minted as the test runs; none is written into the source.

func mint(t *testing.T, scope model.TokenScope) string {
	t.Helper()
	v, err := apitoken.Generate(scope)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func row(name string, scope model.TokenScope, value string) model.APITokenDigest {
	return model.APITokenDigest{Name: name, Scope: scope, SHA256: apitoken.Hash(value)}
}

// logBuffer collects the log for one test.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func captureLog(t *testing.T) *logBuffer {
	t.Helper()
	l := &logBuffer{}
	log.SetOutput(l)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return l
}

// rig is a server over counting fakes, with one live token of each scope.
type rig struct {
	srv     *httptest.Server
	tokens  *fakeTokens
	invites *fakeInvites
	conn    *countConn
	rows    *memStore
	values  map[model.TokenScope]string
}

func newRig(t *testing.T, mutate func(*Auth)) *rig {
	t.Helper()
	r := &rig{
		tokens:  &fakeTokens{},
		invites: newFakeInvites(),
		conn:    &countConn{},
		rows:    newMemStore(),
		values:  map[model.TokenScope]string{},
	}
	for _, scope := range model.TokenScopes {
		r.values[scope] = mint(t, scope)
		r.tokens.rows = append(r.tokens.rows, row("t-"+string(scope), scope, r.values[scope]))
	}
	auth := Auth{Tokens: r.tokens}
	if mutate != nil {
		mutate(&auth)
	}
	reg := connector.NewRegistry(r.conn)
	spin := newSpinup(r.rows, spinup.NewRegistry(
		&teardownProv{stubProv: stubProv{kind: model.ResourceDNSRecord}},
		&teardownProv{stubProv: stubProv{kind: model.ResourceAccessApp}},
		&teardownProv{stubProv: stubProv{kind: model.ResourceTunnelRoute}},
	))
	r.srv = httptest.NewServer(New(invite.New(r.invites, reg, nil), spin, r.invites, auth).Handler())
	t.Cleanup(r.srv.Close)
	return r
}

// do sends a request; an empty bearer sends no header.
func (r *rig) do(t *testing.T, method, path, bearer string, body any) (int, string) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(buf)
	}
	req, err := http.NewRequest(method, r.srv.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := r.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(out)
}

func inviteBody(email string) map[string]any {
	return map[string]any{"name": "Ada", "email": email, "services": []string{"switchyard"}}
}

func spinupBody(apply bool) map[string]any {
	return map[string]any{
		"service": "interlock", "hostname": "interlock.example.com", "mode": "direct",
		"upstream": "100.64.0.7", "access": "self", "apply": apply,
	}
}

func teardownBody(apply bool) map[string]any {
	return map[string]any{"service": "interlock", "hostname": "interlock.example.com", "apply": apply}
}

type call struct {
	method, path string
	body         any
}

func everyRoute() []call {
	return []call{
		{"GET", "/v1/invites/" + uuid.NewString(), nil},
		{"POST", "/v1/invites", inviteBody("ada@example.com")},
		{"POST", "/v1/spinups", spinupBody(false)},
		{"POST", "/v1/teardowns", teardownBody(false)},
	}
}

// Criteria 1 to 4: each kind does its own thing and nothing else.
func TestScopes(t *testing.T) {
	getPath := "/v1/invites/" + uuid.NewString()
	cases := []struct {
		name  string
		scope model.TokenScope
		call  call
		want  int
	}{
		{"read gets a status", model.ScopeRead, call{"GET", getPath, nil}, http.StatusNotFound},
		{"read cannot invite", model.ScopeRead, call{"POST", "/v1/invites", inviteBody("a@example.com")}, 403},
		{"read cannot spin up", model.ScopeRead, call{"POST", "/v1/spinups", spinupBody(false)}, 403},
		{"read cannot tear down", model.ScopeRead, call{"POST", "/v1/teardowns", teardownBody(false)}, 403},

		{"invite invites", model.ScopeInvite, call{"POST", "/v1/invites", inviteBody("b@example.com")}, 200},
		{"invite cannot read", model.ScopeInvite, call{"GET", getPath, nil}, 403},
		{"invite cannot preview a spin-up", model.ScopeInvite, call{"POST", "/v1/spinups", spinupBody(false)}, 403},
		{"invite cannot spin up", model.ScopeInvite, call{"POST", "/v1/spinups", spinupBody(true)}, 403},
		{"invite cannot preview a teardown", model.ScopeInvite, call{"POST", "/v1/teardowns", teardownBody(false)}, 403},
		{"invite cannot tear down", model.ScopeInvite, call{"POST", "/v1/teardowns", teardownBody(true)}, 403},

		{"edge previews a spin-up", model.ScopeEdge, call{"POST", "/v1/spinups", spinupBody(false)}, 200},
		{"edge spins up", model.ScopeEdge, call{"POST", "/v1/spinups", spinupBody(true)}, 200},
		{"edge tears down", model.ScopeEdge, call{"POST", "/v1/teardowns", teardownBody(true)}, 200},
		{"edge cannot invite", model.ScopeEdge, call{"POST", "/v1/invites", inviteBody("c@example.com")}, 403},
		{"edge cannot read", model.ScopeEdge, call{"GET", getPath, nil}, 403},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, nil)
			code, body := r.do(t, tc.call.method, tc.call.path, r.values[tc.scope], tc.call.body)
			if code != tc.want {
				t.Fatalf("status %d, want %d: %s", code, tc.want, body)
			}
			if code == http.StatusForbidden {
				if r.invites.calls != 0 || r.conn.count() != 0 || len(r.rows.rows) != 0 {
					t.Errorf("a refused request reached an orchestrator: %d store calls, %d connector calls, %d rows",
						r.invites.calls, r.conn.count(), len(r.rows.rows))
				}
				if !strings.Contains(body, "scope") {
					t.Errorf("the refusal does not name the scope: %s", body)
				}
			}
		})
	}
}

// Criterion 5: every /v1 route has a scope, and a new one fails this until it
// is listed.
func TestRoutes_EveryOneIsListedWithItsScope(t *testing.T) {
	s := New(nil, nil, nil, openAuth())
	s.Handler()
	want := map[string]model.TokenScope{
		"POST /v1/invites":     model.ScopeInvite,
		"GET /v1/invites/{id}": model.ScopeRead,
		"POST /v1/spinups":     model.ScopeEdge,
		"POST /v1/teardowns":   model.ScopeEdge,
	}
	if !maps.Equal(s.routes, want) {
		t.Errorf("routes = %v, want %v", s.routes, want)
	}
}

// The other half of criterion 5: nothing registers on the mux around v1. The
// mux cannot be asked for its patterns, so the source is read.
func TestRoutes_NothingIsRegisteredAroundTheScopeCheck(t *testing.T) {
	var found []string
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, e.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := c.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "HandleFunc" || sel.Sel.Name == "Handle") {
					found = append(found, fn.Name.Name)
				}
				return true
			})
		}
	}
	// One for /healthz in Handler, one inside v1.
	slices.Sort(found)
	if !slices.Equal(found, []string{"Handler", "v1"}) {
		t.Errorf("mux registrations are in %v; a /v1 route goes through s.v1", found)
	}
}

func TestRoutes_AScopeIsRequired(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("a route with no scope was registered")
		}
	}()
	s := New(nil, nil, nil, openAuth())
	s.routes = map[string]model.TokenScope{}
	s.v1(http.NewServeMux(), "GET /v1/x", "", nil)
}

// Criterion 10.
func TestOpenMode_EndsAtTheFirstIssue(t *testing.T) {
	r := newRig(t, func(a *Auth) { a.AllowNoToken = true })
	r.tokens.rows = nil
	path := "/v1/invites/" + uuid.NewString()
	if code, body := r.do(t, "GET", path, "", nil); code != http.StatusNotFound {
		t.Fatalf("open: status %d: %s", code, body)
	}
	code, body := r.do(t, "POST", "/v1/invites", "", inviteBody("ada@example.com"))
	if code != http.StatusOK {
		t.Fatalf("open invite: status %d: %s", code, body)
	}
	for _, inv := range r.invites.invites {
		if inv.CreatedBy != model.ActorUnauthenticated {
			t.Errorf("created_by = %q, want unauthenticated", inv.CreatedBy)
		}
	}
	// Issued while the server runs.
	r.tokens.rows = []model.APITokenDigest{row("first", model.ScopeRead, mint(t, model.ScopeRead))}
	if code, _ := r.do(t, "GET", path, "", nil); code != http.StatusUnauthorized {
		t.Errorf("after an issue: status %d, want 401", code)
	}
}

// Criterion 11.
func TestRevoke(t *testing.T) {
	for _, allow := range []bool{false, true} {
		r := newRig(t, func(a *Auth) { a.AllowNoToken = allow })
		path := "/v1/invites/" + uuid.NewString()
		if code, _ := r.do(t, "GET", path, r.values[model.ScopeRead], nil); code != http.StatusNotFound {
			t.Fatalf("allow=%v: before revoking: %d", allow, code)
		}
		r.tokens.rows[0].Revoked = true
		if code, _ := r.do(t, "GET", path, r.values[model.ScopeRead], nil); code != http.StatusUnauthorized {
			t.Errorf("allow=%v: revoked token: %d, want 401", allow, code)
		}
		for i := range r.tokens.rows {
			r.tokens.rows[i].Revoked = true
		}
		for _, c := range everyRoute() {
			if code, _ := r.do(t, c.method, c.path, "", c.body); code != http.StatusUnauthorized {
				t.Errorf("allow=%v: all revoked, no header, %s %s: %d, want 401", allow, c.method, c.path, code)
			}
		}
		if r.invites.calls != 0 || r.conn.count() != 0 {
			t.Errorf("allow=%v: a 401 reached the orchestrator", allow)
		}
	}
}

// Criterion 12: the old token does everything, is recorded as legacy, and says
// so every time.
func TestLegacyToken(t *testing.T) {
	old := mint(t, model.ScopeRead) // any value; only its being set matters
	logs := captureLog(t)
	r := newRig(t, func(a *Auth) { a.LegacyToken = old })

	want := []int{http.StatusNotFound, 200, 200, 200}
	for i, c := range everyRoute() {
		if code, body := r.do(t, c.method, c.path, old, c.body); code != want[i] {
			t.Errorf("%s %s: %d, want %d: %s", c.method, c.path, code, want[i], body)
		}
	}
	if got := strings.Count(logs.String(), legacyWarning); got != 4 {
		t.Errorf("the warning was logged %d times, want 4:\n%s", got, logs.String())
	}
	for _, inv := range r.invites.invites {
		if inv.CreatedBy != model.ActorLegacy {
			t.Errorf("created_by = %q, want legacy", inv.CreatedBy)
		}
	}
	// The named tokens still work beside it, and are not called legacy.
	r.do(t, "GET", "/v1/invites/"+uuid.NewString(), r.values[model.ScopeRead], nil)
	if got := strings.Count(logs.String(), legacyWarning); got != 4 {
		t.Error("a named token was logged as the old one")
	}
}

// A token table that cannot be read allows nothing, the old token included.
func TestTokenTableUnreadable(t *testing.T) {
	old := mint(t, model.ScopeRead)
	for _, allow := range []bool{false, true} {
		r := newRig(t, func(a *Auth) { a.AllowNoToken, a.LegacyToken = allow, old })
		r.tokens.err = errors.New("database is down")
		for _, bearer := range []string{"", old, r.values[model.ScopeInvite]} {
			for _, c := range everyRoute() {
				if code, _ := r.do(t, c.method, c.path, bearer, c.body); code != http.StatusServiceUnavailable {
					t.Errorf("%s %s: %d, want 503", c.method, c.path, code)
				}
			}
		}
		if r.invites.calls != 0 || r.conn.count() != 0 {
			t.Error("a 503 reached the orchestrator")
		}
	}
	// And with nothing wired at all.
	s := httptest.NewServer(New(nil, nil, nil, Auth{}).Handler())
	defer s.Close()
	resp, err := s.Client().Get(s.URL + "/v1/invites/" + uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("zero Auth: %d, want 503", resp.StatusCode)
	}
}

// Criterion 14: what matchToken compares.
func TestMatchToken(t *testing.T) {
	a, b, old := mint(t, model.ScopeRead), mint(t, model.ScopeEdge), mint(t, model.ScopeRead)
	auth := Auth{LegacyToken: old}
	c := auth.candidates([]model.APITokenDigest{
		row("a", model.ScopeRead, a),
		row("b", model.ScopeEdge, b),
		{Name: "broken", Scope: model.ScopeEdge, SHA256: "not hex"},
	})
	for value, want := range map[string]string{a: "a", b: "b", old: model.ActorLegacy} {
		if got, ok := matchToken(value, c); !ok || got.name != want {
			t.Errorf("matched %q (%v), want %q", got.name, ok, want)
		}
	}
	for _, bad := range []string{"", a[:len(a)-1], a + "x", apitoken.Hash(a), mint(t, model.ScopeRead)} {
		if got, ok := matchToken(bad, c); ok {
			t.Errorf("a value that is no token matched %q", got.name)
		}
	}
}

// Criterion 14: there is one comparison, and no other use of crypto/subtle or
// lookup by hash in the module.
func TestMatchToken_IsTheOnlyComparison(t *testing.T) {
	var users []string
	err := walkGo("../..", func(path, src string) {
		if strings.Contains(src, `"crypto/subtle"`) {
			users = append(users, path)
		}
		if strings.Contains(strings.ToLower(src), "where token_sha256") || strings.Contains(src, "token_sha256 = $") {
			t.Errorf("%s filters by hash in SQL", path)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(users, []string{"../../internal/api/auth.go"}) {
		t.Errorf("crypto/subtle is used in %v", users)
	}
}

// Criterion 17: no log line or response carries a presented value, a stored
// hash or the header.
func TestNothingSecretIsLoggedOrReturned(t *testing.T) {
	old := mint(t, model.ScopeRead)
	stranger := mint(t, model.ScopeEdge)
	logs := captureLog(t)
	r := newRig(t, func(a *Auth) { a.LegacyToken = old })

	presented := []string{old, stranger, r.values[model.ScopeRead], r.values[model.ScopeInvite], r.values[model.ScopeEdge]}
	var responses []string
	for _, bearer := range presented {
		for _, c := range everyRoute() {
			_, body := r.do(t, c.method, c.path, bearer, c.body)
			responses = append(responses, body)
		}
		// A value pasted where an id goes.
		_, body := r.do(t, "GET", "/v1/invites/"+bearer, r.values[model.ScopeRead], nil)
		responses = append(responses, body)
	}
	r.tokens.err = errors.New("database is down")
	_, body := r.do(t, "GET", "/v1/invites/x", stranger, nil)
	responses = append(responses, body)

	for _, status := range []string{"401 on ", "403 on ", "503 on ", " accepted for "} {
		if !strings.Contains(logs.String(), status) {
			t.Errorf("no %q line, so this test proves less than it says:\n%s", status, logs.String())
		}
	}
	secrets := append([]string{}, presented...)
	for _, v := range presented {
		secrets = append(secrets, apitoken.Hash(v))
	}
	for _, out := range append(responses, logs.String()) {
		for _, s := range append(secrets, "Bearer ", "Authorization") {
			if strings.Contains(out, s) {
				t.Errorf("output carries a secret or the header (%d bytes of it)", len(s))
			}
		}
	}
}

func TestStartup(t *testing.T) {
	live := []model.APITokenDigest{row("n8n", model.ScopeInvite, mint(t, model.ScopeInvite))}
	revoked := []model.APITokenDigest{live[0]}
	revoked[0].Revoked = true
	old := mint(t, model.ScopeRead)
	cases := []struct {
		name  string
		rows  []model.APITokenDigest
		old   string
		allow bool
		want  string // in the report; empty means refused
	}{
		{"nothing at all", nil, "", false, ""},
		{"all revoked", revoked, "", false, ""},
		{"a live token", live, "", false, "invite tokens: n8n"},
		{"the old token", nil, old, false, "old PURSER_API_TOKEN is set"},
		{"open", nil, "", true, "/v1 is OPEN"},
		{"allowed, but all revoked", revoked, "", true, "invite tokens: none"},
	}
	for _, tc := range cases {
		a := Auth{Tokens: &fakeTokens{rows: tc.rows}, LegacyToken: tc.old, AllowNoToken: tc.allow}
		report, err := a.Startup(context.Background())
		joined := strings.Join(report, "\n")
		switch {
		case tc.want == "":
			if err == nil {
				t.Errorf("%s: started", tc.name)
				continue
			}
			for _, way := range []string{"purser token issue", "set PURSER_API_TOKEN", "PURSER_ALLOW_NO_TOKEN=true"} {
				if !strings.Contains(err.Error(), way) {
					t.Errorf("%s: the refusal does not name %q: %v", tc.name, way, err)
				}
			}
		case err != nil:
			t.Errorf("%s: refused: %v", tc.name, err)
		case !strings.Contains(joined, tc.want):
			t.Errorf("%s: report lacks %q:\n%s", tc.name, tc.want, joined)
		}
		if old != "" && strings.Contains(joined, old) || strings.Contains(joined, live[0].SHA256) {
			t.Errorf("%s: the report carries a value or a hash", tc.name)
		}
	}
	if _, err := (Auth{Tokens: &fakeTokens{err: errors.New("down")}, LegacyToken: old}).Startup(context.Background()); err == nil {
		t.Error("started without being able to read the table")
	}
}
