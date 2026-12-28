package main

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Einlanzerous/purser/internal/connectors/cloudflare"
)

type fakeChanger struct {
	plan    cloudflare.AccessPlan
	err     error
	results []cloudflare.AccessResult
	applied int
}

func (f *fakeChanger) PlanAccess(context.Context, cloudflare.AccessRequest) (cloudflare.AccessPlan, error) {
	return f.plan, f.err
}

func (f *fakeChanger) SetAccess(context.Context, cloudflare.AccessPlan) []cloudflare.AccessResult {
	f.applied++
	return f.results
}

func openPlan() cloudflare.AccessPlan {
	return cloudflare.AccessPlan{To: cloudflare.AudienceMembers, Targets: []cloudflare.AccessTarget{
		{Hostname: "cook.example.com", Now: cloudflare.AudienceOwner, Gain: []string{"ada@example.com", "new@example.com"}},
		{Hostname: "satlink.example.com", Now: cloudflare.AudienceMembers},
	}}
}

func someNames(context.Context) (map[string]string, error) {
	return map[string]string{"ada@example.com": "Ada"}, nil
}

func runSet(f *fakeChanger, apply bool, lookup namer) (int, string, string) {
	var out, errOut bytes.Buffer
	code := setAccess(context.Background(), f, cloudflare.AccessRequest{}, apply, lookup, &out, &errOut)
	return code, out.String(), errOut.String()
}

func wantAll(t *testing.T, in string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(in, w) {
			t.Errorf("output lacks %q:\n%s", w, in)
		}
	}
}

func TestSetAccessCLI_PreviewNamesPeopleAndAppliesNothing(t *testing.T) {
	f := &fakeChanger{plan: openPlan()}
	code, out, _ := runSet(f, false, someNames)
	if code != 0 || f.applied != 0 {
		t.Errorf("exit %d, applied %d", code, f.applied)
	}
	wantAll(t, out, "HOSTNAME", "2 people gain access: Ada, new@example.com", "satlink.example.com   members", "none",
		"Anyone invited later", "own list", "Nothing changed; add --apply.")
}

func TestSetAccessCLI_RecordsThatCannotBeReadListAddresses(t *testing.T) {
	_, out, errOut := runSet(&fakeChanger{plan: openPlan()}, false,
		func(context.Context) (map[string]string, error) { return nil, errors.New("no database") })
	wantAll(t, out, "ada@example.com")
	wantAll(t, errOut, "no database")
}

func TestSetAccessCLI_ARefusalIsNeverApplied(t *testing.T) {
	plan := openPlan()
	plan.Targets[1].Refused = errors.New("it is locked")
	f := &fakeChanger{plan: plan}
	code, out, errOut := runSet(f, true, someNames)
	if code != 1 || f.applied != 0 {
		t.Errorf("exit %d, applied %d", code, f.applied)
	}
	wantAll(t, out, "refused")
	wantAll(t, errOut, "it is locked", "Nothing changed")

	f = &fakeChanger{err: errors.New("the list is unset")}
	if code, _, errOut := runSet(f, true, someNames); code != 1 || f.applied != 0 || !strings.Contains(errOut, "the list is unset") {
		t.Errorf("exit %d, applied %d, %q", code, f.applied, errOut)
	}
}

func TestSetAccessCLI_Results(t *testing.T) {
	a := cloudflare.AccessTarget{Hostname: "a.example.com", SessionDuration: "24h"}
	b := cloudflare.AccessTarget{Hostname: "b.example.com"}
	closing := cloudflare.AccessPlan{To: cloudflare.AudienceOwner, Targets: []cloudflare.AccessTarget{a, b}}
	cases := map[string]struct {
		results  []cloudflare.AccessResult
		code     int
		out, err []string
	}{
		"both closed": {[]cloudflare.AccessResult{
			{Target: a, Status: cloudflare.Changed, SignedOut: true},
			{Target: b, Status: cloudflare.Unchanged, SignedOut: true},
		}, 0, []string{"a.example.com: changed", "b.example.com: already owner only", "everyone signed out"}, nil},
		"sign-out failed": {[]cloudflare.AccessResult{
			{Target: a, Status: cloudflare.Changed, SignOutErr: errors.New("forbidden")},
			{Target: b, Status: cloudflare.Changed, SignedOut: true},
		}, 1, nil, []string{"SIGN-OUT FAILED", "the app is closed", "session length (24h)", "forbidden"}},
		"part-way": {[]cloudflare.AccessResult{
			{Target: a, Status: cloudflare.Changed, SignedOut: true},
			{Target: b, Status: cloudflare.NotChanged, Err: errors.New("boom"), SignOutErr: errors.New("x")},
		}, 1, nil, []string{"b.example.com: NOT CHANGED: boom", "changed: a.example.com", "not changed: b.example.com", "not confirmed closed"}},
		"unverified": {[]cloudflare.AccessResult{
			{Target: a, Status: cloudflare.Unverified, Err: errors.New("unread"), SignedOut: true},
			{Target: b, Status: cloudflare.NotAttempted},
		}, 1, nil, []string{"UNVERIFIED: unread", "not attempted: b.example.com", "b.example.com: not signed out"}},
		"a warning": {[]cloudflare.AccessResult{
			{Target: a, Status: cloudflare.Changed, SignedOut: true, Warning: "settings differ"},
		}, 0, nil, []string{"settings differ"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			code, out, errOut := runSet(&fakeChanger{plan: closing, results: tc.results}, true, someNames)
			if code != tc.code {
				t.Errorf("exit %d, want %d\n%s%s", code, tc.code, out, errOut)
			}
			wantAll(t, out, tc.out...)
			wantAll(t, errOut, tc.err...)
		})
	}
}

func TestParseAudienceFlag(t *testing.T) {
	for in, want := range map[string]cloudflare.Audience{"self": cloudflare.AudienceOwner, "members": cloudflare.AudienceMembers} {
		if got, err := parseAudienceFlag(in); err != nil || got != want {
			t.Errorf("%q = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "gated", "none", "bookmark", "Members"} {
		if got, err := parseAudienceFlag(in); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

// The real shared policies let in people a table of addresses cannot hold, and
// the preview says so in both directions (SERV-519).
func TestSetAccessCLI_SaysWhoIsNotListed(t *testing.T) {
	const (
		domainIn   = "Anyone with an address at the members email domain gets in too."
		domainOut  = "Anyone with an address at the members email domain loses access too."
		ownerNote  = "The owner is not named here: the owner-only policy lets in members of the Cloudflare account, not an address."
		neither    = "A member of the Cloudflare account, the owner included, who is neither in the members group nor at the members email domain loses access."
		notInGroup = "A member of the Cloudflare account, the owner included, who is not in the members group loses access."
		keeps      = "Members of the Cloudflare account keep access, even if listed here."
		noOne      = "no one gains or loses access"
	)
	all := []string{domainIn, domainOut, ownerNote, neither, notInGroup, keeps, noOne}
	open, closing := cloudflare.AudienceMembers, cloudflare.AudienceOwner
	cases := map[string]struct {
		to              cloudflare.Audience
		account, domain bool
		people          []string
		want            []string
	}{
		"open, account and domain":   {open, true, true, []string{"ada@example.com"}, []string{domainIn, ownerNote, neither}},
		"open, account only":         {open, true, false, []string{"ada@example.com"}, []string{ownerNote, notInGroup}},
		"open, domain only":          {open, false, true, []string{"ada@example.com"}, []string{domainIn}},
		"open, older shapes":         {open, false, false, []string{"ada@example.com"}, nil},
		"open, no one named":         {open, true, true, nil, []string{domainIn, ownerNote, neither}},
		"open, older, no one named":  {open, false, false, nil, []string{noOne}},
		"close, account and domain":  {closing, true, true, []string{"ada@example.com"}, []string{domainOut, keeps}},
		"close, account only":        {closing, true, false, []string{"ada@example.com"}, []string{keeps}},
		"close, domain only":         {closing, false, true, []string{"ada@example.com"}, []string{domainOut}},
		"close, no one named":        {closing, true, true, nil, []string{domainOut, keeps}},
		"close, older, no one named": {closing, false, false, nil, []string{noOne}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			target := cloudflare.AccessTarget{Hostname: "cook.example.com", Now: closing, Gain: tc.people, DomainMoves: tc.domain}
			if tc.to == closing {
				target.Now, target.Gain, target.Lose = open, nil, tc.people
			}
			_, out, _ := runSet(&fakeChanger{plan: cloudflare.AccessPlan{To: tc.to, OwnerIsAccount: tc.account,
				Targets: []cloudflare.AccessTarget{target}}}, false, someNames)
			wantAll(t, out, tc.want...)
			for _, line := range all {
				if strings.Contains(out, line) && !slices.Contains(tc.want, line) {
					t.Errorf("output should not say %q:\n%s", line, out)
				}
			}
		})
	}
}

func TestSetAccessCLI_TheUnlistedAreTiedToTheAppsTheyAreTrueOf(t *testing.T) {
	plan := cloudflare.AccessPlan{To: cloudflare.AudienceOwner, OwnerIsAccount: true, Targets: []cloudflare.AccessTarget{
		{Hostname: "cook.example.com", Now: cloudflare.AudienceMembers, DomainMoves: true},
		{Hostname: "old.example.com", Now: cloudflare.AudienceMembers},
	}}
	_, out, _ := runSet(&fakeChanger{plan: plan}, false, someNames)
	wantAll(t, out, "loses access too. (cook.example.com)\n")

	// Nothing changes, so there is nobody to mention.
	plan.Targets = []cloudflare.AccessTarget{{Hostname: "cook.example.com", Now: cloudflare.AudienceOwner}}
	if _, out, _ := runSet(&fakeChanger{plan: plan}, false, someNames); strings.Contains(out, "Cloudflare account") {
		t.Errorf("output:\n%s", out)
	}
}
