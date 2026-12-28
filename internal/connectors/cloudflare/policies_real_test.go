package cloudflare

// The two shapes the estate's shared policies really have (SERV-519): an owner
// policy that admits the Cloudflare account's members, and a members policy with
// one email domain beside the group. Each refusal also checks that neither the
// domain nor an account id reaches the message.

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Einlanzerous/purser/internal/model"
	"github.com/Einlanzerous/purser/internal/spinup"
)

const testDomain = "members.example.net"

func include(kind string, body any) map[string]any { return map[string]any{kind: body} }

func accountRule(body map[string]any) map[string]any {
	return include("cloudflare_account_member", body)
}

func domainRule(d string) map[string]any {
	return include("email_domain", map[string]any{"domain": d})
}

func groupRule(id string) map[string]any { return include("group", map[string]any{"id": id}) }

// realPolicies is the shared pair with these includes; a nil one is left as the
// older shape.
func realPolicies(owner, members []any) []map[string]any {
	return brokenPolicies(func(o, m map[string]any) {
		if owner != nil {
			o["include"] = owner
		}
		if members != nil {
			m["include"] = members
		}
	})
}

func checkShared(cfg AccessConfig, owner, members []any) (policySet, error) {
	cfg.GroupID, cfg.SelfPolicyID, cfg.MembersPolicyID = testGroup, testSelfPolicy, testMembersPolicy
	var all []rawApp
	for _, p := range realPolicies(owner, members) {
		all = append(all, p)
	}
	return (&AccessProvisioner{cfg: cfg}).verifyPolicies(all)
}

func wantShared(t *testing.T, set policySet, err error, want string) {
	t.Helper()
	if want == "" {
		if err != nil || set.self != testSelfPolicy || set.members != testMembersPolicy {
			t.Fatalf("set = %+v, err = %v, want both accepted", set, err)
		}
		return
	}
	if !errors.Is(err, spinup.ErrRefused) || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want a refusal saying %q", err, want)
	}
	if set.self != "" || set.members != "" {
		t.Errorf("a refused set is usable: %+v", set)
	}
	for _, private := range []string{testDomain, "other.example.net", testAccount, "acct-else", "@"} {
		if strings.Contains(err.Error(), private) {
			t.Errorf("the refusal prints %q: %v", private, err)
		}
	}
}

func TestVerifyPolicies_Owner(t *testing.T) {
	const shape, holds = "exactly one email address, or the members of this Cloudflare account", "must hold one account id, or nothing"
	this := accountRule(map[string]any{"account_id": testAccount})
	cases := map[string]struct {
		include   []any
		noAccount bool // PURSER_CF_ACCOUNT_ID is unset
		want      string
		account   bool
	}{
		"one address":              {include: []any{email(saOwner)}},
		"this account":             {include: []any{this}, account: true},
		"no account named":         {include: []any{accountRule(map[string]any{})}, account: true},
		"another account":          {include: []any{accountRule(map[string]any{"account_id": "acct-else"})}, want: "names another account"},
		"empty account id":         {include: []any{accountRule(map[string]any{"account_id": ""})}, want: holds},
		"null account id":          {include: []any{accountRule(map[string]any{"account_id": nil})}, want: holds},
		"account id not text":      {include: []any{accountRule(map[string]any{"account_id": float64(7)})}, want: holds},
		"an extra field":           {include: []any{accountRule(map[string]any{"account_id": testAccount, "x": "y"})}, want: holds},
		"only another field":       {include: []any{accountRule(map[string]any{"x": "y"})}, want: holds},
		"body not an object":       {include: []any{include("cloudflare_account_member", nil)}, want: shape},
		"unset, rule names one":    {include: []any{this}, noAccount: true, want: "PURSER_CF_ACCOUNT_ID is not set"},
		"unset, rule names none":   {include: []any{accountRule(map[string]any{})}, noAccount: true, want: "PURSER_CF_ACCOUNT_ID is not set"},
		"unset, empty account id":  {include: []any{accountRule(map[string]any{"account_id": ""})}, noAccount: true, want: "PURSER_CF_ACCOUNT_ID is not set"},
		"the account and an email": {include: []any{this, email(saOwner)}, want: shape},
		"the account twice":        {include: []any{this, this}, want: shape},
		"two addresses":            {include: []any{email(saOwner), email("p@example.com")}, want: shape},
		"login method":             {include: []any{include("login_method", map[string]any{"id": "idp"})}, want: shape},
		"everyone":                 {include: []any{include("everyone", map[string]any{})}, want: shape},
		"any service token":        {include: []any{include("any_valid_service_token", map[string]any{})}, want: shape},
		"a service token":          {include: []any{include("service_token", map[string]any{"token_id": "t"})}, want: shape},
		"an email domain":          {include: []any{domainRule(testDomain)}, want: shape},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := AccessConfig{AccountID: testAccount}
			if tc.noAccount {
				cfg.AccountID = ""
			}
			set, err := checkShared(cfg, tc.include, nil)
			wantShared(t, set, err, tc.want)
			if set.selfIsAccount != tc.account {
				t.Errorf("selfIsAccount = %v", set.selfIsAccount)
			}
		})
	}
}

func TestVerifyPolicies_Members(t *testing.T) {
	const shape = "it must include the members group"
	theGroup, domain := groupRule(testGroup), domainRule(testDomain)
	cases := map[string]struct {
		include []any
		setting string
		want    string
		domain  bool
	}{
		"group alone":               {include: []any{theGroup}},
		"group and the domain":      {include: []any{theGroup, domain}, setting: testDomain, domain: true},
		"the domain first":          {include: []any{domain, theGroup}, setting: testDomain, domain: true},
		"case and @ in the setting": {include: []any{theGroup, domain}, setting: " @Members.Example.NET ", domain: true},
		"case and @ in the policy":  {include: []any{theGroup, domainRule("@MEMBERS.example.net")}, setting: testDomain, domain: true},
		"setting unset":             {include: []any{theGroup, domain}, want: membersDomainVar + ", which says which one to expect, is not set"},
		"setting only an @":         {include: []any{theGroup, domain}, setting: "@", want: "is not set"},
		"another domain":            {include: []any{theGroup, domainRule("other.example.net")}, setting: testDomain, want: "is not the one in " + membersDomainVar},
		"a subdomain":               {include: []any{theGroup, domainRule("a." + testDomain)}, setting: testDomain, want: "is not the one in"},
		"set, and no domain rule":   {include: []any{theGroup}, setting: testDomain, want: "includes no email domain"},
		"the domain alone":          {include: []any{domain}, setting: testDomain, want: shape},
		"two domains":               {include: []any{theGroup, domain, domainRule("other.example.net")}, setting: testDomain, want: shape},
		"the domain twice":          {include: []any{theGroup, domain, domain}, setting: testDomain, want: shape},
		"an empty domain":           {include: []any{theGroup, domainRule("")}, want: shape},
		"a domain and more":         {include: []any{theGroup, include("email_domain", map[string]any{"domain": testDomain, "x": "y"})}, setting: testDomain, want: shape},
		"the group twice":           {include: []any{theGroup, theGroup}, want: shape},
		"another group":             {include: []any{groupRule("grp-else"), domain}, setting: testDomain, want: shape},
		"two groups":                {include: []any{theGroup, groupRule("grp-else")}, want: shape},
		"everyone":                  {include: []any{theGroup, include("everyone", map[string]any{})}, want: shape},
		"login method":              {include: []any{theGroup, include("login_method", map[string]any{"id": "idp"})}, want: shape},
		"any service token":         {include: []any{theGroup, include("any_valid_service_token", map[string]any{})}, want: shape},
		"a service token":           {include: []any{theGroup, include("service_token", map[string]any{"token_id": "t"})}, want: shape},
		"account members":           {include: []any{theGroup, accountRule(map[string]any{"account_id": testAccount})}, want: shape},
		"an address":                {include: []any{theGroup, email(saOwner)}, want: shape},
		"nothing":                   {include: []any{}, want: shape},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			set, err := checkShared(AccessConfig{AccountID: testAccount, MembersDomain: tc.setting}, nil, tc.include)
			wantShared(t, set, err, tc.want)
			if set.membersDomain != tc.domain {
				t.Errorf("membersDomain = %v", set.membersDomain)
			}
		})
	}
	// The missing setting is the last thing reported, so a check without it still
	// shows that everything else fits.
	_, err := checkShared(AccessConfig{AccountID: testAccount}, nil, []any{theGroup, domain, email(saOwner)})
	if err == nil || strings.Contains(err.Error(), "is not set") {
		t.Errorf("err = %v, want the shape and not the setting", err)
	}
}

func TestVerifyPolicies_SwappedRealPoliciesAreRefused(t *testing.T) {
	_, err := checkShared(AccessConfig{AccountID: testAccount, MembersDomain: testDomain},
		[]any{groupRule(testGroup), domainRule(testDomain)}, []any{accountRule(map[string]any{})})
	wantShared(t, policySet{}, err, selfPolicyVar)
}

// Only the shared policy's check is wider: a private policy with a domain beside
// the group is still nobody's known shape.
func TestAudienceOf_APrivateGroupAndDomainIsCustom(t *testing.T) {
	pol := privateCopy()
	pol["include"] = []any{groupRule(testGroup), domainRule(testDomain)}
	app := appOn("a", ownHost, "x")
	app["policies"] = []any{pol}
	set := policySet{self: testSelfPolicy, members: testMembersPolicy, group: testGroup, membersDomain: true}
	if got, _ := audienceOf(app, set); got != AudienceCustom {
		t.Errorf("audience = %q, want custom", got)
	}
}

// ─── set-access ─────────────────────────────────────────────────────────────

func realSA(t *testing.T, owner []any, apps ...map[string]any) (*saAPI, *AccessProvisioner) {
	f := newSA(t, apps...)
	f.policies = realPolicies(owner, []any{groupRule(testGroup), domainRule(testDomain)})
	return f, f.provisioner(func(c *AccessConfig) { c.MembersDomain = testDomain })
}

func planned(t *testing.T, p *AccessProvisioner, to Audience, hosts ...string) AccessPlan {
	t.Helper()
	plan, err := p.PlanAccess(context.Background(), request(to, hosts...))
	if err != nil || plan.Refused() {
		t.Fatalf("plan = %+v, err = %v", plan.Targets, err)
	}
	return plan
}

func TestPlanAccess_RealPolicies(t *testing.T) {
	account := []any{accountRule(map[string]any{"account_id": testAccount})}
	group := []string{"ada@example.com", "bea@example.com", saOwner}

	t.Run("opening", func(t *testing.T) {
		_, p := realSA(t, account, gate("a", saHostA, testSelfPolicy))
		plan := planned(t, p, AudienceMembers, saHostA)
		tg := plan.Targets[0]
		if !plan.OwnerIsAccount || !tg.DomainMoves || !slices.Equal(tg.Gain, group) || len(tg.Lose) != 0 {
			t.Errorf("plan = %+v", plan)
		}
	})
	t.Run("closing, the private copy without the domain", func(t *testing.T) {
		old := gate("b", saHostB, "x")
		old["policies"] = []any{privateCopy()}
		_, p := realSA(t, account, gate("a", saHostA, testMembersPolicy), old)
		plan := planned(t, p, AudienceOwner, saHostA, saHostB)
		if !plan.OwnerIsAccount || !plan.Targets[0].DomainMoves || plan.Targets[1].DomainMoves {
			t.Errorf("plan = %+v", plan)
		}
		if !slices.Equal(plan.Targets[0].Lose, group) || len(plan.Targets[0].Gain) != 0 {
			t.Errorf("target = %+v", plan.Targets[0])
		}
	})
	t.Run("the owner policy is one address", func(t *testing.T) {
		_, p := realSA(t, nil, gate("a", saHostA, testSelfPolicy))
		plan := planned(t, p, AudienceMembers, saHostA)
		if plan.OwnerIsAccount || !plan.Targets[0].DomainMoves || !slices.Equal(plan.Targets[0].Gain, group[:2]) {
			t.Errorf("plan = %+v", plan)
		}
	})
	// The domain lets this owner in, so neither direction changes anything for them.
	t.Run("an owner at the members domain", func(t *testing.T) {
		for to, from := range map[Audience]string{AudienceMembers: testSelfPolicy, AudienceOwner: testMembersPolicy} {
			f, p := realSA(t, []any{email("me@" + testDomain)}, gate("a", saHostA, from))
			f.group["include"] = []any{email("ada@example.com")}
			tg := planned(t, p, to, saHostA).Targets[0]
			if slices.Contains(append(tg.Gain, tg.Lose...), "me@"+testDomain) {
				t.Errorf("to %s: gain %v, lose %v", to, tg.Gain, tg.Lose)
			}
		}
	})
	t.Run("already there", func(t *testing.T) {
		_, p := realSA(t, account, gate("a", saHostA, testMembersPolicy))
		if tg := planned(t, p, AudienceMembers, saHostA).Targets[0]; tg.DomainMoves || len(tg.Gain) != 0 {
			t.Errorf("target = %+v", tg)
		}
	})
}

func TestSetAccess_RealPoliciesWorkBothWays(t *testing.T) {
	f, p := realSA(t, []any{accountRule(map[string]any{})}, gate("a", saHostA, testSelfPolicy))
	for _, to := range []Audience{AudienceMembers, AudienceOwner} {
		if _, res := run(t, p, request(to, saHostA)); !res[0].OK() || res[0].Status != Changed {
			t.Fatalf("to %s: %+v", to, res[0])
		}
	}
	if len(f.writes) != 3 { // two swaps and one sign-out
		t.Errorf("writes = %v", f.writes)
	}
}

// Who the owner policy admits is part of what the preview said.
func TestSetAccess_AnOwnerPolicyThatChangesShapeStopsTheRun(t *testing.T) {
	f, p := realSA(t, nil, gate("a", saHostA, testMembersPolicy))
	plan := planned(t, p, AudienceOwner, saHostA)
	f.policies[0]["include"] = []any{accountRule(map[string]any{})}
	res := p.SetAccess(context.Background(), plan)
	if res[0].Status != NotAttempted || res[0].Err == nil || len(f.writes) != 0 {
		t.Errorf("result = %+v, writes = %v", res[0], f.writes)
	}
}

// The closing preview prints why the group could not be listed, and the request
// path in that error holds the account id.
func TestPlanAccess_AnUnlistedGroupPrintsNoAccountID(t *testing.T) {
	f, p := realSA(t, []any{accountRule(map[string]any{})}, gate("a", saHostA, testMembersPolicy))
	f.groupNo = true
	tg := planned(t, p, AudienceOwner, saHostA).Targets[0]
	if tg.Unlisted == "" || strings.Contains(tg.Unlisted, testAccount) {
		t.Errorf("unlisted = %q", tg.Unlisted)
	}

	c := newClient("tok", &http.Client{})
	c.baseURL = "http://127.0.0.1:1"
	if _, err := c.do(context.Background(), http.MethodGet, "/accounts/"+testAccount+"/access/apps", nil); err == nil || strings.Contains(err.Error(), testAccount) {
		t.Errorf("transport error = %v", err)
	}
}

// ─── provision-service and purser access ────────────────────────────────────

func TestOwner_AGatedAppSaysItAdmitsTheDomain(t *testing.T) {
	const note = "at the members email domain"
	members := []any{groupRule(testGroup), domainRule(testDomain)}
	for _, domain := range []bool{true, false} {
		cfg, api := AccessConfig{}, &accessAPI{}
		if domain {
			cfg.MembersDomain, api.policies = testDomain, realPolicies(nil, members)
		}
		e := newOwnerEdge(t, api, cfg)
		target := spinup.Target{Spec: specFor(spinup.AccessGated)}
		st, err := e.prov.Inspect(context.Background(), target)
		if err != nil {
			t.Fatal(err)
		}
		f := findingFor(t, e.ensure(spinup.AccessGated, false), model.ResourceAccessApp)
		for where, detail := range map[string]string{"plan": st.Detail, "result": f.Detail} {
			if strings.Contains(detail, note) != domain {
				t.Errorf("domain %v: %s = %q", domain, where, detail)
			}
			if strings.Contains(detail, testDomain) {
				t.Errorf("the %s prints the domain: %q", where, detail)
			}
		}
	}
	// A self gate says nothing about it.
	e := newOwnerEdge(t, &accessAPI{policies: realPolicies(nil, members)}, AccessConfig{MembersDomain: testDomain})
	if f := findingFor(t, e.ensure(spinup.AccessSelf, false), model.ResourceAccessApp); strings.Contains(f.Detail, note) {
		t.Errorf("detail = %q", f.Detail)
	}
}

func TestList_SaysWhatEachCheckedPolicyAdmits(t *testing.T) {
	account := []any{accountRule(map[string]any{"account_id": testAccount})}
	members := []any{groupRule(testGroup), domainRule(testDomain)}
	list := func(owner, members []any, edit func(*AccessConfig)) Listing {
		p := newAccessProv(t, &accessAPI{policies: realPolicies(owner, members)}, AccessConfig{GroupID: testGroup, MembersDomain: testDomain})
		edit(&p.cfg)
		out, err := p.List(context.Background(), spinup.ParseLockList(ownHost))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	const ownerLine, membersLine = "owner only: members of this Cloudflare account", "members: the members group and one email domain"
	if got := list(account, members, func(*AccessConfig) {}).Admits; !slices.Equal(got, []string{ownerLine, membersLine}) {
		t.Errorf("admits = %q", got)
	}
	if got := list(nil, nil, func(c *AccessConfig) { c.MembersDomain = "" }).Admits; !slices.Equal(got, []string{"owner only: one email address", "members: the members group"}) {
		t.Errorf("admits = %q", got)
	}
	// The live check gives one policy id at a time.
	one := list(account, members, func(c *AccessConfig) { c.MembersPolicyID, c.MembersDomain = "", "" })
	if !slices.Equal(one.Admits, []string{ownerLine}) || slices.ContainsFunc(one.Notes, func(n string) bool { return strings.Contains(n, "expected shape") }) {
		t.Errorf("admits = %q, notes = %q", one.Admits, one.Notes)
	}
	two := list(account, members, func(c *AccessConfig) { c.SelfPolicyID, c.MembersDomain = "", "" })
	if len(two.Admits) != 0 || !strings.Contains(strings.Join(two.Notes, "\n"), membersDomainVar) {
		t.Errorf("admits = %q, notes = %q", two.Admits, two.Notes)
	}
}
