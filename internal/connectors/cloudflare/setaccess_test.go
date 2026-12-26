package cloudflare

// `set-access` (SERV-510). Every refusal here asserts that nothing but reads
// reached the fake: a write is any request that is not a GET, the sign-out
// included.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Einlanzerous/purser/internal/spinup"
)

const (
	saHostA = "cook." + testZoneName
	saHostB = "satlink." + testZoneName
	saOwner = "owner@example.com"
)

// saAPI is a fake account that keeps what is written to it, so a read-back
// answers with what the write did.
type saAPI struct {
	t        *testing.T
	apps     []map[string]any
	policies []map[string]any
	// group is the members group's result object.
	group map[string]any

	writes []string
	bodies map[string]map[string]any // by application id

	// putFails answers a PUT for this id with an error; putLands applies it
	// first, which is a write whose answer was lost.
	putFails, putLands string
	// putIgnored answers success and changes nothing.
	putIgnored string
	// onPut alters the stored application after a write.
	onPut func(app map[string]any)
	// revokeFails answers the sign-out for this id with an error.
	revokeFails string
	// listFailsAfterWrite makes the application list unreadable once anything
	// has been written.
	listFailsAfterWrite bool
	// onList runs before the nth application list is answered, to change the
	// account between two reads.
	onList  func(n int)
	lists   int
	groupNo bool // the group read fails
}

func newSA(t *testing.T, apps ...map[string]any) *saAPI {
	return &saAPI{t: t, apps: apps, policies: sharedPolicies(), bodies: map[string]map[string]any{},
		group: map[string]any{"id": testGroup, "include": []any{email("ada@example.com"), email(saOwner), email("bea@example.com")},
			"require": []any{}, "exclude": []any{}}}
}

func (f *saAPI) app(id string) map[string]any {
	for _, a := range f.apps {
		if a["id"] == id {
			return a
		}
	}
	return nil
}

func (f *saAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ok := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": v}) }
	fail := func() {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []any{map[string]any{"code": 1, "message": "boom"}}})
	}
	if r.Method != http.MethodGet {
		f.writes = append(f.writes, r.Method+" "+lastSegments(r.URL.Path))
	}
	p := r.URL.Path
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(p, "/access/policies"):
		ok(f.policies)
	case r.Method == http.MethodGet && strings.HasSuffix(p, "/access/groups/"+testGroup):
		if f.groupNo {
			fail()
			return
		}
		ok(f.group)
	case r.Method == http.MethodGet && strings.HasSuffix(p, "/access/apps"):
		f.lists++
		if f.onList != nil {
			f.onList(f.lists)
		}
		if f.listFailsAfterWrite && len(f.writes) > 0 {
			fail()
			return
		}
		ok(f.apps)
	case r.Method == http.MethodPut:
		id := lastPathSegment(p)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Errorf("PUT body: %v", err)
		}
		f.bodies[id] = body
		if f.putFails == id {
			fail()
			return
		}
		app := f.app(id)
		if f.putIgnored != id {
			stored := map[string]any{}
			for _, k := range serverOwned {
				if v, present := app[k]; present {
					stored[k] = v
				}
			}
			for k, v := range body {
				stored[k] = v
			}
			// Cloudflare answers a reference with the policy it names.
			stored["policies"] = f.expand(body["policies"])
			stored["updated_at"] = "2026-02-02T00:00:00Z"
			if f.onPut != nil {
				f.onPut(stored)
			}
			for i := range f.apps {
				if f.apps[i]["id"] == id {
					f.apps[i] = stored
				}
			}
			app = stored
		}
		if f.putLands == id {
			fail()
			return
		}
		ok(app)
	case r.Method == http.MethodPost && strings.HasSuffix(p, "/revoke_tokens"):
		parts := strings.Split(p, "/")
		if parts[len(parts)-2] == f.revokeFails {
			fail()
			return
		}
		ok(map[string]any{})
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, p)
		fail()
	}
}

func (f *saAPI) expand(v any) []any {
	var out []any
	list, _ := v.([]any)
	for _, raw := range list {
		ref, _ := raw.(map[string]any)
		for _, pol := range f.policies {
			if pol["id"] == ref["id"] {
				c := map[string]any{"precedence": ref["precedence"]}
				for k, v := range pol {
					c[k] = v
				}
				out = append(out, c)
			}
		}
	}
	return out
}

func lastSegments(p string) string {
	parts := strings.Split(p, "/")
	if parts[len(parts)-1] == "revoke_tokens" {
		return parts[len(parts)-2] + "/revoke_tokens"
	}
	return parts[len(parts)-1]
}

func (f *saAPI) provisioner(edit ...func(*AccessConfig)) *AccessProvisioner {
	srv := httptest.NewServer(f)
	f.t.Cleanup(srv.Close)
	cfg := AccessConfig{APIToken: "tok", AccountID: testAccount, GroupID: testGroup,
		SelfPolicyID: testSelfPolicy, MembersPolicyID: testMembersPolicy}
	for _, e := range edit {
		e(&cfg)
	}
	return newAccessWithBase(f.t, srv.URL, cfg)
}

// gate is an application with the settings a real one carries, several of which
// Purser knows nothing about.
func gate(id, host, policy string) map[string]any {
	a := appOn(id, host, policy)
	a["updated_at"] = "2026-01-01T00:00:00Z"
	a["created_at"] = "2025-01-01T00:00:00Z"
	a["uid"] = "uid-" + id
	a["session_duration"] = "24h"
	a["logo_url"] = "https://x.example.com/a.png"
	a["oauth_configuration"] = map[string]any{"enabled": true,
		"dynamic_client_registration": map[string]any{"enabled": true, "allowed_uris": []any{"https://c.example.com/cb"}}}
	a["a_setting_nobody_modelled"] = []any{float64(1), "two", map[string]any{"three": false}, nil}
	a["empty_string"] = ""
	a["null_field"] = nil
	return a
}

func locks(hosts string) spinup.LockList { return spinup.ParseLockList(hosts) }

const saLocked = "locked." + testZoneName

func request(to Audience, hosts ...string) AccessRequest {
	return AccessRequest{To: to, Hosts: hosts, Locks: locks(saLocked)}
}

// run plans and, when nothing is refused, applies.
func run(t *testing.T, p *AccessProvisioner, req AccessRequest) (AccessPlan, []AccessResult) {
	t.Helper()
	plan, err := p.PlanAccess(context.Background(), req)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	return plan, p.SetAccess(context.Background(), plan)
}

func statuses(rs []AccessResult) []ChangeStatus {
	var out []ChangeStatus
	for _, r := range rs {
		out = append(out, r.Status)
	}
	return out
}

// ─── refusals ──────────────────────────────────────────────────────────────

func TestSetAccess_RefusalsSendNoWrite(t *testing.T) {
	two := func(edit func(a map[string]any)) func() []map[string]any {
		return func() []map[string]any {
			a := gate("b", saHostB, testSelfPolicy)
			edit(a)
			return []map[string]any{a}
		}
	}
	just := func(apps ...map[string]any) func() []map[string]any {
		return func() []map[string]any { return apps }
	}
	policy := func(p ...any) func(map[string]any) {
		return func(a map[string]any) { a["policies"] = append([]any{}, p...) }
	}
	owner := map[string]any{"id": testSelfPolicy, "decision": "allow", "reusable": true}

	cases := map[string]struct {
		apps func() []map[string]any
		want string
		// openOnly is a refusal that closing does not share.
		openOnly bool
	}{
		"extra policy":     {two(policy(owner, map[string]any{"id": "x", "decision": "allow"})), "2 policies", false},
		"no policy":        {two(policy([]any{}...)), "no policy", false},
		"null policy list": {two(func(a map[string]any) { a["policies"] = nil }), "unreadable", false},
		"foreign policy":   {two(policy(map[string]any{"id": "x", "decision": "allow", "reusable": true})), "neither of the two", false},
		"bypass":           {two(policy(map[string]any{"id": testSelfPolicy, "decision": "bypass"})), "Bypass", false},
		"deny":             {two(policy(map[string]any{"id": testSelfPolicy, "decision": "deny"})), "not allow", false},
		"no policy list":   {two(func(a map[string]any) { delete(a, "policies") }), "unreadable", false},
		"multi-hostname":   {two(func(a map[string]any) { a["self_hosted_domains"] = []any{saHostB, otherHost} }), "several hostnames", false},
		"wildcard listed":  {two(func(a map[string]any) { a["self_hosted_domains"] = []any{saHostB, "*." + testZoneName} }), "wildcard", false},
		"wildcard only":    {just(gate("w", "*."+testZoneName, testSelfPolicy)), "another hostname", false},
		"path only":        {just(gate("p", saHostB+"/admin", testSelfPolicy)), "no Access application", false},
		"path under lists": {just(pathOnly(gate("p", saHostB, testSelfPolicy), saHostB+"/admin", "destinations", "self_hosted_domains")), "no Access application", false},
		"no application":   {just(), "no Access application", false},
		"two applications": {just(gate("b", saHostB, testSelfPolicy), gate("c", saHostB, testSelfPolicy)), "will not guess", false},
		"listed by other":  {just(listingUnderExtraNames(gate("l", saHostB, testSelfPolicy), "destinations", saHostB)), "another hostname", false},
		"bookmark":         {just(tileOn("t", saHostB)), "bookmark", false},
		"other type":       {two(func(a map[string]any) { a["type"] = "saas" }), "its type", false},
		"no audience tag":  {two(func(a map[string]any) { delete(a, "aud") }), "no audience tag", true},
	}
	for name, tc := range cases {
		for _, to := range []Audience{AudienceMembers, AudienceOwner} {
			// A missing audience tag only matters to a write; these apps are
			// owner only, so closing them writes nothing to them.
			if tc.openOnly && to == AudienceOwner {
				continue
			}
			t.Run(name+"/"+string(to), func(t *testing.T) {
				// A good application first, which must be left alone too.
				good := gate("a", saHostA, testSelfPolicy)
				if to == AudienceOwner {
					good = gate("a", saHostA, testMembersPolicy)
				}
				f := newSA(t, append([]map[string]any{good}, tc.apps()...)...)
				plan, res := run(t, f.provisioner(), request(to, saHostA, saHostB))
				if !plan.Refused() || plan.Targets[1].Refused == nil || !strings.Contains(plan.Targets[1].Refused.Error(), tc.want) {
					t.Errorf("refusal = %v, want %q", plan.Targets[1].Refused, tc.want)
				}
				if got := statuses(res); !slices.Equal(got, []ChangeStatus{NotAttempted, NotAttempted}) {
					t.Errorf("statuses = %v", got)
				}
				// A refused plan is not even read again.
				if f.lists != 1 || res[0].Err != nil {
					t.Errorf("lists = %d, err = %v", f.lists, res[0].Err)
				}
				if len(f.writes) != 0 {
					t.Errorf("wrote %v", f.writes)
				}
			})
		}
	}
}

func TestSetAccess_WholePlanRefusalsSendNoWrite(t *testing.T) {
	cases := map[string]struct {
		to    Audience
		locks string
		cfg   func(*AccessConfig)
		edit  func(*saAPI)
		want  string
	}{
		"lock list unset":     {AudienceMembers, "", nil, nil, "unset or blank"},
		"lock list blank":     {AudienceMembers, "  ", nil, nil, "unset or blank"},
		"lock list malformed": {AudienceMembers, saLocked + ",", nil, nil, "malformed"},
		"group unreadable":    {AudienceMembers, saLocked, nil, func(f *saAPI) { f.groupNo = true }, "could not be read"},
		"group has a domain": {AudienceMembers, saLocked, nil, func(f *saAPI) {
			f.group["include"] = []any{email("a@example.com"), map[string]any{"email_domain": map[string]any{"domain": "example.com"}}}
		}, "not an email address"},
		"group has everyone":  {AudienceMembers, saLocked, nil, func(f *saAPI) { f.group["include"] = []any{map[string]any{"everyone": map[string]any{}}} }, "not an email address"},
		"group nests a group": {AudienceMembers, saLocked, nil, func(f *saAPI) { f.group["include"] = []any{map[string]any{"group": map[string]any{"id": "g2"}}} }, "not an email address"},
		"group rule with extras": {AudienceMembers, saLocked, nil, func(f *saAPI) {
			f.group["include"] = []any{map[string]any{"email": map[string]any{"email": "a@example.com", "x": "y"}}}
		}, "not an email address"},
		"group empty":           {AudienceMembers, saLocked, nil, func(f *saAPI) { f.group["include"] = []any{} }, "no include list"},
		"group no include":      {AudienceMembers, saLocked, nil, func(f *saAPI) { delete(f.group, "include") }, "no include list"},
		"group require":         {AudienceMembers, saLocked, nil, func(f *saAPI) { f.group["require"] = []any{email("a@example.com")} }, "require or exclude"},
		"group exclude":         {AudienceMembers, saLocked, nil, func(f *saAPI) { f.group["exclude"] = []any{email("a@example.com")} }, "require or exclude"},
		"no members id":         {AudienceMembers, saLocked, func(c *AccessConfig) { c.MembersPolicyID = "" }, nil, membersPolicyVar},
		"no group id":           {AudienceMembers, saLocked, func(c *AccessConfig) { c.GroupID = "" }, nil, groupVar},
		"no owner id to close":  {AudienceOwner, saLocked, func(c *AccessConfig) { c.SelfPolicyID = "" }, nil, selfPolicyVar},
		"no token":              {AudienceOwner, saLocked, func(c *AccessConfig) { c.APIToken = "" }, nil, "PURSER_CF_API_TOKEN"},
		"swapped ids, open":     {AudienceMembers, saLocked, func(c *AccessConfig) { c.SelfPolicyID, c.MembersPolicyID = testMembersPolicy, testSelfPolicy }, nil, "not the expected shape"},
		"swapped ids, close":    {AudienceOwner, saLocked, func(c *AccessConfig) { c.SelfPolicyID, c.MembersPolicyID = testMembersPolicy, testSelfPolicy }, nil, "not the expected shape"},
		"equal ids":             {AudienceOwner, saLocked, func(c *AccessConfig) { c.MembersPolicyID = testSelfPolicy }, nil, "same policy"},
		"no direction":          {"", saLocked, nil, nil, "can be set to"},
		"custom as a direction": {AudienceCustom, saLocked, nil, nil, "can be set to"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newSA(t, gate("a", saHostA, testSelfPolicy))
			if tc.edit != nil {
				tc.edit(f)
			}
			var p *AccessProvisioner
			if tc.cfg != nil {
				p = f.provisioner(tc.cfg)
				if name == "no token" {
					p.cfg.APIToken = ""
				}
			} else {
				p = f.provisioner()
			}
			req := AccessRequest{To: tc.to, Hosts: []string{saHostA}, Locks: locks(tc.locks)}
			_, err := p.PlanAccess(context.Background(), req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), "a@example.com") {
				t.Errorf("error prints an address: %v", err)
			}
			if len(f.writes) != 0 {
				t.Errorf("wrote %v", f.writes)
			}
		})
	}
}

// A locked hostname is not opened, however the name is typed, and even when it
// is open already. Nothing else in the run changes either.
func TestSetAccess_ALockedHostIsNeverOpened(t *testing.T) {
	for name, tc := range map[string]struct{ typed, policy string }{
		"owner only":      {saLocked, testSelfPolicy},
		"already members": {saLocked, testMembersPolicy},
		"case and dot":    {" " + strings.ToUpper(saLocked) + ". ", testSelfPolicy},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSA(t, gate("a", saHostA, testSelfPolicy), gate("l", saLocked, tc.policy))
			plan, _ := run(t, f.provisioner(), request(AudienceMembers, saHostA, tc.typed))
			if !errors.Is(plan.Targets[1].Refused, spinup.ErrRefused) || !strings.Contains(plan.Targets[1].Refused.Error(), "PURSER_OWNER_ONLY_HOSTS") {
				t.Errorf("refusal = %v", plan.Targets[1].Refused)
			}
			if len(f.writes) != 0 {
				t.Errorf("wrote %v", f.writes)
			}
		})
	}
}

// The lock stops opening only, and losing the list stops nothing being closed.
func TestSetAccess_ClosingWorksOnALockedHostAndWithoutAList(t *testing.T) {
	for name, list := range map[string]string{"locked": saLocked, "unset": "", "malformed": "nope,"} {
		t.Run(name, func(t *testing.T) {
			f := newSA(t, gate("l", saLocked, testMembersPolicy))
			_, res := run(t, f.provisioner(), AccessRequest{To: AudienceOwner, Hosts: []string{saLocked}, Locks: locks(list)})
			if res[0].Status != Changed || !res[0].SignedOut {
				t.Errorf("result = %+v", res[0])
			}
			if !slices.Equal(f.writes, []string{"PUT l", "POST l/revoke_tokens"}) {
				t.Errorf("writes = %v", f.writes)
			}
		})
	}
}

// A locked application that reads as custom stays a dashboard job.
func TestSetAccess_ALockedCustomAppIsNotClosed(t *testing.T) {
	a := gate("l", saLocked, testMembersPolicy)
	a["policies"] = append(a["policies"].([]any), map[string]any{"id": "x", "decision": "allow"})
	f := newSA(t, a)
	plan, _ := run(t, f.provisioner(), request(AudienceOwner, saLocked))
	if err := plan.Targets[0].Refused; err == nil || !strings.Contains(err.Error(), "dashboard, locked or not") {
		t.Errorf("refusal = %v", err)
	}
	if len(f.writes) != 0 {
		t.Errorf("wrote %v", f.writes)
	}
}

// ─── the preview ───────────────────────────────────────────────────────────

func TestPlanAccess_ListsWhoGainsAndLosesAndWritesNothing(t *testing.T) {
	cases := map[string]struct {
		policy     string
		to         Audience
		ownerIn    bool
		gain, lose []string
	}{
		"open":                       {testSelfPolicy, AudienceMembers, true, []string{"ada@example.com", "bea@example.com"}, nil},
		"open, owner not in group":   {testSelfPolicy, AudienceMembers, false, []string{"ada@example.com", "bea@example.com"}, []string{saOwner}},
		"close":                      {testMembersPolicy, AudienceOwner, true, nil, []string{"ada@example.com", "bea@example.com"}},
		"close, owner not in group":  {testMembersPolicy, AudienceOwner, false, []string{saOwner}, []string{"ada@example.com", "bea@example.com"}},
		"open what is already open":  {testMembersPolicy, AudienceMembers, true, nil, nil},
		"close what is already shut": {testSelfPolicy, AudienceOwner, true, nil, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newSA(t, gate("a", saHostA, tc.policy), gate("path", saHostA+"/hook", testMembersPolicy))
			if !tc.ownerIn {
				f.group["include"] = []any{email("ada@example.com"), email("Bea@Example.com")}
			}
			plan, err := f.provisioner().PlanAccess(context.Background(), request(tc.to, saHostA, saHostA))
			if err != nil {
				t.Fatal(err)
			}
			if len(plan.Targets) != 1 {
				t.Fatalf("targets = %v", plan.Targets)
			}
			got := plan.Targets[0]
			if !slices.Equal(got.Gain, tc.gain) || !slices.Equal(got.Lose, tc.lose) {
				t.Errorf("gain %v lose %v, want %v %v", got.Gain, got.Lose, tc.gain, tc.lose)
			}
			if len(got.Beside) != 1 || got.Beside[0].ID != "path" {
				t.Errorf("beside = %v", got.Beside)
			}
			if len(f.writes) != 0 {
				t.Errorf("wrote %v", f.writes)
			}
		})
	}
}

func TestSetAccess_ClosingGoesAheadWhenPeopleCannotBeListed(t *testing.T) {
	f := newSA(t, gate("a", saHostA, testMembersPolicy))
	f.groupNo = true
	plan, res := run(t, f.provisioner(), request(AudienceOwner, saHostA))
	if plan.Targets[0].Unlisted == "" || res[0].Status != Changed || !res[0].SignedOut {
		t.Errorf("plan %+v result %+v", plan.Targets[0], res[0])
	}
}

// ─── the write ─────────────────────────────────────────────────────────────

// Everything but the policy list goes back as it was read, known or not, and the
// only things left out are the ones Cloudflare assigns.
func TestSetAccess_TheWriteChangesOnlyThePolicyList(t *testing.T) {
	for name, tc := range map[string]struct {
		from   func() map[string]any
		to     Audience
		policy string
	}{
		"open":  {func() map[string]any { return gate("a", saHostA, testSelfPolicy) }, AudienceMembers, testMembersPolicy},
		"close": {func() map[string]any { return gate("a", saHostA, testMembersPolicy) }, AudienceOwner, testSelfPolicy},
		"close a private copy": {func() map[string]any {
			a := gate("a", saHostA, "x")
			a["policies"] = []any{privateCopy()}
			return a
		}, AudienceOwner, testSelfPolicy},
	} {
		t.Run(name, func(t *testing.T) {
			read := tc.from()
			f := newSA(t, tc.from())
			_, res := run(t, f.provisioner(), request(tc.to, saHostA))
			if res[0].Status != Changed || res[0].Warning != "" || res[0].Err != nil {
				t.Fatalf("result = %+v", res[0])
			}
			body := f.bodies["a"]
			for k, v := range read {
				sent, present := body[k]
				switch {
				case slices.Contains(serverOwned, k):
					if present {
						t.Errorf("sent the server-owned %q", k)
					}
				case k == "policies":
				case !present:
					t.Errorf("dropped %q", k)
				case !reflect.DeepEqual(sent, v):
					t.Errorf("%q = %#v, read %#v", k, sent, v)
				}
			}
			for k := range body {
				if _, present := read[k]; !present {
					t.Errorf("added %q", k)
				}
			}
			got, _ := json.Marshal(body["policies"])
			if string(got) != `[{"id":"`+tc.policy+`","precedence":1}]` {
				t.Errorf("policies = %s", got)
			}
		})
	}
}

func TestSetAccess_APrivateMembersCopyCountsAsMembers(t *testing.T) {
	a := gate("a", saHostA, "x")
	a["policies"] = []any{privateCopy()}
	f := newSA(t, a)
	_, res := run(t, f.provisioner(), request(AudienceMembers, saHostA))
	if res[0].Status != Unchanged || len(f.writes) != 0 {
		t.Errorf("result %+v, writes %v", res[0], f.writes)
	}
}

// Closing signs out even when there is nothing to write, so running it again
// retries a sign-out that failed. Opening never signs anyone out.
func TestSetAccess_SignOut(t *testing.T) {
	f := newSA(t, gate("a", saHostA, testSelfPolicy))
	_, res := run(t, f.provisioner(), request(AudienceOwner, saHostA))
	if res[0].Status != Unchanged || !res[0].SignedOut || !res[0].OK() {
		t.Errorf("result = %+v", res[0])
	}
	if !slices.Equal(f.writes, []string{"POST a/revoke_tokens"}) {
		t.Errorf("writes = %v", f.writes)
	}

	f = newSA(t, gate("a", saHostA, testSelfPolicy))
	run(t, f.provisioner(), request(AudienceMembers, saHostA))
	if !slices.Equal(f.writes, []string{"PUT a"}) {
		t.Errorf("opening wrote %v", f.writes)
	}
}

// A failed sign-out is reported, and does not leave the next application open.
func TestSetAccess_AFailedSignOutIsNotSuccess(t *testing.T) {
	f := newSA(t, gate("a", saHostA, testMembersPolicy), gate("b", saHostB, testMembersPolicy))
	f.revokeFails = "a"
	_, res := run(t, f.provisioner(), request(AudienceOwner, saHostA, saHostB))
	if res[0].Status != Changed || res[0].SignOutErr == nil || res[0].SignedOut || res[0].OK() {
		t.Errorf("first = %+v", res[0])
	}
	if res[1].Status != Changed || !res[1].OK() {
		t.Errorf("second = %+v", res[1])
	}
}

func TestSetAccess_AWriteThatFailsOrIsUnclearIsNeverSuccess(t *testing.T) {
	cases := map[string]struct {
		edit func(*saAPI)
		want ChangeStatus
		says string
	}{
		"refused write":     {func(f *saAPI) { f.putFails = "b" }, NotChanged, "still reads as owner only"},
		"answer lost":       {func(f *saAPI) { f.putLands = "b" }, Unverified, "now reads as members"},
		"accepted, ignored": {func(f *saAPI) { f.putIgnored = "b" }, Unverified, "reads back as owner only"},
		"AUD changed": {func(f *saAPI) {
			f.onPut = func(a map[string]any) {
				if a["id"] == "b" {
					a["aud"] = "other"
				}
			}
		}, Unverified, "AUD"},
		"extra policy after": {func(f *saAPI) {
			f.onPut = func(a map[string]any) {
				if a["id"] == "b" {
					a["policies"] = append(a["policies"].([]any), map[string]any{"id": "x", "decision": "bypass"})
				}
			}
		}, Unverified, "custom"},
		"no longer the host's": {func(f *saAPI) {
			f.onPut = func(a map[string]any) {
				if a["id"] == "b" {
					a["domain"], a["self_hosted_domains"] = otherHost, []any{otherHost}
					a["destinations"] = []any{map[string]any{"type": "public", "uri": otherHost}}
				}
			}
		}, Unverified, "no longer reads"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newSA(t, gate("a", saHostA, testSelfPolicy), gate("b", saHostB, testSelfPolicy), gate("c", otherHost, testSelfPolicy))
			if name == "no longer the host's" {
				f.apps = f.apps[:2]
			}
			tc.edit(f)
			hosts := []string{saHostA, saHostB}
			if name != "no longer the host's" {
				hosts = append(hosts, otherHost)
			}
			_, res := run(t, f.provisioner(), request(AudienceMembers, hosts...))
			if res[0].Status != Changed {
				t.Errorf("first = %+v", res[0])
			}
			if res[1].Status != tc.want || res[1].Err == nil || !strings.Contains(res[1].Err.Error(), tc.says) || res[1].OK() {
				t.Errorf("second = %s %v, want %s %q", res[1].Status, res[1].Err, tc.want, tc.says)
			}
			if len(res) == 3 && res[2].Status != NotAttempted {
				t.Errorf("third = %s, want not attempted", res[2].Status)
			}
			if slices.Contains(f.writes, "PUT c") {
				t.Errorf("went on after a failure: %v", f.writes)
			}
		})
	}
}

func TestSetAccess_AnUnreadableReadBackIsUnverified(t *testing.T) {
	f := newSA(t, gate("a", saHostA, testMembersPolicy), gate("b", saHostB, testMembersPolicy))
	f.listFailsAfterWrite = true
	_, res := run(t, f.provisioner(), request(AudienceOwner, saHostA, saHostB))
	if res[0].Status != Unverified || res[0].Err == nil {
		t.Errorf("first = %+v", res[0])
	}
	// Closing still signs out of the one it wrote to, and of no other.
	if res[1].Status != NotAttempted || !slices.Equal(f.writes, []string{"PUT a", "POST a/revoke_tokens"}) {
		t.Errorf("second = %s, writes %v", res[1].Status, f.writes)
	}
}

func TestSetAccess_SaysWhatElseReadsDifferently(t *testing.T) {
	f := newSA(t, gate("a", saHostA, testSelfPolicy))
	f.onPut = func(a map[string]any) { delete(a, "oauth_configuration") }
	_, res := run(t, f.provisioner(), request(AudienceMembers, saHostA))
	if !strings.Contains(res[0].Warning, "oauth_configuration") {
		t.Errorf("warning = %q", res[0].Warning)
	}
}

// ─── changes between the check and the write ───────────────────────────────

// SetAccess reads the account again before writing. Lists 1 is the plan's, 2 the
// check before the first write.
func TestSetAccess_AChangeSinceTheCheckStopsTheRun(t *testing.T) {
	cases := map[string]struct {
		change func(*saAPI)
		says   string
	}{
		"a setting":        {func(f *saAPI) { f.app("b")["session_duration"] = "1h" }, "changed since the check"},
		"the change stamp": {func(f *saAPI) { f.app("b")["updated_at"] = "2026-03-03T00:00:00Z" }, "changed since the check"},
		"a policy added": {func(f *saAPI) {
			f.app("b")["policies"] = append(f.app("b")["policies"].([]any), map[string]any{"id": "x", "decision": "bypass"})
		}, "refused since the check"},
		"opened by someone":    {func(f *saAPI) { f.app("b")["policies"] = gate("b", saHostB, testMembersPolicy)["policies"] }, "changed since the check"},
		"deleted":              {func(f *saAPI) { f.apps = f.apps[:1] }, "refused since the check"},
		"a second application": {func(f *saAPI) { f.apps = append(f.apps, gate("z", saHostB, testSelfPolicy)) }, "refused since the check"},
		"someone joined":       {func(f *saAPI) { f.group["include"] = append(f.group["include"].([]any), email("eve@example.com")) }, "group changed"},
		"group unreadable":     {func(f *saAPI) { f.groupNo = true }, "check before writing failed"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newSA(t, gate("a", saHostA, testSelfPolicy), gate("b", saHostB, testSelfPolicy))
			f.onList = func(n int) {
				if n == 2 {
					tc.change(f)
				}
			}
			_, res := run(t, f.provisioner(), request(AudienceMembers, saHostA, saHostB))
			if res[0].Err == nil || !strings.Contains(res[0].Err.Error(), tc.says) {
				t.Errorf("err = %v, want %q", res[0].Err, tc.says)
			}
			if got := statuses(res); !slices.Equal(got, []ChangeStatus{NotAttempted, NotAttempted}) {
				t.Errorf("statuses = %v", got)
			}
			if len(f.writes) != 0 {
				t.Errorf("wrote %v", f.writes)
			}
		})
	}
}

// The check is repeated before every write, not only the first.
func TestSetAccess_AChangeAfterTheFirstWriteStopsTheRest(t *testing.T) {
	f := newSA(t, gate("a", saHostA, testSelfPolicy), gate("b", saHostB, testSelfPolicy))
	f.onPut = func(map[string]any) { f.app("b")["session_duration"] = "1h" }
	_, res := run(t, f.provisioner(), request(AudienceMembers, saHostA, saHostB))
	if got := statuses(res); !slices.Equal(got, []ChangeStatus{Changed, NotAttempted}) {
		t.Errorf("statuses = %v (%v)", got, res[1].Err)
	}
	if !slices.Equal(f.writes, []string{"PUT a"}) {
		t.Errorf("writes = %v", f.writes)
	}
}

// Attaching a shared policy moves its count of applications, which Cloudflare
// may report inside every application carrying it. That is not a change to one.
func TestSetAccess_ASharedPolicysUseCountIsNotAChange(t *testing.T) {
	f := newSA(t, gate("a", saHostA, testSelfPolicy), gate("b", saHostB, testMembersPolicy), gate("c", otherHost, testSelfPolicy))
	f.onPut = func(map[string]any) {
		f.app("b")["policies"].([]any)[0].(map[string]any)["app_count"] = float64(9)
	}
	_, res := run(t, f.provisioner(), request(AudienceMembers, saHostA, saHostB, otherHost))
	if got := statuses(res); !slices.Equal(got, []ChangeStatus{Changed, Unchanged, Changed}) {
		t.Errorf("statuses = %v (%v)", got, res[1].Err)
	}
}

// A name is normalised before anything is matched against it, and a name that is
// not one hostname is refused outright.
func TestPlanAccess_Hostnames(t *testing.T) {
	f := newSA(t, gate("a", saHostA, testSelfPolicy))
	p := f.provisioner()
	plan, err := p.PlanAccess(context.Background(), request(AudienceMembers, " "+strings.ToUpper(saHostA)+". ", saHostA))
	if err != nil || plan.Refused() || len(plan.Targets) != 1 || plan.Targets[0].Hostname != saHostA {
		t.Errorf("plan = %+v, %v", plan.Targets, err)
	}
	for _, bad := range [][]string{nil, {""}, {"*." + testZoneName}, {saHostA + "/admin"}, {saHostA + "," + saHostB}} {
		if _, err := p.PlanAccess(context.Background(), request(AudienceMembers, bad...)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if len(f.writes) != 0 {
		t.Errorf("wrote %v", f.writes)
	}
}

// Without both policy ids an application whose policy Purser does not know reads
// `unknown`, and that is never something to write over.
func TestSetAccess_AnAudienceThatCannotBeToldIsRefused(t *testing.T) {
	foreign := gate("b", saHostB, testSelfPolicy)
	foreign["policies"] = []any{map[string]any{"id": "x", "decision": "allow", "reusable": true}}
	for name, app := range map[string]map[string]any{"owner policy": gate("b", saHostB, testSelfPolicy), "foreign policy": foreign} {
		t.Run(name, func(t *testing.T) {
			f := newSA(t, app)
			p := f.provisioner()
			p.cfg.SelfPolicyID = ""
			plan, _ := run(t, p, request(AudienceMembers, saHostB))
			if err := plan.Targets[0].Refused; !errors.Is(err, spinup.ErrUnavailable) || !strings.Contains(err.Error(), selfPolicyVar) {
				t.Errorf("refusal = %v", err)
			}
			if len(f.writes) != 0 {
				t.Errorf("wrote %v", f.writes)
			}
		})
	}
}
