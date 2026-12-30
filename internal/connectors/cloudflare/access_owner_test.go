package cloudflare

// The owner-only rules (SERV-509), driven through the real orchestrator so that
// "refused" is asserted together with what it promises: nothing was written, to
// Access or to DNS.

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Einlanzerous/purser/internal/model"
	"github.com/Einlanzerous/purser/internal/spinup"
)

const (
	ownHost   = "argosy." + testZoneName
	otherHost = "other." + testZoneName
)

// ─── fixtures ──────────────────────────────────────────────────────────────

// appOn is a self_hosted application on host referencing one policy.
func appOn(id, host, policy string) map[string]any {
	return map[string]any{
		"id": id, "aud": "aud-" + id, "type": "self_hosted", "name": "Argosy",
		"domain": host, "self_hosted_domains": []any{host},
		"destinations":         []any{map[string]any{"type": "public", "uri": host}},
		"app_launcher_visible": true,
		"policies": []any{map[string]any{
			"id": policy, "decision": "allow", "reusable": true, "name": "shared",
		}},
	}
}

func privateApp(host string) map[string]any {
	a := appOn("app-private", host, "x")
	a["policies"] = []any{privateCopy()}
	return a
}

func tileOn(id, host string) map[string]any {
	return map[string]any{"id": id, "type": "bookmark", "name": "Argosy",
		"domain": "https://" + host, "app_launcher_visible": true, "policies": []any{}}
}

// listingUnderExtraNames moves app to another hostname and keeps host only among
// its extra ones.
func listingUnderExtraNames(app map[string]any, field, host string) map[string]any {
	app["domain"] = otherHost
	app["self_hosted_domains"] = []any{otherHost}
	app["destinations"] = []any{map[string]any{"type": "public", "uri": otherHost}}
	switch field {
	case "self_hosted_domains":
		app["self_hosted_domains"] = []any{otherHost, host}
	case "destinations":
		app["destinations"] = []any{
			map[string]any{"type": "public", "uri": otherHost},
			map[string]any{"type": "public", "uri": host},
		}
	}
	return app
}

type ownerEdge struct {
	t    *testing.T
	z    *fakeZone
	api  *accessAPI
	prov *AccessProvisioner
	svc  *spinup.Service
	st   *memStore
}

func newOwnerEdge(t *testing.T, api *accessAPI, cfg AccessConfig) ownerEdge {
	t.Helper()
	if cfg.GroupID == "" {
		cfg.GroupID = testGroup
	}
	z := newZone()
	prov := newAccessProv(t, api, cfg)
	st := newMemStore()
	return ownerEdge{t: t, z: z, api: api, prov: prov, st: st,
		svc: newSpinup(st, spinup.NewRegistry(dnsFor(t, z), prov))}
}

func specFor(access spinup.AccessShape) spinup.ServiceSpec {
	return spinup.ServiceSpec{
		Key: "argosy", DisplayName: "Argosy", Hostname: ownHost,
		Mode: spinup.ModeDirect, Upstream: "100.64.0.7",
		Access: access, Logo: spinup.LogoNone,
	}
}

func (e ownerEdge) ensure(access spinup.AccessShape, prune bool) *spinup.Result {
	e.t.Helper()
	res, err := e.svc.Ensure(context.Background(), spinup.Request{Spec: specFor(access), Apply: true, Actor: "cli", Prune: prune})
	if err != nil {
		e.t.Fatalf("ensure: %v", err)
	}
	return res
}

// wantRefused asserts the Access step was refused and nothing at all was
// written.
func (e ownerEdge) wantRefused(res *spinup.Result, contains string) {
	e.t.Helper()
	f := findingFor(e.t, res, model.ResourceAccessApp)
	if f.Status != spinup.StepRefused || !strings.Contains(f.Err, contains) {
		e.t.Errorf("access step = %s %q, want refused mentioning %q", f.Status, f.Err, contains)
	}
	e.wantNothingWritten(res)
}

func (e ownerEdge) wantNothingWritten(res *spinup.Result) {
	e.t.Helper()
	if d := findingFor(e.t, res, model.ResourceDNSRecord); d.Status != spinup.StepBlocked {
		e.t.Errorf("DNS step = %s, want blocked (%s)", d.Status, d.Detail)
	}
	if len(e.api.writes) != 0 {
		e.t.Errorf("Access was written: %v", e.api.writes)
	}
	if e.z.writes() != 0 {
		e.t.Errorf("DNS was written: %v", e.z.callLog())
	}
}

// ─── existing applications ─────────────────────────────────────────────────

func TestOwner_AnExistingAppThatIsNotWhatWasAskedIsRefused(t *testing.T) {
	cases := []struct {
		name  string
		app   func() map[string]any
		ask   spinup.AccessShape
		prune bool
		want  string
	}{
		{"no --access on a members app", func() map[string]any { return appOn("a", ownHost, testMembersPolicy) }, "", false, "is members"},
		{"no --access on a private members copy", func() map[string]any { return privateApp(ownHost) }, "", false, "is members"},
		{"gated on an owner-only app", func() map[string]any { return appOn("a", ownHost, testSelfPolicy) }, spinup.AccessGated, false, "is owner only"},
		{"gate to bookmark", func() map[string]any { return appOn("a", ownHost, testMembersPolicy) }, spinup.AccessBookmark, false, "type"},
		{"owner gate to bookmark", func() map[string]any { return appOn("a", ownHost, testSelfPolicy) }, spinup.AccessBookmark, false, "type"},
		{"bookmark to gated", func() map[string]any { return tileOn("a", ownHost) }, spinup.AccessGated, false, "type"},
		{"bookmark to self", func() map[string]any { return tileOn("a", ownHost) }, "", false, "type"},
		{"none on a gate", func() map[string]any { return appOn("a", ownHost, testSelfPolicy) }, spinup.AccessNone, false, "never removes a gate"},
		{"none --prune on a gate", func() map[string]any { return appOn("a", ownHost, testSelfPolicy) }, spinup.AccessNone, true, "never removes a gate"},
		{"none on a tile", func() map[string]any { return tileOn("a", ownHost) }, spinup.AccessNone, false, "never removes a gate"},
		{"none --prune on a tile", func() map[string]any { return tileOn("a", ownHost) }, spinup.AccessNone, true, "never removes a gate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newOwnerEdge(t, &accessAPI{apps: []map[string]any{tc.app()}}, AccessConfig{})
			// Purser's own record, so --prune has something it could act on.
			e.st.rows[rowKey(ownHost, model.ResourceAccessApp)] = model.ServiceResource{
				ServiceKey: "argosy", Hostname: ownHost, Kind: model.ResourceAccessApp,
				ExternalID: "a", Status: model.ResourceActive,
			}
			e.wantRefused(e.ensure(tc.ask, tc.prune), tc.want)
		})
	}
}

// An application for another hostname that lists this one is in front of it, so
// no shape creates a second application over it or treats it as absent.
func TestOwner_AnAppFoundOnlyThroughItsExtraHostnamesIsNeverAbsent(t *testing.T) {
	for _, field := range []string{"self_hosted_domains", "destinations"} {
		for _, ask := range []spinup.AccessShape{"", spinup.AccessGated, spinup.AccessBookmark, spinup.AccessNone} {
			t.Run(field+"/"+string(ask), func(t *testing.T) {
				app := listingUnderExtraNames(appOn("a", ownHost, testSelfPolicy), field, ownHost)
				e := newOwnerEdge(t, &accessAPI{apps: []map[string]any{app}}, AccessConfig{})
				e.wantRefused(e.ensure(ask, true), "another hostname already covers")
			})
		}
	}
}

func TestOwner_AWildcardOverTheHostnameCreatesNothing(t *testing.T) {
	for _, ask := range []spinup.AccessShape{"", spinup.AccessGated, spinup.AccessBookmark, spinup.AccessNone} {
		t.Run(string(ask), func(t *testing.T) {
			e := newOwnerEdge(t, &accessAPI{apps: []map[string]any{appOn("w", "*."+testZoneName, testMembersPolicy)}}, AccessConfig{})
			e.wantRefused(e.ensure(ask, false), "another hostname already covers")
		})
	}
}

// The recorded application was pointed elsewhere since: it still exists, so
// `none --prune` neither forgets it nor deletes it.
func TestOwner_NonePruneKeepsARecordedAppThatMoved(t *testing.T) {
	e := newOwnerEdge(t, &accessAPI{apps: []map[string]any{appOn("a", otherHost, testSelfPolicy)}}, AccessConfig{})
	row := model.ServiceResource{ServiceKey: "argosy", Hostname: ownHost, Kind: model.ResourceAccessApp,
		ExternalID: "a", Status: model.ResourceActive}
	e.st.rows[rowKey(ownHost, model.ResourceAccessApp)] = row
	e.wantRefused(e.ensure(spinup.AccessNone, true), "still exists")
	if got := e.st.rows[rowKey(ownHost, model.ResourceAccessApp)].Status; got != model.ResourceActive {
		t.Errorf("row = %s, want active", got)
	}
}

// Ensure reads again, so an application changed after the plan is still
// refused.
func TestOwner_EnsureRefusesOnItsOwnRead(t *testing.T) {
	for name, tc := range map[string]struct {
		app map[string]any
		ask spinup.AccessShape
	}{
		"members, asked self": {appOn("a", ownHost, testMembersPolicy), spinup.AccessSelf},
		"owner, asked gated":  {appOn("a", ownHost, testSelfPolicy), spinup.AccessGated},
		"owner, asked none":   {appOn("a", ownHost, testSelfPolicy), spinup.AccessNone},
	} {
		t.Run(name, func(t *testing.T) {
			api := &accessAPI{apps: []map[string]any{tc.app}}
			p := newAccessProv(t, api, AccessConfig{GroupID: testGroup})
			_, err := p.Ensure(context.Background(), spinup.Target{Spec: specFor(tc.ask)})
			if !spinup.IsRefused(err) {
				t.Errorf("err = %v, want refused", err)
			}
			if len(api.writes) != 0 {
				t.Errorf("wrote %v", api.writes)
			}
		})
	}
}

// pathOnly is an application whose `domain` is the bare host while the named
// lists cover only something narrower, so it gates that and not the host.
func pathOnly(app map[string]any, narrower string, fields ...string) map[string]any {
	for _, f := range fields {
		if f == "destinations" {
			app[f] = []any{map[string]any{"type": "public", "uri": narrower}}
		} else {
			app[f] = []any{narrower}
		}
	}
	return app
}

// Such an app is not the host's gate, so it is never adopted as one: the
// hostname-wide gate is created in front of it.
func TestOwner_APathOnlyAppWithABareDomainIsNotTheHostsGate(t *testing.T) {
	for name, app := range map[string]map[string]any{
		"both lists":        pathOnly(appOn("p", ownHost, testSelfPolicy), ownHost+"/admin", "destinations", "self_hosted_domains"),
		"a port":            pathOnly(appOn("p", ownHost, testSelfPolicy), ownHost+":8443", "destinations", "self_hosted_domains"),
		"destinations only": pathOnly(appOn("p", ownHost, testSelfPolicy), ownHost+"/admin", "destinations"),
	} {
		t.Run(name, func(t *testing.T) {
			if name == "destinations only" {
				delete(app, "self_hosted_domains")
			}
			e := newOwnerEdge(t, &accessAPI{apps: []map[string]any{app}}, AccessConfig{})
			res := e.ensure("", false)
			if f := findingFor(t, res, model.ResourceAccessApp); f.Status != spinup.StepCreate || !f.Applied {
				t.Errorf("access step = %s %q, want a new gate created", f.Status, f.Err)
			}
		})
	}
}

// ─── creating ──────────────────────────────────────────────────────────────

func TestOwner_DefaultCreatesOnlyAReferenceToTheOwnerPolicy(t *testing.T) {
	e := newOwnerEdge(t, &accessAPI{}, AccessConfig{})
	res := e.ensure("", false)

	if res.Spec.Access != spinup.AccessSelf {
		t.Errorf("access = %q, want self", res.Spec.Access)
	}
	if f := findingFor(t, res, model.ResourceAccessApp); f.Status != spinup.StepCreate || !f.Applied {
		t.Fatalf("access step = %s %q", f.Status, f.Err)
	}
	if !slices.Equal(e.api.writes, []string{"POST /accounts/" + testAccount + "/access/apps"}) {
		t.Errorf("writes = %v", e.api.writes)
	}
	got, _ := json.Marshal(e.api.apps[0]["policies"])
	if string(got) != `[{"id":"`+testSelfPolicy+`","precedence":1}]` {
		t.Errorf("policies = %s", got)
	}
	if e.z.writes() != 1 {
		t.Errorf("DNS should follow the gate: %v", e.z.callLog())
	}
}

func TestOwner_DNSWaitsForTheSelfGateToLand(t *testing.T) {
	for name, api := range map[string]*accessAPI{
		"create failed": {createStatus: http.StatusInternalServerError},
		"gained a second policy": {createAs: func(a map[string]any) {
			a["policies"] = []any{map[string]any{"id": testSelfPolicy}, map[string]any{"id": "extra", "decision": "bypass"}}
		}},
		"came back without policies": {createAs: func(a map[string]any) { delete(a, "policies") }},
		"came back as members": {createAs: func(a map[string]any) {
			a["policies"] = []any{map[string]any{"id": testMembersPolicy}}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newOwnerEdge(t, api, AccessConfig{})
			res := e.ensure("", false)
			if f := findingFor(t, res, model.ResourceAccessApp); f.Status != spinup.StepFailed {
				t.Errorf("access step = %s %q, want failed", f.Status, f.Err)
			}
			if d := findingFor(t, res, model.ResourceDNSRecord); d.Status != spinup.StepBlocked {
				t.Errorf("DNS step = %s, want blocked", d.Status)
			}
			if e.z.writes() != 0 {
				t.Errorf("DNS was written: %v", e.z.callLog())
			}
		})
	}
}

// ─── a list that could not be read ─────────────────────────────────────────

func TestOwner_AnAppListThatCannotBeReadIsNeverNoApplication(t *testing.T) {
	ok := func(body string) func(string) (int, string) {
		return func(string) (int, string) { return http.StatusOK, body }
	}
	cases := map[string]func(string) (int, string){
		"null result":    ok(`{"success":true,"result":null}`),
		"no result":      ok(`{"success":true}`),
		"null entry":     ok(`{"success":true,"result":[null]}`),
		"not a list":     ok(`{"success":true,"result":{}}`),
		"short of total": ok(`{"success":true,"result":[],"result_info":{"total_pages":1,"total_count":3}}`),
		"repeated page":  ok(`{"success":true,"result":[{"id":"x","type":"bookmark"}],"result_info":{"total_pages":2,"total_count":2}}`),
		"second page fails": func(page string) (int, string) {
			if page == "1" {
				return http.StatusOK, `{"success":true,"result":[{"id":"x"}],"result_info":{"total_pages":2,"total_count":2}}`
			}
			return http.StatusInternalServerError, `{"success":false}`
		},
		"endless pages": ok(`{"success":true,"result":[],"result_info":{"total_pages":1000}}`),
	}
	for name, body := range cases {
		for _, ask := range []spinup.AccessShape{"", spinup.AccessNone, spinup.AccessBookmark} {
			t.Run(name+"/"+string(ask), func(t *testing.T) {
				e := newOwnerEdge(t, &accessAPI{appsBody: body}, AccessConfig{})
				res := e.ensure(ask, false)
				if f := findingFor(t, res, model.ResourceAccessApp); f.Status != spinup.StepUnknown {
					t.Errorf("access step = %s %q, want unknown", f.Status, f.Err)
				}
				e.wantNothingWritten(res)
			})
		}
	}
}

// ─── the shared policies ───────────────────────────────────────────────────

func brokenPolicies(mutate func(owner, members map[string]any)) []map[string]any {
	p := sharedPolicies()
	mutate(p[0], p[1])
	return p
}

func email(a string) map[string]any { return map[string]any{"email": map[string]any{"email": a}} }

func TestOwner_PoliciesOfTheWrongShapeAreNotUsed(t *testing.T) {
	group := map[string]any{"group": map[string]any{"id": testGroup}}
	cases := map[string]struct {
		cfg      AccessConfig
		policies []map[string]any
	}{
		"ids swapped":  {cfg: AccessConfig{SelfPolicyID: testMembersPolicy, MembersPolicyID: testSelfPolicy}},
		"ids equal":    {cfg: AccessConfig{SelfPolicyID: testSelfPolicy, MembersPolicyID: testSelfPolicy}},
		"id not there": {cfg: AccessConfig{SelfPolicyID: "pol-gone"}},
		"members also includes everyone": {policies: brokenPolicies(func(_, m map[string]any) {
			m["include"] = []any{group, map[string]any{"everyone": map[string]any{}}}
		})},
		"members names another group": {policies: brokenPolicies(func(_, m map[string]any) {
			m["include"] = []any{map[string]any{"group": map[string]any{"id": "grp-else"}}}
		})},
		"owner has a service token": {policies: brokenPolicies(func(o, _ map[string]any) {
			o["include"] = []any{email("o@example.com"), map[string]any{"any_valid_service_token": map[string]any{}}}
		})},
		"owner has a second email": {policies: brokenPolicies(func(o, _ map[string]any) {
			o["include"] = []any{email("o@example.com"), email("p@example.com")}
		})},
		"owner is a whole domain": {policies: brokenPolicies(func(o, _ map[string]any) {
			o["include"] = []any{map[string]any{"email_domain": map[string]any{"domain": "example.com"}}}
		})},
		"owner is everyone": {policies: brokenPolicies(func(o, _ map[string]any) {
			o["include"] = []any{map[string]any{"everyone": map[string]any{}}}
		})},
		"owner has require":     {policies: brokenPolicies(func(o, _ map[string]any) { o["require"] = []any{group} })},
		"owner has exclude":     {policies: brokenPolicies(func(o, _ map[string]any) { o["exclude"] = []any{group} })},
		"owner is a bypass":     {policies: brokenPolicies(func(o, _ map[string]any) { o["decision"] = "bypass" })},
		"owner is not reusable": {policies: brokenPolicies(func(o, _ map[string]any) { o["reusable"] = false })},
	}
	for name, tc := range cases {
		for _, ask := range []spinup.AccessShape{spinup.AccessSelf, spinup.AccessGated} {
			t.Run(name+"/"+string(ask), func(t *testing.T) {
				// "id not there" breaks only the owner id, which a gated spec
				// cannot use either: every configured policy must pass.
				e := newOwnerEdge(t, &accessAPI{policies: tc.policies}, tc.cfg)
				res := e.ensure(ask, false)
				e.wantRefused(res, "PURSER_CF_ACCESS_")
				if f := findingFor(t, res, model.ResourceAccessApp); strings.Contains(f.Err, "@") {
					t.Errorf("the refusal prints an address: %s", f.Err)
				}
			})
		}
	}
}

// Two settings naming one policy is one mistake about both, and is reported as
// that rather than as whichever shape check it happens to fail.
func TestOwner_EqualPolicyIDsSayWhy(t *testing.T) {
	e := newOwnerEdge(t, &accessAPI{}, AccessConfig{SelfPolicyID: testMembersPolicy, MembersPolicyID: testMembersPolicy})
	e.wantRefused(e.ensure(spinup.AccessSelf, false), "name the same policy")
}

func TestOwner_AMissingSettingStopsOnlyWhatNeedsIt(t *testing.T) {
	cases := []struct {
		name  string
		unset func(*AccessConfig)
		names string
		self  spinup.StepStatus
		gated spinup.StepStatus
	}{
		{"owner id", func(c *AccessConfig) { c.SelfPolicyID = "" }, selfPolicyVar, spinup.StepUnavailable, spinup.StepCreate},
		{"members id", func(c *AccessConfig) { c.MembersPolicyID = "" }, membersPolicyVar, spinup.StepCreate, spinup.StepUnavailable},
		{"group id", func(c *AccessConfig) { c.GroupID = "" }, groupVar, spinup.StepCreate, spinup.StepUnavailable},
	}
	for _, tc := range cases {
		for ask, want := range map[spinup.AccessShape]spinup.StepStatus{spinup.AccessSelf: tc.self, spinup.AccessGated: tc.gated} {
			t.Run(tc.name+"/"+string(ask), func(t *testing.T) {
				e := newOwnerEdge(t, &accessAPI{}, AccessConfig{})
				tc.unset(&e.prov.cfg)
				res := e.ensure(ask, false)
				f := findingFor(t, res, model.ResourceAccessApp)
				if f.Status != want {
					t.Fatalf("access step = %s %q, want %s", f.Status, f.Err, want)
				}
				if want == spinup.StepUnavailable {
					if !strings.Contains(f.Err, tc.names) {
						t.Errorf("%q does not name %s", f.Err, tc.names)
					}
					e.wantNothingWritten(res)
				}
			})
		}
	}
}

// ─── classifying ───────────────────────────────────────────────────────────

func TestAudienceOf(t *testing.T) {
	set := policySet{self: testSelfPolicy, members: testMembersPolicy, group: testGroup}
	owner := func(mutate func(map[string]any)) rawApp {
		a := appOn("a", ownHost, testSelfPolicy)
		mutate(a)
		return a
	}
	private := func(mutate func(map[string]any)) rawApp {
		pol := privateCopy()
		mutate(pol)
		a := appOn("a", ownHost, "x")
		a["policies"] = []any{pol}
		return a
	}
	one := map[string]any{"id": testSelfPolicy, "decision": "allow"}
	group := []any{map[string]any{"group": map[string]any{"id": testGroup}}}
	cases := map[string]struct {
		app  rawApp
		set  policySet
		want Audience
	}{
		"owner":                      {owner(func(map[string]any) {}), set, AudienceOwner},
		"members":                    {appOn("a", ownHost, testMembersPolicy), set, AudienceMembers},
		"private copy":               {private(func(map[string]any) {}), set, AudienceMembers},
		"bookmark":                   {tileOn("a", ownHost), set, AudienceBookmark},
		"private require":            {private(func(p map[string]any) { p["require"] = group }), set, AudienceCustom},
		"private exclude":            {private(func(p map[string]any) { p["exclude"] = group }), set, AudienceCustom},
		"private unreadable require": {private(func(p map[string]any) { p["require"] = "x" }), set, AudienceCustom},
		"copy not marked private":    {private(func(p map[string]any) { delete(p, "reusable") }), set, AudienceCustom},
		"copy marked reusable":       {private(func(p map[string]any) { p["reusable"] = true }), set, AudienceCustom},
		"second policy": {owner(func(a map[string]any) {
			a["policies"] = []any{one, map[string]any{"id": "y", "decision": "allow"}}
		}), set, AudienceCustom},
		"bypass": {owner(func(a map[string]any) {
			a["policies"] = []any{map[string]any{"id": testSelfPolicy, "decision": "bypass"}}
		}), set, AudienceCustom},
		"no policy":     {owner(func(a map[string]any) { a["policies"] = []any{} }), set, AudienceCustom},
		"wildcard":      {owner(func(a map[string]any) { a["domain"] = "*." + testZoneName }), set, AudienceCustom},
		"second domain": {owner(func(a map[string]any) { a["self_hosted_domains"] = []any{ownHost, otherHost} }), set, AudienceCustom},
		"second destination": {owner(func(a map[string]any) {
			a["destinations"] = []any{map[string]any{"type": "public", "uri": ownHost}, map[string]any{"type": "public", "uri": otherHost}}
		}), set, AudienceCustom},
		"private destination": {owner(func(a map[string]any) {
			a["destinations"] = []any{map[string]any{"type": "private", "hostname": ownHost}}
		}), set, AudienceCustom},
		"bare domain over paths":  {rawApp(pathOnly(appOn("a", ownHost, testSelfPolicy), ownHost+"/admin", "destinations", "self_hosted_domains")), set, AudienceCustom},
		"bare domain over a port": {rawApp(pathOnly(appOn("a", ownHost, testSelfPolicy), ownHost+":8443", "destinations")), set, AudienceCustom},
		"ssh type":                {owner(func(a map[string]any) { a["type"] = "ssh" }), set, AudienceCustom},
		"missing policy list":     {owner(func(a map[string]any) { delete(a, "policies") }), set, AudienceUnreadable},
		"null policy list":        {owner(func(a map[string]any) { a["policies"] = nil }), set, AudienceUnreadable},
		"unreadable entry":        {owner(func(a map[string]any) { a["policies"] = []any{"x"} }), set, AudienceUnreadable},
		"ids unknown":             {owner(func(map[string]any) {}), policySet{group: testGroup}, AudienceUnknown},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got, why := audienceOf(tc.app, tc.set); got != tc.want {
				t.Errorf("= %q (%s), want %q", got, why, tc.want)
			}
		})
	}
}

// ─── purser access ─────────────────────────────────────────────────────────

func listWith(t *testing.T, locked string, cfg AccessConfig, apps ...map[string]any) Listing {
	t.Helper()
	if cfg.GroupID == "" {
		cfg.GroupID = testGroup
	}
	api := &accessAPI{apps: apps}
	out, err := newAccessProv(t, api, cfg).List(context.Background(), spinup.ParseLockList(locked))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(api.writes) != 0 {
		t.Errorf("`purser access` wrote: %v", api.writes)
	}
	return out
}

func TestList_AudiencesAndWhatIsBeside(t *testing.T) {
	out := listWith(t, ownHost, AccessConfig{},
		appOn("own", ownHost, testSelfPolicy),
		appOn("path", ownHost+"/admin", testMembersPolicy),
		appOn("wild", "*."+testZoneName, testMembersPolicy),
		appOn("mem", otherHost, testMembersPolicy))

	got := map[string]ListedApp{}
	for _, a := range out.Apps {
		got[a.ID] = a
	}
	if got["own"].Audience != AudienceOwner || !got["own"].Locked || got["own"].AUD != "aud-own" {
		t.Errorf("own = %+v", got["own"])
	}
	var beside []string
	for _, b := range got["own"].Beside {
		beside = append(beside, b.ID)
	}
	if !slices.Equal(beside, []string{"path", "wild"}) {
		t.Errorf("beside = %v", beside)
	}
	if got["mem"].Audience != AudienceMembers || got["mem"].Locked {
		t.Errorf("mem = %+v", got["mem"])
	}
	if len(out.Policies) != 2 {
		t.Errorf("policies = %v", out.Policies)
	}
}

func TestList_Problems(t *testing.T) {
	good := appOn("own", ownHost, testSelfPolicy)
	cases := map[string]struct {
		locked string
		apps   []map[string]any
		want   string
	}{
		"owner only":               {ownHost, []map[string]any{good}, ""},
		"a tile beside it":         {ownHost, []map[string]any{good, tileOn("t", ownHost+"/x")}, ""},
		"unset":                    {"", []map[string]any{good}, "unset or blank"},
		"blank":                    {"  ", []map[string]any{good}, "unset or blank"},
		"malformed":                {ownHost + ",", []map[string]any{good}, "malformed"},
		"no application":           {ownHost, nil, "no Access application"},
		"only a tile":              {ownHost, []map[string]any{tileOn("t", ownHost)}, "no Access application"},
		"only a path, bare domain": {ownHost, []map[string]any{pathOnly(appOn("p", ownHost, testSelfPolicy), ownHost+"/a", "destinations", "self_hosted_domains")}, "no Access application"},
		"members":                  {ownHost, []map[string]any{appOn("own", ownHost, testMembersPolicy)}, "is members"},
		"members on a path":        {ownHost, []map[string]any{good, appOn("p", ownHost+"/a", testMembersPolicy)}, "is members"},
		"members wildcard":         {ownHost, []map[string]any{good, appOn("w", "*."+testZoneName, testMembersPolicy)}, "is custom"},
		"listed by another": {ownHost, []map[string]any{good,
			listingUnderExtraNames(appOn("l", ownHost, testMembersPolicy), "destinations", ownHost)}, "is custom"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := strings.Join(listWith(t, tc.locked, AccessConfig{}, tc.apps...).Problems, "\n")
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Errorf("problems = %q, want %q", got, tc.want)
			}
		})
	}
}

// Until both shared policies are set and checked, no gate is named: a
// half-configured Purser must not look configured.
func TestList_AudiencesAreUnknownUntilBothPoliciesAreKnown(t *testing.T) {
	for name, unset := range map[string]func(*AccessConfig){
		"no owner id":   func(c *AccessConfig) { c.SelfPolicyID = "" },
		"no members id": func(c *AccessConfig) { c.MembersPolicyID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			api := &accessAPI{apps: []map[string]any{appOn("a", ownHost, testSelfPolicy), appOn("b", otherHost, testMembersPolicy)}}
			p := newAccessProv(t, api, AccessConfig{GroupID: testGroup})
			unset(&p.cfg)
			out, err := p.List(context.Background(), spinup.ParseLockList(ownHost))
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range out.Apps {
				if a.Audience != AudienceUnknown {
					t.Errorf("%s = %q, want unknown", a.ID, a.Audience)
				}
			}
			if len(out.Notes) == 0 || len(out.Problems) == 0 {
				t.Errorf("notes %v, problems %v", out.Notes, out.Problems)
			}
		})
	}
}
