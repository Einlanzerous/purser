package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Einlanzerous/purser/internal/model"
	"github.com/Einlanzerous/purser/internal/spinup"
)

const (
	testAccount = "acct-1"
	testGroup   = "grp-members"
	// The two shared policies the fake account holds.
	testSelfPolicy    = "pol-self-only"
	testMembersPolicy = "pol-standard"
	testHost          = "argosy.zerogravity.industries"

	// unreachableURL is https (so ServiceSpec.Validate accepts it) and points at
	// a port nothing listens on, so a fetch fails at the transport layer. That
	// is the "could not check" case, as distinct from a 404.
	unreachableURL = "https://127.0.0.1:1/mark.png"
)

// ─── harness ───────────────────────────────────────────────────────────────

// accessAPI is a fake Cloudflare Access API. It records what was sent so a test can
// assert on the request body — which is the only way to check the PUT-replacement
// behaviour that this package exists to get right.
type accessAPI struct {
	apps []map[string]any

	lastMethod string
	lastPath   string
	lastBody   map[string]any
	deleted    []string

	// deleteStatus, when non-zero, is returned by DELETE instead of success.
	deleteStatus int
	// listStatus, when non-zero, makes the list call fail.
	listStatus int
	// perPage, when non-zero, makes the list endpoint paginate and emit a
	// result_info envelope. Zero keeps the old single-response behaviour, which
	// is the shape of an endpoint that does not paginate at all.
	perPage int
	// listPages counts how many list requests were served, so a test can show
	// that more than one page was actually read.
	listPages int

	// policies replaces the fake account's reusable policies; nil means the two
	// shared ones in their expected shape.
	policies []map[string]any
	// createStatus, when non-zero, makes the create fail.
	createStatus int
	// createAs, when set, alters what the create stores and answers with.
	createAs func(map[string]any)
	// appsBody, when set, answers the application list verbatim by page.
	appsBody func(page string) (int, string)
	// writes is every request that was not a GET, so a refusal can be shown to
	// have sent nothing.
	writes []string
}

func sharedPolicies() []map[string]any {
	return []map[string]any{
		{"id": testSelfPolicy, "name": "Self-Only", "decision": "allow", "reusable": true,
			"include": []any{map[string]any{"email": map[string]any{"email": "owner@example.com"}}},
			"require": []any{}, "exclude": []any{}},
		{"id": testMembersPolicy, "name": "Standard", "decision": "allow", "reusable": true,
			"include": []any{map[string]any{"group": map[string]any{"id": testGroup}}},
			"require": []any{}, "exclude": []any{}},
	}
}

func (f *accessAPI) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.lastMethod, f.lastPath = r.Method, r.URL.Path
		f.lastBody = nil
		if r.Body != nil {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
				f.lastBody = body
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			f.writes = append(f.writes, r.Method+" "+r.URL.Path)
		}

		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/access/policies"):
			pols := f.policies
			if pols == nil {
				pols = sharedPolicies()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": pols})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/access/apps"):
			if f.appsBody != nil {
				code, body := f.appsBody(r.URL.Query().Get("page"))
				w.WriteHeader(code)
				_, _ = w.Write([]byte(body))
				return
			}
			if f.listStatus != 0 {
				w.WriteHeader(f.listStatus)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false,
					"errors":  []map[string]any{{"code": 10000, "message": "auth failure"}},
				})
				return
			}
			f.listPages++
			if f.apps == nil {
				f.apps = []map[string]any{} // an empty account is [], not null
			}
			if f.perPage <= 0 {
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": f.apps})
				return
			}
			page := 1
			if v := r.URL.Query().Get("page"); v != "" {
				if n, err := strconv.Atoi(v); err == nil && n > 0 {
					page = n
				}
			}
			total := (len(f.apps) + f.perPage - 1) / f.perPage
			if total < 1 {
				total = 1
			}
			start := (page - 1) * f.perPage
			end := start + f.perPage
			if start > len(f.apps) {
				start = len(f.apps)
			}
			if end > len(f.apps) {
				end = len(f.apps)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success":     true,
				"result":      f.apps[start:end],
				"result_info": map[string]any{"page": page, "total_pages": total},
			})

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/access/apps"):
			if f.createStatus != 0 {
				w.WriteHeader(f.createStatus)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false})
				return
			}
			created := map[string]any{"id": "app-new"}
			for k, v := range f.lastBody {
				created[k] = v
			}
			if f.createAs != nil {
				f.createAs(created)
			}
			f.apps = append(f.apps, created)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": created})

		case r.Method == http.MethodPut:
			updated := map[string]any{"id": lastPathSegment(r.URL.Path)}
			for k, v := range f.lastBody {
				updated[k] = v
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": updated})

		case r.Method == http.MethodDelete:
			f.deleted = append(f.deleted, lastPathSegment(r.URL.Path))
			if f.deleteStatus != 0 {
				w.WriteHeader(f.deleteStatus)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false,
					"errors":  []map[string]any{{"code": 12109, "message": "app not found"}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": map[string]any{}})

		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func lastPathSegment(p string) string {
	i := strings.LastIndex(p, "/")
	if i < 0 {
		return p
	}
	return p[i+1:]
}

// pngOfSize renders a real PNG of the given dimensions.
//
// A real one, encoded by the stdlib, rather than a hand-built IHDR: measure()
// sniffs the format from the bytes and the point of the check is that it reads
// what a CDN actually serves. An all-zero gray canvas compresses to a couple of
// kilobytes whatever its dimensions, so this is cheap even at argosy's 1169×512.
func pngOfSize(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, w, h))); err != nil {
		t.Fatalf("encode %dx%d png: %v", w, h, err)
	}
	return buf.Bytes()
}

// imageServer serves one body under one content type, 200.
//
// Separate from logoServer because that one writes a truncated PNG signature —
// enough to answer the status/content-type question it was built for, and
// deliberately not enough to decode. Tests that care about dimensions need a
// body that really is an image; tests that do not are unaffected by a shape
// nothing can read, which is what keeps this addition from touching them.
func imageServer(t *testing.T, contentType string, body []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// logoServer serves one URL with the given status and content type.
//
// TLS, not plain http, because ServiceSpec.Validate refuses an http:// logo —
// the launcher loads it from the viewer's browser and blocks mixed content. The
// caller wires srv.Client() in as Config.LogoClient so the self-signed cert is
// trusted; nothing in the provisioner relaxes verification.
func logoServer(t *testing.T, status int, contentType string) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte("\x89PNG\r\n"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// privateCopy is the application-scoped members policy earlier releases wrote.
func privateCopy() map[string]any {
	return map[string]any{
		"id": "pol-private", "reusable": false, "decision": "allow",
		"include": []any{map[string]any{"group": map[string]any{"id": testGroup}}},
		"require": []any{}, "exclude": []any{},
	}
}

func gatedSpec(t *testing.T, logo string) spinup.ServiceSpec {
	t.Helper()
	spec, err := spinup.ServiceSpec{
		Key:         "argosy",
		DisplayName: "Argosy",
		Hostname:    testHost,
		Mode:        spinup.ModeTunnelled,
		Tunnel:      spinup.TunnelProd,
		Upstream:    "http://argosy:8096",
		Access:      spinup.AccessGated,
		Logo:        spinup.LogoRef(logo),
	}.Validate()
	if err != nil {
		t.Fatalf("spec: %v", err)
	}
	return spec
}

func bookmarkSpec(t *testing.T) spinup.ServiceSpec {
	t.Helper()
	spec, err := spinup.ServiceSpec{
		Key:         "argosy",
		DisplayName: "Argosy",
		Hostname:    testHost,
		Mode:        spinup.ModeDirect,
		Upstream:    "100.64.0.7",
		Access:      spinup.AccessBookmark,
	}.Validate()
	if err != nil {
		t.Fatalf("spec: %v", err)
	}
	return spec
}

func newAccessProv(t *testing.T, api *accessAPI, cfg AccessConfig) *AccessProvisioner {
	t.Helper()
	srv := api.server(t)
	if cfg.APIToken == "" {
		cfg.APIToken = "tok"
	}
	if cfg.AccountID == "" {
		cfg.AccountID = testAccount
	}
	if cfg.SelfPolicyID == "" {
		cfg.SelfPolicyID = testSelfPolicy
	}
	if cfg.MembersPolicyID == "" {
		cfg.MembersPolicyID = testMembersPolicy
	}
	return newAccessWithBase(t, srv.URL, cfg)
}

// ─── availability ──────────────────────────────────────────────────────────

func TestInspect_UnconfiguredIsUnavailable(t *testing.T) {
	p := newAccessProv(t, &accessAPI{}, AccessConfig{APIToken: " ", GroupID: testGroup})
	p.cfg.APIToken = ""

	_, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, "")})
	if !spinup.IsUnavailable(err) {
		t.Fatalf("want ErrUnavailable, got %v", err)
	}
}

// A gated spec needs a group id; a bookmark does not. Getting this wrong the
// lenient way would create a self_hosted app with no policy.
func TestAvailability_GatedNeedsGroupBookmarkDoesNot(t *testing.T) {
	p := newAccessProv(t, &accessAPI{}, AccessConfig{}) // no GroupID

	if err := p.available(gatedSpec(t, "")); !spinup.IsUnavailable(err) {
		t.Fatalf("gated spec without a group id should be unavailable, got %v", err)
	}
	if err := p.available(bookmarkSpec(t)); err != nil {
		t.Fatalf("bookmark spec should not need a group id, got %v", err)
	}
}

// A failed read is never "there is nothing there" — the orchestrator turns the
// error into StepUnknown, and acting on a state that could not be read is how a
// spin-up creates a second copy of something.
func TestInspect_ReadFailureIsAnErrorNotAbsence(t *testing.T) {
	api := &accessAPI{listStatus: http.StatusForbidden}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup})

	st, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, "")})
	if err == nil {
		t.Fatal("want an error when the list call fails")
	}
	if st.Exists {
		t.Fatal("a failed read must not report Exists")
	}
	if spinup.IsUnavailable(err) {
		t.Fatal("an API failure is not the unavailable sentinel — it is a real failure")
	}
}

// ─── inspect ───────────────────────────────────────────────────────────────

func TestInspect_NoApplication(t *testing.T) {
	p := newAccessProv(t, &accessAPI{}, AccessConfig{GroupID: testGroup})

	st, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, "")})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if st.Exists {
		t.Fatal("want Exists false")
	}
}

// liveGatedApp is a gated application in the shape the live API actually
// returns — read off the estate on 2026-08-26 (PRSR-38, extended by PRSR-40),
// reduced only in its ids so the existing assertions still address "app-1".
//
// Ten of its keys are modelled nowhere in this package: self_hosted_domains,
// destinations, allowed_idps, tags, auto_redirect_to_identity,
// session_duration, enable_binding_cookie, http_only_cookie_attribute,
// options_preflight_bypass, eager_redirect_cookie_setting. An update is a
// full-replacement PUT, so each one is a setting a struct round-trip would
// silently delete. session_duration is the legible example — dropping it does
// not error, it resets how long a person stays signed in.
//
// destinations and eager_redirect_cookie_setting were the two this fixture
// missed until PRSR-40 went looking, and every self_hosted application on the
// estate carries both. destinations is the one with teeth: it is the modern
// spelling of what the application sits in front of, so a body that keeps
// `domain` and drops it is not obviously wrong to read and is a gate pointed at
// nothing. Purser never edits a live application's hostname — findApp matches on
// it, so a changed hostname is a create — but the fixture should model what
// upstream sends rather than what this package happens to touch. That is the
// whole PRSR-38 lesson, and it recurred here in the same shape.
//
// The policy is the estate's shared members one: reusable, carried as the full
// object, which is how the live API answers. PRSR-40 measured that a reusable
// policy in an application write is read as a *reference*, id only, and its body
// is ignored. See TestEnsure_UpdateCarriesThePolicyListThroughUntouched.
func liveGatedApp(logo string) map[string]any {
	return map[string]any{
		"id":                  "app-1",
		"uid":                 "app-1",
		"aud":                 "d3404fc362067f48ff1fd6c9a7fc9a1fd723510c2681feed15e35159649963de",
		"type":                "self_hosted",
		"name":                "Argosy",
		"created_at":          "2026-07-05T23:55:28Z",
		"updated_at":          "2026-07-20T04:32:19Z",
		"domain":              testHost,
		"self_hosted_domains": []any{testHost},
		"destinations": []any{
			map[string]any{"type": "public", "uri": testHost},
		},
		"app_launcher_visible":          true,
		"logo_url":                      logo,
		"allowed_idps":                  []any{},
		"tags":                          []any{},
		"auto_redirect_to_identity":     false,
		"session_duration":              "730h",
		"enable_binding_cookie":         false,
		"http_only_cookie_attribute":    false,
		"options_preflight_bypass":      false,
		"eager_redirect_cookie_setting": true,
		"policies": []any{map[string]any{
			"id":         testMembersPolicy,
			"uid":        testMembersPolicy,
			"name":       "Standard",
			"decision":   "allow",
			"precedence": float64(1),
			"reusable":   true,
			"created_at": "2026-07-06T01:45:17Z",
			"updated_at": "2026-07-20T16:09:05Z",
			"exclude":    []any{},
			"require":    []any{},
			"include": []any{
				map[string]any{"group": map[string]any{"id": testGroup}},
			},
		}},
	}
}

func TestInspect_GatedMatching(t *testing.T) {
	api := &accessAPI{apps: []map[string]any{liveGatedApp("")}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup})

	st, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, "")})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if !st.Exists || !st.Matches {
		t.Fatalf("want exists+matches, got %+v", st)
	}
	if st.ExternalID != "app-1" {
		t.Fatalf("external id = %q", st.ExternalID)
	}
	if st.ParentID != testAccount {
		t.Fatalf("parent id = %q, want the account", st.ParentID)
	}
}

// A bookmark's domain carries a scheme; a self_hosted app's does not. Matching
// compares the host so the same hostname is recognised either way.
func TestInspect_BookmarkDomainWithSchemeMatchesHostname(t *testing.T) {
	api := &accessAPI{apps: []map[string]any{{
		"id": "app-b", "type": "bookmark", "name": "Argosy",
		"domain": "https://" + testHost, "app_launcher_visible": true,
		"policies": []any{},
	}}}
	p := newAccessProv(t, api, AccessConfig{})

	st, err := p.Inspect(context.Background(), spinup.Target{Spec: bookmarkSpec(t)})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if !st.Exists || !st.Matches {
		t.Fatalf("want exists+matches for the bookmark, got %+v (%s)", st, st.Detail)
	}
}

// The argosy case: the stored URL is exactly what the spec asks for, and it
// 404s. A string comparison alone reports "ok" for an app showing grey initials.
func TestInspect_LogoUrlMatchesButDoesNotLoad(t *testing.T) {
	dead := logoServer(t, http.StatusNotFound, "text/plain")
	api := &accessAPI{apps: []map[string]any{liveGatedApp(dead.URL)}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: dead.Client()})

	st, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, dead.URL)})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if st.Matches {
		t.Fatal("a logo that does not load is drift, not a match")
	}
	if !strings.Contains(st.Detail, "not a servable image") {
		t.Fatalf("detail should say the logo does not serve, got %q", st.Detail)
	}
}

// An asset behind an Access gate answers 200 with an HTML login page. A
// status-only check would pass it, and the launcher would show initials.
func TestCheckLogo_HTMLLoginPageIsBroken(t *testing.T) {
	gated := logoServer(t, http.StatusOK, "text/html; charset=utf-8")
	p := NewAccess(AccessConfig{LogoClient: gated.Client()})

	verdict, _, err := p.checkLogo(context.Background(), gated.URL)
	if verdict != logoBroken {
		t.Fatalf("an HTML body must not pass as an image, got verdict %v", verdict)
	}
	if !strings.Contains(err.Error(), "not an image") {
		t.Fatalf("error should name the content type, got %v", err)
	}
}

// The distinction the whole logo section turns on: a definite bad answer is
// actionable, a check that could not complete is not.
func TestCheckLogo_SeparatesBrokenFromUnknown(t *testing.T) {
	notFound := logoServer(t, http.StatusNotFound, "text/plain")
	serverErr := logoServer(t, http.StatusBadGateway, "text/plain")
	ok := logoServer(t, http.StatusOK, "image/png")

	cases := []struct {
		name string
		url  string
		cl   *http.Client
		want logoVerdict
	}{
		{"200 image", ok.URL, ok.Client(), logoOK},
		{"404 is a fact about the asset", notFound.URL, notFound.Client(), logoBroken},
		{"5xx is the origin, not the asset", serverErr.URL, serverErr.Client(), logoUnknown},
		{"connection refused", unreachableURL, nil, logoUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewAccess(AccessConfig{LogoClient: tc.cl})
			if got, _, _ := p.checkLogo(context.Background(), tc.url); got != tc.want {
				t.Fatalf("verdict = %v, want %v", got, tc.want)
			}
		})
	}
}

// ─── ensure ────────────────────────────────────────────────────────────────

func TestEnsure_CreatesGatedAppWithPolicyAndLogo(t *testing.T) {
	logo := logoServer(t, http.StatusOK, "image/png")
	api := &accessAPI{}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: logo.Client()})

	res, err := p.Ensure(context.Background(), spinup.Target{Spec: gatedSpec(t, logo.URL)})
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if res.ExternalID != "app-new" {
		t.Fatalf("external id = %q", res.ExternalID)
	}
	if got := api.lastBody["type"]; got != "self_hosted" {
		t.Fatalf("type = %v", got)
	}
	if got := api.lastBody["domain"]; got != testHost {
		t.Fatalf("a self_hosted domain is a bare hostname, got %v", got)
	}
	if got := api.lastBody["logo_url"]; got != logo.URL {
		t.Fatalf("logo_url = %v, want the verified url", got)
	}
	policies, _ := api.lastBody["policies"].([]any)
	if len(policies) != 1 {
		t.Fatalf("want one policy, got %v", api.lastBody["policies"])
	}
	if got := policyRefs(t, api.lastBody); got != testMembersPolicy {
		t.Fatalf("the created policy must be the shared members one by id, got %v", policies)
	}
}

// A logo that is definitely broken (404) is omitted rather than written, and the
// report says so — refusing the whole application over an icon would hold back
// DNS and leave the service unpublished.
func TestEnsure_BrokenLogoIsOmittedNotFatal(t *testing.T) {
	dead := logoServer(t, http.StatusNotFound, "text/plain")
	api := &accessAPI{}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: dead.Client()})

	res, err := p.Ensure(context.Background(), spinup.Target{Spec: gatedSpec(t, dead.URL)})
	if err != nil {
		t.Fatalf("an unverifiable logo must not fail the step: %v", err)
	}
	if got := api.lastBody["logo_url"]; got != "" {
		t.Fatalf("logo_url = %v, want it omitted", got)
	}
	if !strings.Contains(res.Detail, "logo omitted") {
		t.Fatalf("the report must say the logo was dropped, got %q", res.Detail)
	}
	if got := policyRefs(t, api.lastBody); got != testMembersPolicy {
		t.Fatal("the gate must still have been created")
	}
}

// The whole reason rawApp is a map. An update must carry through fields this
// package never modelled — on a gated app the one most likely to be dropped is
// the very thing that gates it.
func TestEnsure_UpdatePreservesUnmodelledFieldsAndStripsServerOwned(t *testing.T) {
	logo := logoServer(t, http.StatusOK, "image/png")
	api := &accessAPI{apps: []map[string]any{{
		"id": "app-1", "uid": "u-1", "aud": "aud-1",
		"created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-02T00:00:00Z",
		"type": "self_hosted", "name": "Old Name", "domain": testHost,
		"app_launcher_visible": true,
		"session_duration":     "24h",
		"custom_deny_message":  "go away",
		"policies":             []any{privateCopy()},
	}}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: logo.Client()})

	if _, err := p.Ensure(context.Background(), spinup.Target{Spec: gatedSpec(t, logo.URL)}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if api.lastMethod != http.MethodPut {
		t.Fatalf("an existing app must be updated with PUT, got %s", api.lastMethod)
	}
	for _, k := range serverOwned {
		if _, present := api.lastBody[k]; present {
			t.Fatalf("server-owned field %q must be stripped before PUT", k)
		}
	}
	if got := api.lastBody["session_duration"]; got != "24h" {
		t.Fatalf("session_duration was dropped (%v) — a PUT is a full replacement", got)
	}
	if got := api.lastBody["custom_deny_message"]; got != "go away" {
		t.Fatalf("an unmodelled field was dropped (%v)", got)
	}
	if got := api.lastBody["name"]; got != "Argosy" {
		t.Fatalf("name should have been updated to the spec's, got %v", got)
	}
}

func TestEnsure_BookmarkGetsSchemeDomainAndNoPolicy(t *testing.T) {
	api := &accessAPI{}
	p := newAccessProv(t, api, AccessConfig{})

	if _, err := p.Ensure(context.Background(), spinup.Target{Spec: bookmarkSpec(t)}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if got := api.lastBody["type"]; got != "bookmark" {
		t.Fatalf("type = %v", got)
	}
	if got := api.lastBody["domain"]; got != "https://"+testHost {
		t.Fatalf("a bookmark's domain carries the scheme, got %v", got)
	}
	policies, ok := api.lastBody["policies"].([]any)
	if !ok || len(policies) != 0 {
		t.Fatalf("a bookmark must be sent with an explicitly empty policy list, got %v", api.lastBody["policies"])
	}
}

// A check that could not complete must never clear a logo that is already set.
// Collapsing "could not check" into "broken" would erase a working icon every
// time the CDN blinked.
func TestEnsure_UncheckableLogoIsLeftAlone(t *testing.T) {
	api := &accessAPI{apps: []map[string]any{{
		"id": "app-1", "type": "self_hosted", "name": "Argosy", "domain": testHost,
		"app_launcher_visible": true, "logo_url": unreachableURL,
		"policies": []any{privateCopy()},
	}}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup})

	res, err := p.Ensure(context.Background(), spinup.Target{Spec: gatedSpec(t, unreachableURL)})
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if got := api.lastBody["logo_url"]; got != unreachableURL {
		t.Fatalf("logo_url = %v, want the existing value kept rather than cleared", got)
	}
	if !strings.Contains(res.Detail, "left as it was") {
		t.Fatalf("the report should say the logo was left alone, got %q", res.Detail)
	}
}

// ...and it must not count as drift either. An update here is a
// full-replacement PUT of the whole application, which is not something to
// trigger on a failed fetch.
func TestInspect_UncheckableLogoIsANoteNotDrift(t *testing.T) {
	api := &accessAPI{apps: []map[string]any{{
		"id": "app-1", "type": "self_hosted", "name": "Argosy", "domain": testHost,
		"app_launcher_visible": true, "logo_url": unreachableURL,
		"policies": []any{privateCopy()},
	}}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup})

	st, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, unreachableURL)})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if !st.Matches {
		t.Fatalf("a logo that could not be checked is not drift: %s", st.Detail)
	}
	if !strings.Contains(st.Detail, "could not be checked") {
		t.Fatalf("detail should still report the failed check, got %q", st.Detail)
	}
}

// Reading only the first page would make a miss look like an absence, and Ensure
// turns absence straight into a create — so an application on a later page would
// get a second one built on top of it, which is the opposite of the
// already-exists-is-success rule.
func TestFindApp_PaginatesRatherThanReportingAbsence(t *testing.T) {
	api := &accessAPI{perPage: 10}
	for i := 0; i < 25; i++ {
		api.apps = append(api.apps, map[string]any{
			"id": "other-" + strconv.Itoa(i), "type": "self_hosted",
			"name": "Other", "domain": "other-" + strconv.Itoa(i) + ".zerogravity.industries",
		})
	}
	// The one we are looking for sits on the third page.
	api.apps = append(api.apps, map[string]any{
		"id": "app-late", "type": "self_hosted", "name": "Argosy", "domain": testHost,
		"app_launcher_visible": true,
		"policies":             []any{privateCopy()},
	})
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup})

	st, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, "")})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if !st.Exists {
		t.Fatal("an application on a later page must not be reported absent")
	}
	if st.ExternalID != "app-late" {
		t.Fatalf("external id = %q, want the app from the later page", st.ExternalID)
	}
	if api.listPages < 2 {
		t.Fatalf("only %d list request(s) were made — pagination was not exercised", api.listPages)
	}
}

// An endpoint that sends no result_info is one that does not paginate: read it
// once and stop, rather than looping on a page parameter it ignores.
func TestFindApp_NoResultInfoMeansOnePage(t *testing.T) {
	api := &accessAPI{apps: []map[string]any{{
		"id": "app-1", "type": "self_hosted", "name": "Argosy", "domain": testHost,
		"policies": []any{privateCopy()},
	}}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup})

	if _, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, "")}); err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if api.listPages != 1 {
		t.Fatalf("made %d list requests, want exactly 1", api.listPages)
	}
}

// An update corrects the name, the icon and the tile. The policy list goes back
// exactly as it was read, ids and all: on a reusable policy the id is the whole
// of what Cloudflare reads (PRSR-40), so stripping it would replace the shared
// policy with a private copy.
func TestEnsure_UpdateCarriesThePolicyListThroughUntouched(t *testing.T) {
	logo := logoServer(t, http.StatusOK, "image/png")
	for name, policies := range map[string][]any{
		"shared reference": liveGatedApp("")["policies"].([]any),
		"private copy":     {privateCopy()},
	} {
		t.Run(name, func(t *testing.T) {
			app := liveGatedApp("")
			app["policies"] = policies
			api := &accessAPI{apps: []map[string]any{app}}
			p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: logo.Client()})

			if _, err := p.Ensure(context.Background(), spinup.Target{Spec: gatedSpec(t, logo.URL)}); err != nil {
				t.Fatalf("ensure: %v", err)
			}
			want, _ := json.Marshal(policies)
			got, _ := json.Marshal(api.lastBody["policies"])
			if string(got) != string(want) {
				t.Errorf("policies changed on an update:\n got %s\nwant %s", got, want)
			}
		})
	}
}

// ─── teardown ──────────────────────────────────────────────────────────────

func TestTeardown_DeletesRecordedID(t *testing.T) {
	api := &accessAPI{}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup})

	_, err := p.Teardown(context.Background(), spinup.Target{Spec: gatedSpec(t, "")},
		model.ServiceResource{ExternalID: "app-1"})
	if err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if len(api.deleted) != 1 || api.deleted[0] != "app-1" {
		t.Fatalf("deleted = %v, want the recorded id", api.deleted)
	}
}

// The Target a teardown carries is built from the *record*, so its spec is
// empty — and that is the point rather than a shortfall. available() demands the
// members group id only for a gated spec, and deleting an application needs no
// group; a CanTeardown that asked for it would refuse to remove a bookmark tile
// over a credential nothing on this path reads.
func TestTeardown_NeedsNoAccessGroupToRemoveAnApplication(t *testing.T) {
	api := &accessAPI{}
	p := newAccessProv(t, api, AccessConfig{}) // no GroupID

	// The teardown Target: two fields, both from the row.
	tgt := spinup.Target{Spec: spinup.ServiceSpec{Key: "argosy", Hostname: testHost}}
	if err := p.CanTeardown(tgt); err != nil {
		t.Fatalf("CanTeardown: %v", err)
	}
	rm, err := p.Teardown(context.Background(), tgt, model.ServiceResource{
		Hostname: testHost, ExternalID: "app-1",
	})
	if err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if len(api.deleted) != 1 || api.deleted[0] != "app-1" {
		t.Fatalf("deleted = %v, want the recorded id", api.deleted)
	}
	if !strings.Contains(rm.Detail, "app-1") || !strings.Contains(rm.Detail, testHost) {
		t.Errorf("detail %q must name what went and where", rm.Detail)
	}
}

// CanTeardown and Teardown must give the same answer, or a teardown plan
// promises what --apply refuses — the property connector.CanDeprovision exists
// for on offboard, one axis over.
func TestTeardown_TheCheckerAgreesWithTheDoer(t *testing.T) {
	api := &accessAPI{}
	p := newAccessWithBase(t, api.server(t).URL, AccessConfig{}) // no token, no account
	tgt := spinup.Target{Spec: spinup.ServiceSpec{Key: "argosy", Hostname: testHost}}

	checkErr := p.CanTeardown(tgt)
	_, doErr := p.Teardown(context.Background(), tgt, model.ServiceResource{ExternalID: "app-1"})
	if !spinup.IsUnavailable(checkErr) || !spinup.IsUnavailable(doErr) {
		t.Fatalf("check=%v do=%v; both must be ErrUnavailable", checkErr, doErr)
	}
	if checkErr.Error() != doErr.Error() {
		t.Errorf("the two answers differ:\n  check: %v\n  do:    %v", checkErr, doErr)
	}
	if len(api.deleted) != 0 {
		t.Error("an unconfigured provisioner deleted something")
	}
}

func TestTeardown_RefusesWithoutARecordedID(t *testing.T) {
	api := &accessAPI{}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup})

	_, err := p.Teardown(context.Background(), spinup.Target{Spec: gatedSpec(t, "")},
		model.ServiceResource{})
	if err == nil {
		t.Fatal("want a refusal rather than a guess by hostname")
	}
	if len(api.deleted) != 0 {
		t.Fatalf("nothing should have been deleted, got %v", api.deleted)
	}
}

// Already gone is success — but only once we have checked that nothing else is
// still serving the hostname.
func TestTeardown_AlreadyGoneIsSuccess(t *testing.T) {
	api := &accessAPI{deleteStatus: http.StatusNotFound}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup})

	rm, err := p.Teardown(context.Background(), spinup.Target{Spec: gatedSpec(t, "")},
		model.ServiceResource{ExternalID: "app-gone"})
	if err != nil {
		t.Fatalf("an app already deleted should be a success: %v", err)
	}
	// Said out loud rather than reported as a clean deletion. "We asked and were
	// told no, then looked and it was gone" is a different thing to have
	// happened, and it is the case no error code could answer: a delete that
	// failed at the transport after Cloudflare had applied it.
	if !strings.Contains(rm.Detail, "is gone") {
		t.Errorf("detail %q should distinguish an already-gone app from one this run deleted", rm.Detail)
	}
}

// A 404 against a recorded id with a live app still on the hostname means the
// record is wrong, not that access is gone. Reporting success there would leave
// a gate standing while Purser recorded it removed.
func TestTeardown_StaleRecordWithLiveAppIsAnError(t *testing.T) {
	api := &accessAPI{
		deleteStatus: http.StatusNotFound,
		apps: []map[string]any{{
			"id": "app-real", "type": "self_hosted", "name": "Argosy", "domain": testHost,
		}},
	}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup})

	_, err := p.Teardown(context.Background(), spinup.Target{Spec: gatedSpec(t, "")},
		model.ServiceResource{ExternalID: "app-stale"})
	if err == nil {
		t.Fatal("a stale record over a live application must not report success")
	}
	if !strings.Contains(err.Error(), "app-real") {
		t.Fatalf("the error should name the application still serving, got %v", err)
	}
}

// ─── interface conformance ─────────────────────────────────────────────────

func TestImplementsServiceProvisioner(t *testing.T) {
	var _ spinup.ServiceProvisioner = NewAccess(AccessConfig{})

	if got := NewAccess(AccessConfig{}).Kind(); got != model.ResourceAccessApp {
		t.Fatalf("kind = %q", got)
	}
	// The registry panics on a kind outside model.KindOrder, so this is also the
	// check that the provisioner can actually be wired.
	spinup.NewRegistry(NewAccess(AccessConfig{}))
}

// The gated half of PRSR-38's fixture correction.
//
// TestEnsure_UpdatePreservesUnmodelledFieldsAndStripsServerOwned already asserts
// the principle, but against *invented* keys — a `custom_deny_message` somebody
// made up to stand for "a field we don't model". This runs the same assertion
// against the key set the live API was observed to return, so the suite pins
// what Cloudflare actually sends rather than what the author imagined it might.
// That distinction is the whole subject of PRSR-38: a fake built from the model
// asserts the model.
//
// The keys below are not decorative. `session_duration` is how long a person
// stays signed in, and a full-replacement PUT that omits it does not error — it
// silently resets it.
func TestEnsure_GatedUpdateCarriesTheObservedKeySetThrough(t *testing.T) {
	logo := logoServer(t, http.StatusOK, "image/png")
	api := &accessAPI{apps: []map[string]any{liveGatedApp("")}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: logo.Client()})

	if _, err := p.Ensure(context.Background(), spinup.Target{Spec: gatedSpec(t, logo.URL)}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if api.lastMethod != http.MethodPut {
		t.Fatalf("an existing app is updated with PUT, got %s", api.lastMethod)
	}

	// Every key observed on the live application that this package models
	// nowhere. Each is a real setting; the PUT replaces the whole object.
	for k, want := range map[string]any{
		"session_duration":              "730h",
		"auto_redirect_to_identity":     false,
		"enable_binding_cookie":         false,
		"http_only_cookie_attribute":    false,
		"options_preflight_bypass":      false,
		"eager_redirect_cookie_setting": true,
	} {
		if got, ok := api.lastBody[k]; !ok || got != want {
			t.Errorf("%q was dropped or altered by the PUT: got %v (present=%v), want %v", k, got, ok, want)
		}
	}
	for _, k := range []string{"self_hosted_domains", "destinations", "allowed_idps", "tags"} {
		if _, ok := api.lastBody[k]; !ok {
			t.Errorf("%q was dropped by the full-replacement PUT — rawApp exists so unmodelled keys survive", k)
		}
	}
	for _, k := range serverOwned {
		if _, present := api.lastBody[k]; present {
			t.Errorf("server-owned field %q must be stripped before PUT", k)
		}
	}

	// The gate itself goes back exactly as it came: the shared policy, id
	// included, which is the whole of what Cloudflare reads (PRSR-40).
	pols, ok := api.lastBody["policies"].([]any)
	if !ok || len(pols) != 1 {
		t.Fatalf("the policy list must be unchanged, got %v", api.lastBody["policies"])
	}
	if pol, ok := pols[0].(map[string]any); !ok || pol["id"] != testMembersPolicy || pol["reusable"] != true {
		t.Errorf("the shared reusable policy was not carried through verbatim: %v", pols[0])
	}
	if got := api.lastBody["logo_url"]; got != logo.URL {
		t.Errorf("the drift this update exists to fix was not written: logo_url = %v", got)
	}
}

// A bookmark's empty policy list is accepted on write, not merely returned on
// read.
//
// Observed live (PRSR-40): a disposable bookmark application was created and then
// updated through this exact code. Cloudflare took `policies: []`, echoed it back
// as `[]`, kept the scheme on `domain`, preserved `tags`, and returned a much
// smaller object than a self_hosted app — no `destinations`, no
// `self_hosted_domains`, no `session_duration`.
//
// Worth its own test because the bookmark branch is a different body rather than
// a variant of the gated one, and because `policies` is the **one assignment** in
// desiredApp: everywhere else the rule is append-never-assign, and here it is
// inverted on purpose. A bookmark has no policies by definition, so a shape
// converted from gated must not keep its old gate, and there is nothing anyone
// could have added deliberately.
func TestEnsure_BookmarkAssignsAnEmptyPolicyListWhichCloudflareAccepts(t *testing.T) {
	logo := logoServer(t, http.StatusOK, "image/png")
	api := &accessAPI{}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: logo.Client()})

	spec := gatedSpec(t, logo.URL)
	spec.Access = spinup.AccessBookmark

	if _, err := p.Ensure(context.Background(), spinup.Target{Spec: spec}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if api.lastBody["type"] != "bookmark" {
		t.Errorf("type = %v, want bookmark", api.lastBody["type"])
	}
	// A bookmark's domain carries a scheme; a self_hosted app's does not.
	if got, want := api.lastBody["domain"], "https://"+testHost; got != want {
		t.Errorf("domain = %v, want %q", got, want)
	}
	pols, ok := api.lastBody["policies"].([]any)
	if !ok {
		t.Fatalf("a bookmark must be sent with an explicitly empty policy list, got %#v", api.lastBody["policies"])
	}
	if len(pols) != 0 {
		t.Errorf("a bookmark has no policies by definition, got %v", pols)
	}
}

// A created gate carries one policy, by reference: the id and nothing of the
// policy's contents, so Purser cannot edit a shared one.
func TestEnsure_CreateReferencesTheSharedPolicy(t *testing.T) {
	logo := logoServer(t, http.StatusOK, "image/png")
	for shape, want := range map[spinup.AccessShape]string{
		spinup.AccessSelf:  testSelfPolicy,
		spinup.AccessGated: testMembersPolicy,
		"":                 testSelfPolicy, // the default
	} {
		t.Run(string(shape), func(t *testing.T) {
			api := &accessAPI{}
			p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: logo.Client()})
			spec := gatedSpec(t, logo.URL)
			spec.Access = shape
			spec = spec.Normalized()

			if _, err := p.Ensure(context.Background(), spinup.Target{Spec: spec}); err != nil {
				t.Fatalf("ensure: %v", err)
			}
			if api.lastMethod != http.MethodPost || api.lastBody["type"] != "self_hosted" {
				t.Fatalf("want a self_hosted create, got %s %v", api.lastMethod, api.lastBody["type"])
			}
			pols, _ := api.lastBody["policies"].([]any)
			if len(pols) != 1 {
				t.Fatalf("want exactly one policy, got %v", api.lastBody["policies"])
			}
			pol, _ := pols[0].(map[string]any)
			if pol["id"] != want {
				t.Errorf("policy id = %v, want %s", pol["id"], want)
			}
			for k := range pol {
				if k != "id" && k != "precedence" {
					t.Errorf("a reference carries no %q: %v", k, pol)
				}
			}
		})
	}
}

// policyRefs is the single policy id an application body carries, or "".
func policyRefs(t *testing.T, body map[string]any) string {
	t.Helper()
	pols, _ := body["policies"].([]any)
	if len(pols) != 1 {
		return ""
	}
	pol, _ := pols[0].(map[string]any)
	id, _ := pol["id"].(string)
	return id
}

// ─── the Placard resolver (PRSR-37) ─────────────────────────────────────────

// fakeLogos answers all three of LogoResolver's outcomes without a server.
//
// Three, not two, is the whole point of the type: "Placard has no mark for this
// slug" and "Placard could not be asked" are different facts, and the second one
// treated as the first clears working icons across the estate every time the
// registry blinks.
type fakeLogos struct {
	marks map[string]string // key → canonical url
	err   error             // set to make every lookup unanswerable
	calls int
}

func (f *fakeLogos) Mark(_ context.Context, key string) (string, bool, error) {
	f.calls++
	if f.err != nil {
		return "", false, f.err
	}
	url, ok := f.marks[key]
	return url, ok, nil
}

// A spec that names no logo resolves one from Placard, and the resolved URL is
// still verified before it is written.
//
// Resolving is what makes the spec name a *service* rather than carry a CDN path
// somebody typed — the failure PRSR-38 measured, where switchyard's stored URL
// was a live 404 and argosy's resolved to the 3.6:1 wordmark instead of the tile
// mark. But Placard's own file `check` is a periodic monitor with a `checked_at`
// and can be stale, so it picks the URL and PRSR-29's write-time fetch is still
// what decides.
func TestEnsure_AnUnspecifiedLogoIsResolvedFromPlacard(t *testing.T) {
	logo := logoServer(t, http.StatusOK, "image/png")
	logos := &fakeLogos{marks: map[string]string{"argosy": logo.URL}}
	api := &accessAPI{}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: logo.Client(), Logos: logos})

	spec := gatedSpec(t, "")             // no --logo
	if spec.Logo != spinup.LogoPlacard { // Normalized's default
		t.Fatalf("an omitted logo should normalize to %q, got %q", spinup.LogoPlacard, spec.Logo)
	}
	if _, err := p.Ensure(context.Background(), spinup.Target{Spec: spec}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if logos.calls == 0 {
		t.Error("Placard was never asked")
	}
	if got := api.lastBody["logo_url"]; got != logo.URL {
		t.Errorf("logo_url = %v, want the resolved mark %q", got, logo.URL)
	}
}

// The two answers that must never clear an icon.
//
// Neither is drift and neither is a failed step: a gated Access application is a
// DNS prerequisite, so refusing one over an icon would leave a service
// unpublished. Both report a note and leave the tile exactly as it is.
func TestEnsure_AnUnresolvableLogoLeavesTheLiveOneAlone(t *testing.T) {
	const live = "https://cdn.example/existing-mark.png"

	cases := []struct {
		name  string
		logos LogoResolver
		note  string
	}{
		{
			// Placard answered and has nothing for this slug. Ordinary: its
			// registry covers seven services, chronicle is not one of them, and
			// a brand-new service is stood up before its mark is drawn.
			name:  "Placard has no mark for the slug",
			logos: &fakeLogos{marks: map[string]string{"somethingelse": "https://x/y.png"}},
			note:  "no mark",
		},
		{
			// Placard is down. Emphatically not evidence the icon is wrong.
			name:  "Placard could not be asked",
			logos: &fakeLogos{err: errors.New("connection refused")},
			note:  "could not be asked",
		},
		{
			// This deployment has no Placard at all.
			name:  "no resolver is configured",
			logos: nil,
			note:  "PURSER_PLACARD_URL",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logo := logoServer(t, http.StatusOK, "image/png")
			app := liveGatedApp(live)
			api := &accessAPI{apps: []map[string]any{app}}
			p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: logo.Client(), Logos: tc.logos})

			spec := gatedSpec(t, "")

			// The plan says so, and says it as a note rather than as drift: an
			// --apply will not touch the icon, and a plan that reported one
			// would be promising a change that will not happen.
			st, err := p.Inspect(context.Background(), spinup.Target{Spec: spec})
			if err != nil {
				t.Fatalf("inspect: %v", err)
			}
			if !strings.Contains(st.Detail, tc.note) {
				t.Errorf("the plan should explain why no icon was resolved; %q missing from %q", tc.note, st.Detail)
			}
			if strings.Contains(st.Detail, "spec sets none") {
				t.Errorf("an unresolvable logo must not be reported as a spec that asked for none: %q", st.Detail)
			}

			if _, err := p.Ensure(context.Background(), spinup.Target{Spec: spec}); err != nil {
				t.Fatalf("ensure: %v", err)
			}
			if got := api.lastBody["logo_url"]; got != live {
				t.Errorf("logo_url = %v, want the live icon kept (%q) — an unreachable registry is not evidence the icon is wrong", got, live)
			}
		})
	}
}

// An explicit URL still wins, and Placard is not consulted at all.
//
// The escape hatch matters: a service whose mark Placard has not been given yet
// can still be pointed at one by hand, and a spec that names a URL is naming it
// on purpose.
func TestEnsure_AnExplicitLogoURLBypassesPlacard(t *testing.T) {
	logo := logoServer(t, http.StatusOK, "image/png")
	logos := &fakeLogos{marks: map[string]string{"argosy": "https://cdn.example/placard-would-say-this.png"}}
	api := &accessAPI{}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: logo.Client(), Logos: logos})

	if _, err := p.Ensure(context.Background(), spinup.Target{Spec: gatedSpec(t, logo.URL)}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if logos.calls != 0 {
		t.Errorf("a spec naming a url must not consult Placard, got %d calls", logos.calls)
	}
	if got := api.lastBody["logo_url"]; got != logo.URL {
		t.Errorf("logo_url = %v, want the url the spec named", got)
	}
}

// An application that has no icon yet must not be told, for ever, that one is
// about to be set on it.
//
// The smaller sibling of TestEnsure_ABrokenSpecLogoDoesNotClearTheWorkingLiveOne,
// and the case an earlier fix's `live != ""` guard skipped. That guard reads like
// it is short-circuiting the create path; it is not, because logoDiff runs only
// when the application exists — so an empty live logo is an *existing*
// application with no icon, which was seven of the ten PRSR-38 audited.
//
// Nothing is destroyed here. What happens is that the plan names a URL it never
// checked and says it will set it, the apply fetches it, finds it dead and writes
// nothing, and the next run says exactly the same thing — with every --apply
// doing a full-replacement PUT of a gated application for a change that will not
// happen. It does not converge.
func TestInspect_ABrokenCandidateOnAnIconlessAppIsNotReportedAsDrift(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer dead.Close()

	api := &accessAPI{apps: []map[string]any{liveGatedApp("")}} // exists, no icon
	logos := &fakeLogos{marks: map[string]string{"argosy": dead.URL + "/mark.png"}}
	p := newAccessProv(t, api, AccessConfig{
		GroupID: testGroup, LogoClient: dead.Client(), Logos: logos,
	})
	spec := gatedSpec(t, "")

	st, err := p.Inspect(context.Background(), spinup.Target{Spec: spec})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if strings.Contains(st.Detail, "spec wants") {
		t.Errorf("the plan promised an icon the apply will not write: %q", st.Detail)
	}
	if !st.Matches {
		t.Errorf("an icon that cannot be written is not drift --apply would fix: %q", st.Detail)
	}
	if !strings.Contains(st.Detail, "shows the service's initials") {
		t.Errorf("the plan should say why no icon is written: %q", st.Detail)
	}

	// And the apply agrees: nothing to write, so nothing changes.
	if _, err := p.Ensure(context.Background(), spinup.Target{Spec: spec}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if got := api.lastBody["logo_url"]; got != "" {
		t.Errorf("logo_url = %v, want the empty string the plan implied", got)
	}
}

// A rotted icon is still reported when nothing was resolved to replace it.
//
// The keep note says the launcher shows the service's initials. If a dead URL is
// configured that sentence is wrong and the dead URL is invisible — which is the
// condition switchyard's tile sat in for months, and exactly what this whole area
// exists to surface. chronicle is the live case: a gated application Placard has
// never heard of, so every run takes this branch.
//
// A note rather than drift, because nothing will be written either way. It
// restores the detector without promising an action.
func TestInspect_AnUnresolvedLogoStillReportsARottedLiveOne(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer dead.Close()

	api := &accessAPI{apps: []map[string]any{liveGatedApp(dead.URL)}}
	logos := &fakeLogos{} // Placard has nothing for this slug
	p := newAccessProv(t, api, AccessConfig{
		GroupID: testGroup, LogoClient: dead.Client(), Logos: logos,
	})

	st, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, "")})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if !strings.Contains(st.Detail, "not a servable image") {
		t.Errorf("a dead live logo must still be reported when nothing replaced it: %q", st.Detail)
	}
	// Still not drift: --apply will not touch it, and a plan that said otherwise
	// would promise a change that never comes.
	if !st.Matches {
		t.Errorf("nothing will be written, so this is a note rather than drift: %q", st.Detail)
	}
}

// A spec naming an icon that does not serve must not clear the working one that
// is already there, and the plan must not promise that it will set it.
//
// The destructive shape, before the fix: live tile carries a working icon A, the
// spec resolves to B, B 404s. logoDiff reported `logo is A, spec wants B` without
// ever fetching B — so the plan said `update` naming B — and resolveLogo's
// logoBroken case discarded `current` and returned "", which desiredApp writes as
// an empty logo_url and PRSR-40 confirmed live really does remove the icon. Net:
// the tile ended with no icon and the plan had promised the opposite.
//
// logoUnknown two cases below was already making the opposite choice on the same
// question, which is the tell: "we could not check it" and "we checked and it is
// dead" want the same answer whenever there is something to lose.
//
// Reachable rather than theoretical: Placard reports a file `in_repo` from the
// repo's own contents, and jsDelivr serving a 404 for it — propagation lag after
// a rename is the obvious way — is a definite non-image answer, not a transport
// failure, so it lands on logoBroken and not logoUnknown.
func TestEnsure_ABrokenSpecLogoDoesNotClearTheWorkingLiveOne(t *testing.T) {
	const live = "https://cdn.example/working-mark.png"

	// Serves the live icon, 404s the one the spec asks for.
	const broken = "/broken-mark.png"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == broken {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	app := liveGatedApp(live)
	api := &accessAPI{apps: []map[string]any{app}}
	logos := &fakeLogos{marks: map[string]string{"argosy": srv.URL + broken}}
	p := newAccessProv(t, api, AccessConfig{
		GroupID: testGroup, LogoClient: srv.Client(), Logos: logos,
	})
	spec := gatedSpec(t, "") // resolves via Placard to the broken mark

	// The plan must not promise to set an icon that cannot be set.
	st, err := p.Inspect(context.Background(), spinup.Target{Spec: spec})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if strings.Contains(st.Detail, "spec wants") {
		t.Errorf("the plan promised an icon the apply will not set: %q", st.Detail)
	}
	if !strings.Contains(st.Detail, "is kept") {
		t.Errorf("the plan should say the existing icon is kept: %q", st.Detail)
	}

	// And the apply must not clear the working one.
	if _, err := p.Ensure(context.Background(), spinup.Target{Spec: spec}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if got := api.lastBody["logo_url"]; got != live {
		t.Errorf("logo_url = %v, want the working icon %q kept — a spec asking for a different icon did not ask for this one to be removed", got, live)
	}
}

// When the live icon *is* the rotted URL the spec asks for, the apply clears it,
// so the drift the plan reports can actually be cleared.
//
// The keep added for "a spec named a different icon and it does not serve" was
// over-broad by exactly one condition. Where `current == want`, `current` is not
// a working tile to protect — it is the URL checkLogo just proved dead — and
// writing it back makes the drift permanent: the plan reports "set correctly but
// not a servable image" for ever, NeedsAttention never clears, and every --apply
// is a full-replacement PUT of a gated application for a change that cannot
// happen.
//
// This is the state argosy and switchyard were both actually in, which is why it
// is the case the load check exists for: a hand-written URL that rotted after it
// was written. TestInspect_LogoUrlMatchesButDoesNotLoad pins the plan half; this
// is its missing Ensure counterpart.
func TestEnsure_ARottedLogoTheSpecStillAsksForIsCleared(t *testing.T) {
	dead := logoServer(t, http.StatusNotFound, "")
	rotted := dead.URL + "/sy_mark.svg"

	api := &accessAPI{apps: []map[string]any{liveGatedApp(rotted)}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: dead.Client()})
	spec := gatedSpec(t, rotted) // the spec names the very url that rotted

	// The plan reports it, and reports it as drift rather than a note: unlike an
	// unresolvable candidate, this one --apply really will act on.
	st, err := p.Inspect(context.Background(), spinup.Target{Spec: spec})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if st.Matches {
		t.Fatalf("a dead logo the spec asks for is drift the apply can fix: %q", st.Detail)
	}

	if _, err := p.Ensure(context.Background(), spinup.Target{Spec: spec}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if got := api.lastBody["logo_url"]; got != "" {
		t.Fatalf("logo_url = %v, want it cleared — writing the dead url back makes the drift permanent", got)
	}

	// And now it converges: with the icon cleared, the next plan reports a note
	// rather than drift, so NeedsAttention stops firing on a change that cannot
	// happen.
	api.apps = []map[string]any{liveGatedApp("")}
	again, err := p.Inspect(context.Background(), spinup.Target{Spec: spec})
	if err != nil {
		t.Fatalf("re-inspect: %v", err)
	}
	if !again.Matches {
		t.Errorf("the second plan should have nothing left to act on, got %q", again.Detail)
	}
}

// ─── which application is this hostname's? (PRSR-41) ────────────────────────

// bypassApp is the shape that made PRSR-41 real: an application scoped to a
// *path* beneath the hostname, whose only policy is `decision: bypass` — no
// Access authentication at all.
//
// It is a real object from the estate, not an invented adversarial case. The
// GitHub webhook must reach switchyard.zerogravity.industries/v1/external/github
// without an Access login, because it authenticates by HMAC instead, and that is
// safe exactly and only because the application is confined to that path.
func bypassApp(hostname string) map[string]any {
	return map[string]any{
		"id":                   "app-bypass",
		"uid":                  "app-bypass",
		"type":                 "self_hosted",
		"name":                 "github webhook (bypass)",
		"domain":               hostname + "/v1/external/github",
		"self_hosted_domains":  []any{hostname + "/v1/external/github"},
		"destinations":         []any{map[string]any{"type": "public", "uri": hostname + "/v1/external/github"}},
		"app_launcher_visible": false,
		"policies": []any{map[string]any{
			"id":       "pol-bypass",
			"name":     "public webhook (GitHub HMAC-authed)",
			"decision": "bypass",
			"reusable": false,
			"include":  []any{map[string]any{"everyone": map[string]any{}}},
		}},
	}
}

// A path-scoped application is not this hostname's application, and an update
// must never land on it.
//
// This is PRSR-41 in one test. The lookup stripped the path — deliberately, so a
// bookmark's URL and a self_hosted app's bare hostname compare equal — so the
// bypass app *matched* the hostname, and findApp took the first match. It sorts
// first here for the same reason it did live.
//
// What an --apply would then have done is the part that matters: desiredApp
// writes `domain` from the spec, so the bypass application's domain would have
// been rewritten from the webhook path to the bare hostname, widening an
// unauthenticated bypass to the whole service — while the real application sat
// untouched, so nothing looked like it had landed in the wrong place.
func TestFindApp_APathScopedApplicationIsNotThisHostnamesApp(t *testing.T) {
	logo := logoServer(t, http.StatusOK, "image/png")
	whole := liveGatedApp("")
	api := &accessAPI{apps: []map[string]any{bypassApp(testHost), whole}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: logo.Client()})

	st, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, logo.URL)})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if st.ExternalID != "app-1" {
		t.Fatalf("inspect resolved to %q, want the whole-host application app-1", st.ExternalID)
	}

	if _, err := p.Ensure(context.Background(), spinup.Target{Spec: gatedSpec(t, logo.URL)}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if strings.Contains(api.lastPath, "app-bypass") {
		t.Fatalf("the update was aimed at the path-scoped bypass application: %s %s", api.lastMethod, api.lastPath)
	}
	// And the update landed on the real application, which is the other half of
	// the same claim: aiming somewhere is not the same as not aiming at the
	// bypass, and a run that wrote to neither would pass the check above.
	if !strings.Contains(api.lastPath, "app-1") {
		t.Fatalf("the update should have been aimed at the whole-host application, got %s %s", api.lastMethod, api.lastPath)
	}
}

// A hostname served only by a path-scoped application has no application of its
// own, so the spec creates one.
//
// Correct rather than merely safe: Access matches the more specific path first,
// so a hostname-wide gate in front of a narrower bypass is the shape this estate
// already runs. Returning the bypass app here instead would be the original bug
// with one fewer application in the account.
func TestFindApp_OnlyAPathScopedApplicationReadsAsAbsent(t *testing.T) {
	logo := logoServer(t, http.StatusOK, "image/png")
	api := &accessAPI{apps: []map[string]any{bypassApp(testHost)}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: logo.Client()})

	st, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, logo.URL)})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if st.Exists {
		t.Fatalf("a path-scoped app is not this hostname's app, got Exists with id %q", st.ExternalID)
	}

	if _, err := p.Ensure(context.Background(), spinup.Target{Spec: gatedSpec(t, logo.URL)}); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if api.lastMethod != http.MethodPost {
		t.Errorf("want a create, got %s %s", api.lastMethod, api.lastPath)
	}
	if strings.Contains(api.lastPath, "app-bypass") {
		t.Errorf("the bypass application was written to: %s", api.lastPath)
	}
}

// Two applications genuinely fronting the same whole hostname is refused, not
// guessed at.
//
// spinup.ErrRefused rather than an ordinary error, so the orchestrator reports
// `refused` rather than `unknown`: the read succeeded, re-running will not
// change the answer, and what fixes it is a human editing the account. That is
// dns.go's pickCandidate reasoning, and the refused/unknown split PRSR-31 drew
// exists precisely so this does not print "could not be read — re-run" for ever.
func TestFindApp_TwoWholeHostApplicationsAreRefused(t *testing.T) {
	logo := logoServer(t, http.StatusOK, "image/png")
	first := liveGatedApp("")
	second := liveGatedApp("")
	second["id"] = "app-2"
	second["name"] = "argosy (duplicate)"
	api := &accessAPI{apps: []map[string]any{first, second}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: logo.Client()})

	_, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, logo.URL)})
	if err == nil {
		t.Fatal("two applications on one hostname must be refused, not resolved")
	}
	if !spinup.IsRefused(err) {
		t.Errorf("want a refusal the orchestrator reports as `refused`, got %v", err)
	}
	// Naming them is the whole use of the message: an operator has to know which
	// objects to go and look at.
	for _, want := range []string{"app-1", "app-2"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal must name the candidates; %q missing from %q", want, err)
		}
	}
}

func TestServesWholeHost(t *testing.T) {
	cases := []struct {
		domain string
		want   hostVerdict
		why    string
	}{
		{"argosy.zerogravity.industries", hostWhole, "a self_hosted app's bare hostname"},
		{"https://argosy.zerogravity.industries", hostWhole, "a bookmark carries a full URL"},
		{"https://argosy.zerogravity.industries/", hostWhole, "a trailing slash is the host, not a path under it"},
		{"ARGOSY.ZeroGravity.Industries", hostWhole, "hostnames are case-insensitive"},
		{"argosy.zerogravity.industries.", hostWhole, "a trailing dot is the same name"},
		{"argosy.zerogravity.industries/v1/external/github", hostPath, "a path beneath the host is somebody else's object"},
		{"https://argosy.zerogravity.industries/admin", hostPath, "a path beneath the host, spelled as a URL"},
		{"other.zerogravity.industries", hostPath, "a different host entirely"},
		{"", hostPath, "no domain at all"},
	}
	for _, tc := range cases {
		t.Run(tc.domain, func(t *testing.T) {
			got := servesWholeHost(rawApp{"domain": tc.domain}, testHost)
			if got != tc.want {
				t.Errorf("servesWholeHost(%q) = %v, want %v — %s", tc.domain, got, tc.want, tc.why)
			}
		})
	}
}

// All three spellings of what an application fronts are read, and a path
// disqualifies only when nothing names the host whole.
//
// A self_hosted application carries what it fronts twice, and every one on this
// account agrees across the two — checked 2026-08-26, all seven, the path-scoped
// bypass included. That is an observation about today, and this predicate gates a
// full-replacement PUT: if the two ever disagree, reading `domain` alone would
// call a path-scoped application this spec's and write to it, which is the exact
// failure PRSR-41 is about.
//
// The asymmetry is why it errs this way. A false "not ours" costs a redundant
// create that Access resolves by preferring the more specific path; a false
// "ours" costs somebody else's application.
func TestServesWholeHost_ReadsEverySpellingOfWhatItFronts(t *testing.T) {
	dest := func(uris ...string) []any {
		out := make([]any, 0, len(uris))
		for _, u := range uris {
			out = append(out, map[string]any{"type": "public", "uri": u})
		}
		return out
	}
	cases := []struct {
		name string
		app  rawApp
		want hostVerdict
	}{
		{
			"both spellings name the whole host — the ordinary live shape",
			rawApp{"domain": testHost, "destinations": dest(testHost)},
			hostWhole,
		},
		{
			"a bare-host domain with the path only in destinations is NOT ours",
			rawApp{"domain": testHost, "destinations": dest(testHost + "/v1/external/github")},
			hostPath,
		},
		{
			// The bypass as it actually is: the path in all three fields. Caught
			// by `domain` alone, but worth pinning as the shape that exists.
			"the live bypass, path in all three fields",
			rawApp{
				"domain":              testHost + "/v1/external/github",
				"destinations":        dest(testHost + "/v1/external/github"),
				"self_hosted_domains": []any{testHost + "/v1/external/github"},
			},
			hostPath,
		},
		{
			// Fronting the whole host AND a path under it is still fronting the
			// whole host. Calling this somebody else's makes the plan report
			// `create`, and --apply then stands up a *second* whole-host
			// application while the real one sits untouched and unrecorded — the
			// duplicate listApps exists to prevent. "Access prefers the more
			// specific path" does not rescue that: it only helps when the loser
			// is narrower, and here both are hostname-wide.
			"a whole-host destination alongside a path-scoped sibling is still ours",
			rawApp{"domain": testHost, "destinations": dest(testHost, testHost+"/admin")},
			hostWhole,
		},
		{
			// The third spelling. desiredApp already deletes this field by name
			// on a bookmark conversion and the bypass fixture carries the path
			// in it, so reading only two of the three was an enumeration gap
			// rather than a judgement call.
			"a path living only in self_hosted_domains disqualifies too",
			rawApp{"domain": testHost, "self_hosted_domains": []any{testHost + "/v1/external/github"}},
			hostPath,
		},
		{
			// The disagreement, both ways round, and the only state in which
			// reading a second list changes any answer at all — while the fields
			// agree, `domain` alone already decides.
			//
			// Neither answer is knowable here: which spelling is true depends on
			// the field Access honours, which is what this package does not know.
			// And both are wrong expensively — "not ours" makes the plan say
			// `create` and --apply stands up a duplicate whole-host application
			// that nothing afterwards reports; "ours" writes the spec onto an
			// application that may cover only a path, and lets DNS publish in
			// front of it. So it refuses, which is correct without knowing the
			// answer.
			"a path-only destinations beside a whole-host self_hosted_domains is undecidable",
			rawApp{
				"domain":              testHost,
				"destinations":        dest(testHost + "/v1/external/github"),
				"self_hosted_domains": []any{testHost},
			},
			hostAmbiguous,
		},
		{
			"a path-only self_hosted_domains beside a whole-host destinations is undecidable",
			rawApp{
				"domain":              testHost,
				"destinations":        dest(testHost),
				"self_hosted_domains": []any{testHost + "/admin"},
			},
			hostAmbiguous,
		},
		{
			// Within one field, a whole-host entry alongside a path-scoped
			// sibling still passes — the rule is per field, not per entry.
			"the within-field rule still holds for self_hosted_domains",
			rawApp{
				"domain":              testHost,
				"self_hosted_domains": []any{testHost, testHost + "/admin"},
			},
			hostWhole,
		},
		{
			"all three naming the whole host — the live shape, all seven of them",
			rawApp{
				"domain":              testHost,
				"destinations":        dest(testHost),
				"self_hosted_domains": []any{testHost},
			},
			hostWhole,
		},
		{
			"a destination for some other host is not this predicate's business",
			rawApp{"domain": testHost, "destinations": dest(testHost, "other.example.com/admin")},
			hostWhole,
		},
		{
			"no destinations key at all — a bookmark, and the older self_hosted shape",
			rawApp{"domain": "https://" + testHost},
			hostWhole,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := servesWholeHost(tc.app, testHost); got != tc.want {
				t.Errorf("servesWholeHost = %v, want %v", got, tc.want)
			}
		})
	}
}

// A recorded application that somebody has since scoped to a path is still
// there, and a failed delete must say so.
//
// This is the regression PRSR-41's narrowing introduced and review caught. While
// findApp returned the first application whose domain reduced to the hostname,
// "nothing serves this hostname" was a fair reading of nil. Once it narrowed to
// whole-host applications, a hostname-shaped re-read stopped seeing a path-scoped
// remnant of *our own* application — so a failed DELETE reported success while
// the gate stood, which is the revoked-not-recorded class: silent, and surviving
// a re-run.
//
// confirmGone therefore asks about the id, not the hostname.
func TestTeardown_ARecordedAppScopedToAPathIsStillThere(t *testing.T) {
	api := &accessAPI{
		deleteStatus: http.StatusInternalServerError,
		apps: []map[string]any{{
			// Our recorded application, hand-edited to a path since we wrote it.
			"id": "app-1", "type": "self_hosted", "name": "Argosy",
			"domain": testHost + "/admin",
		}},
	}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup})

	_, err := p.Teardown(context.Background(), spinup.Target{Spec: gatedSpec(t, "")},
		model.ServiceResource{ExternalID: "app-1"})
	if err == nil {
		t.Fatal("the recorded application still exists, so the delete must not report success")
	}
	if !strings.Contains(err.Error(), "still there") {
		t.Errorf("the error should say the application is still there, got %v", err)
	}
}

// A path-scoped application that was never ours does not block a teardown.
//
// The counterpart to the test above, and the reason confirmGone asks about the
// id first rather than simply widening back to "anything on this hostname". The
// GitHub webhook's bypass is not this spec's application — that is the whole of
// PRSR-41 — so it is not evidence our delete failed, and treating it as one
// would turn an object nobody may touch into a permanent teardown failure.
func TestTeardown_ABypassOnAPathDoesNotBlockIt(t *testing.T) {
	api := &accessAPI{
		deleteStatus: http.StatusNotFound,
		apps:         []map[string]any{bypassApp(testHost)},
	}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup})

	_, err := p.Teardown(context.Background(), spinup.Target{Spec: gatedSpec(t, "")},
		model.ServiceResource{ExternalID: "app-gone"})
	if err != nil {
		t.Fatalf("a path-scoped application was never this spec's, so it cannot hold up its teardown: %v", err)
	}
}

// A create in front of an existing path-scoped application says so in the plan.
//
// Creating here is correct — Access matches the more specific path first — but
// "correct because of a rule you have to know" is worth a line. Nobody knowing
// that rule, or that these objects existed at all, is what let PRSR-41 sit
// unnoticed in the account.
func TestInspect_ACreateNamesThePathScopedApplicationsItLandsInFrontOf(t *testing.T) {
	logo := logoServer(t, http.StatusOK, "image/png")
	api := &accessAPI{apps: []map[string]any{bypassApp(testHost)}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: logo.Client()})

	st, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, logo.URL)})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if st.Exists {
		t.Fatal("a path-scoped app is not this hostname's app")
	}
	for _, want := range []string{"path beneath it", "app-bypass"} {
		if !strings.Contains(st.Detail, want) {
			t.Errorf("the plan should name what already serves a path here; %q missing from %q", want, st.Detail)
		}
	}
}

// An application whose own spellings disagree is refused, not resolved.
//
// findApp checks this before counting whole-host candidates, because an
// application nobody can classify is exactly the one that might or might not
// belong in that count.
//
// spinup.ErrRefused rather than an ordinary error for the reason pickCandidate
// uses it: the read succeeded, re-running will not change the answer, and what
// fixes it is a human editing the account. It also holds the DNS step, so a
// service meant to be gated is not published in front of an application whose
// coverage nobody could establish.
func TestFindApp_AnApplicationThatDescribesItselfInconsistentlyIsRefused(t *testing.T) {
	logo := logoServer(t, http.StatusOK, "image/png")
	app := liveGatedApp("")
	app["id"] = "app-mixed"
	app["destinations"] = []any{map[string]any{"type": "public", "uri": testHost + "/v1/external/github"}}
	app["self_hosted_domains"] = []any{testHost} // disagrees with destinations

	api := &accessAPI{apps: []map[string]any{app}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: logo.Client()})

	_, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, logo.URL)})
	if err == nil {
		t.Fatal("an application whose spellings disagree must be refused, not guessed at")
	}
	if !spinup.IsRefused(err) {
		t.Errorf("want a refusal the orchestrator reports as `refused`, got %v", err)
	}
	for _, want := range []string{"app-mixed", "destinations", "self_hosted_domains"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal must name the application and the fields that disagree; %q missing from %q", want, err)
		}
	}
}

// An application whose spellings disagree cannot confirm a teardown either.
//
// servesWholeHost grew a third answer and both call sites had to decide what to
// do with it. findApp refuses; confirmGone tested `== hostWhole`, so
// hostAmbiguous fell through the equality into the same bucket as hostPath —
// "was never this spec's, not evidence our delete failed" — and the function
// returned nil, claiming the teardown succeeded.
//
// hostPath earns that pass because Purser *knows* the application was never this
// spec's. hostAmbiguous is the state where it knows nothing, which is Teardown's
// third documented outcome — the read completed and its answer cannot be
// classified — and the one place in this file where the undecidable answer must
// not resolve to "absent". PRSR-34's walk will read a nil here as licence to drop
// the service_resource row, after which the remaining application is tracked by
// nothing.
//
// Erroring is the safe direction here in a way it is not in findApp: a wrong
// error costs a noisy retry, a wrong nil costs a removal recorded over a live
// gate.
func TestTeardown_AnInconsistentApplicationCannotConfirmTheGateIsDown(t *testing.T) {
	other := liveGatedApp("")
	other["id"] = "app-mixed"
	other["destinations"] = []any{map[string]any{"type": "public", "uri": testHost}}
	other["self_hosted_domains"] = []any{testHost + "/admin"} // disagrees

	api := &accessAPI{
		deleteStatus: http.StatusInternalServerError,
		apps:         []map[string]any{other}, // the recorded id is already gone
	}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup})

	_, err := p.Teardown(context.Background(), spinup.Target{Spec: gatedSpec(t, "")},
		model.ServiceResource{ExternalID: "app-recorded-and-gone"})
	if err == nil {
		t.Fatal("an application that may gate this hostname must not be read as nothing gating it")
	}
	for _, want := range []string{"app-mixed", "could not be confirmed gone", "inconsistently"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error should say what could not be established; %q missing from %q", want, err)
		}
	}
}

// ─── the mark's proportions (PRSR-43) ───────────────────────────────────────

// The band, and why each row sits where it does. The numbers on the left are
// real: three are the marks Placard publishes today, and 1169×512 is argosy's
// canonical mark as it stood on 2026-08-27 — the only non-square one in the
// repo, and the reason this check exists.
func TestLogoShape_TheBandClearsEveryRealMarkAndCatchesArgosy(t *testing.T) {
	for _, tc := range []struct {
		w, h     int
		squarish bool
		why      string
	}{
		{512, 512, true, "lyceum and placard: exactly 1:1"},
		{482, 512, true, "switchyard: 0.94:1, the tightest real mark"},
		{1169, 512, false, "argosy before placard#6: 2.28:1, cropped to its centre in the tile"},
		{512, 1169, false, "the same mark on its side — a square tile crops a portrait exactly as badly"},
		{600, 512, true, "1.17:1, inside the band: a designer letterboxing a glyph slightly"},
		{700, 512, false, "1.37:1, outside it"},
		{512, 640, true, "1:1.25 is the boundary and is in"},
		{512, 660, false, "1:1.29 is out"},
		{1, 1, true, "degenerate but square"},
	} {
		got := logoShape{w: tc.w, h: tc.h}.squarish()
		if got != tc.squarish {
			t.Errorf("logoShape{%d, %d}.squarish() = %v, want %v — %s", tc.w, tc.h, got, tc.squarish, tc.why)
		}
	}
}

// The band is symmetric in the ratio, which is not a coincidence to be
// refactored away: 0.8 is 1/1.25, because the tile is square and has no
// preference about which way a mark is wrong.
func TestLogoShape_TheBandIsSymmetric(t *testing.T) {
	if minLogoAspect*maxLogoAspect != 1 {
		t.Errorf("min %v and max %v must be reciprocals — a square tile crops tall and wide marks alike", minLogoAspect, maxLogoAspect)
	}
}

// An unmeasured shape is neither squarish nor off-square, and above all it is
// not a note. Never treat unmeasurable as bad — the same rule logoUnknown makes
// about a fetch that did not complete.
func TestLogoShape_UnmeasuredSaysNothing(t *testing.T) {
	var none logoShape
	if none.measured() {
		t.Error("a zero shape was not measured")
	}
	if none.squarish() {
		t.Error("squarish() must not answer yes for something it never read")
	}
	if n := none.note("https://example.test/mark.svg"); n != "" {
		t.Errorf("an unmeasured mark reports nothing, got %q", n)
	}
	// …and neither does one that is fine, which is what keeps the note out of
	// every ordinary plan.
	if n := (logoShape{512, 512}).note("https://example.test/mark.png"); n != "" {
		t.Errorf("a square mark reports nothing, got %q", n)
	}
}

// The number in the message is always the long side, with the colon saying which
// way round — so "2.28:1" and "1:2.28" are two different marks and neither reads
// as the other.
func TestLogoShape_AspectNamesTheLongSide(t *testing.T) {
	if got := (logoShape{1169, 512}).aspect(); got != "2.28:1" {
		t.Errorf("wide mark aspect = %q, want 2.28:1", got)
	}
	if got := (logoShape{512, 1169}).aspect(); got != "1:2.28" {
		t.Errorf("tall mark aspect = %q, want 1:2.28", got)
	}
}

// The dimensions come out of the fetch checkLogo was already making — the whole
// argument for putting this here rather than in a second request.
func TestCheckLogo_MeasuresTheImageFromTheSameFetch(t *testing.T) {
	srv := imageServer(t, "image/png", pngOfSize(t, 1169, 512))
	p := NewAccess(AccessConfig{LogoClient: srv.Client()})

	verdict, shape, err := p.checkLogo(context.Background(), srv.URL)
	if verdict != logoOK || err != nil {
		t.Fatalf("a served png is fine: verdict %v, err %v", verdict, err)
	}
	if shape.w != 1169 || shape.h != 512 {
		t.Fatalf("want 1169×512 read off the body, got %+v", shape)
	}
	if shape.squarish() {
		t.Error("2.28:1 is not squarish")
	}
}

// An SVG has no header of this kind, and a body nothing can decode must report
// nothing rather than guess. It is still a perfectly good logo: the verdict stays
// logoOK and only the measurement is absent.
func TestCheckLogo_AnUndecodableBodyIsUnmeasuredNotBroken(t *testing.T) {
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1169 512"/>`)
	srv := imageServer(t, "image/svg+xml", svg)
	p := NewAccess(AccessConfig{LogoClient: srv.Client()})

	verdict, shape, err := p.checkLogo(context.Background(), srv.URL)
	if verdict != logoOK || err != nil {
		t.Fatalf("an svg is a servable image: verdict %v, err %v", verdict, err)
	}
	if shape.measured() {
		t.Fatalf("nothing here can be decoded, so nothing should be reported: %+v", shape)
	}
	// The viewBox says 1169×512 and is deliberately not read. Parsing it would
	// mean this package growing an SVG reader to answer a question the ticket
	// said to leave unanswered.
	if n := shape.note(srv.URL); n != "" {
		t.Errorf("an unmeasured mark says nothing, got %q", n)
	}
}

// The format is sniffed from the bytes, not taken from Content-Type. A header
// that lies must not produce a measurement of a file that was never read.
func TestCheckLogo_TheFormatComesFromTheBytesNotTheHeader(t *testing.T) {
	srv := imageServer(t, "image/png", []byte("this is not a png at all"))
	p := NewAccess(AccessConfig{LogoClient: srv.Client()})

	verdict, shape, err := p.checkLogo(context.Background(), srv.URL)
	if verdict != logoOK || err != nil {
		// Still logoOK: the status and content type are what decide servability,
		// and this file has never claimed to validate image *contents*.
		t.Fatalf("verdict %v, err %v", verdict, err)
	}
	if shape.measured() {
		t.Fatalf("a body that is not an image cannot be measured, got %+v", shape)
	}
}

// The plan says so, and the step stays ok. This is the state the check exists
// for: everything about the application is already correct, so without the note
// a cropped tile has nothing at all to surface it.
func TestInspect_AnOffSquareMarkIsANoteNotDrift(t *testing.T) {
	srv := imageServer(t, "image/png", pngOfSize(t, 1169, 512))
	api := &accessAPI{apps: []map[string]any{liveGatedApp(srv.URL)}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: srv.Client()})

	st, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, srv.URL)})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if !st.Matches {
		// The whole difference from a broken logo. A mark that loads is not
		// drift — there is nothing for --apply to write that would fix it, and
		// reporting it as drift would have every plan promise an update that
		// changes nothing, for ever.
		t.Fatalf("proportions are a note, not something --apply can fix: %+v (%s)", st, st.Detail)
	}
	for _, want := range []string{"1169×512", "2.28:1", "cropped"} {
		if !strings.Contains(st.Detail, want) {
			t.Errorf("the plan should say %q, got %q", want, st.Detail)
		}
	}
}

// A square mark is silent. Without this the note becomes wallpaper on every
// plan and stops being read at all.
func TestInspect_ASquareMarkSaysNothingAboutItsShape(t *testing.T) {
	srv := imageServer(t, "image/png", pngOfSize(t, 512, 512))
	api := &accessAPI{apps: []map[string]any{liveGatedApp(srv.URL)}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: srv.Client()})

	st, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, srv.URL)})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if strings.Contains(st.Detail, "cropped") {
		t.Errorf("a 1:1 mark has nothing to report, got %q", st.Detail)
	}
}

// The rule the ticket is most explicit about: this must not become a fourth
// fatal case. A gated application is a DNS prerequisite, so refusing here would
// leave a service unpublished over an icon — and a letterboxed icon still beats
// two grey initials.
func TestEnsure_AnOffSquareMarkIsStillWrittenAndSaysWhy(t *testing.T) {
	srv := imageServer(t, "image/png", pngOfSize(t, 1169, 512))
	api := &accessAPI{apps: []map[string]any{liveGatedApp("")}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: srv.Client()})

	res, err := p.Ensure(context.Background(), spinup.Target{Spec: gatedSpec(t, srv.URL)})
	if err != nil {
		t.Fatalf("a badly proportioned icon must not fail the step: %v", err)
	}
	if got := api.lastBody["logo_url"]; got != srv.URL {
		t.Fatalf("the icon is written anyway, want %q in the body, got %v", srv.URL, got)
	}
	if !strings.Contains(res.Detail, "cropped") {
		t.Errorf("the result should say the tile will crop it, got %q", res.Detail)
	}
}

// Drift and the shape are separate answers about the same URL. A repoint to a
// badly proportioned mark is still a repoint — the note travels beside it rather
// than replacing it, so `--apply` is not withheld and the operator is told what
// they are about to get.
func TestInspect_ARepointToAnOffSquareMarkIsBothDriftAndANote(t *testing.T) {
	srv := imageServer(t, "image/png", pngOfSize(t, 1169, 512))
	api := &accessAPI{apps: []map[string]any{liveGatedApp("https://cdn.test/old.png")}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: srv.Client()})

	st, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, srv.URL)})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if st.Matches {
		t.Fatal("a different url is drift")
	}
	if !strings.Contains(st.Detail, "spec wants") {
		t.Errorf("the drift line should survive, got %q", st.Detail)
	}
	if !strings.Contains(st.Detail, "cropped") {
		t.Errorf("the shape of what is about to be written should be named too, got %q", st.Detail)
	}
}

// The branch where nothing is resolved — Placard has no mark for the slug, or
// could not be asked — is the only chance anybody gets to hear about the mark
// that is already up, since --apply will not touch it either way.
func TestInspect_AnUnresolvedLogoStillReportsTheLiveMarksShape(t *testing.T) {
	srv := imageServer(t, "image/png", pngOfSize(t, 1169, 512))
	api := &accessAPI{apps: []map[string]any{liveGatedApp(srv.URL)}}
	p := newAccessProv(t, api, AccessConfig{
		GroupID: testGroup, LogoClient: srv.Client(),
		// No Logos resolver: the unconfigured deployment, which resolves to
		// logoSourceKeep and writes nothing.
	})

	st, err := p.Inspect(context.Background(), spinup.Target{Spec: gatedSpec(t, string(spinup.LogoPlacard))})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if !st.Matches {
		t.Fatalf("nothing was resolved, so there is nothing to call drift: %+v (%s)", st, st.Detail)
	}
	if !strings.Contains(st.Detail, "cropped") {
		t.Errorf("the live mark's shape should still be reported, got %q", st.Detail)
	}
}

// The apply says what the plan said. `logoDiff` measures the live mark on the
// keep branch (TestInspect_AnUnresolvedLogoStillReportsTheLiveMarksShape); so
// must `resolveLogo`, or an operator who runs --apply and reads its output
// learns less than one who read the plan — and on this branch there is no drift
// line, so the apply's Detail is the last thing that could mention it.
func TestEnsure_AnUnresolvedLogoStillReportsTheLiveMarksShape(t *testing.T) {
	srv := imageServer(t, "image/png", pngOfSize(t, 1169, 512))
	api := &accessAPI{apps: []map[string]any{liveGatedApp(srv.URL)}}
	p := newAccessProv(t, api, AccessConfig{GroupID: testGroup, LogoClient: srv.Client()})

	res, err := p.Ensure(context.Background(), spinup.Target{Spec: gatedSpec(t, string(spinup.LogoPlacard))})
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	// Unchanged, which is the point: nothing was resolved, so the tile is
	// carried forward exactly as it was and only the account of it changes.
	if got := api.lastBody["logo_url"]; got != srv.URL {
		t.Fatalf("the live tile must be carried forward, want %q, got %v", srv.URL, got)
	}
	if !strings.Contains(res.Detail, "could not be asked") && !strings.Contains(res.Detail, "not set") {
		t.Errorf("the keep note should survive, got %q", res.Detail)
	}
	if !strings.Contains(res.Detail, "cropped") {
		t.Errorf("the apply should report the shape the plan reported, got %q", res.Detail)
	}
}
