package cloudflare

import (
	"errors"
	"strings"
	"testing"

	"github.com/Einlanzerous/purser/internal/spinup"
)

// A refused policy says which kinds of rule it holds, so the setting or the
// check can be put right, and nothing from inside a rule (SERV-518). Every value
// below contains "secret", which must never reach the message.
func TestVerifyPolicies_ARefusalNamesRuleKindsAndNoValues(t *testing.T) {
	rule := func(kind string, body any) map[string]any { return map[string]any{kind: body} }
	login := rule("login_method", map[string]any{"id": "secret-idp"})
	mail := rule("email", map[string]any{"email": "secret@example.com"})
	member := rule("cloudflare_account_member", map[string]any{"account_id": "secret-account"})
	theGroup := rule("group", map[string]any{"id": testGroup})
	otherGroup := rule("group", map[string]any{"id": "secret-group"})

	cases := map[string]struct {
		members bool // the members policy is the broken one, not the owner's
		field   string
		value   any
		want    string
	}{
		"login method":          {field: "include", value: []any{login}, want: "include: 1 login_method; require: none; exclude: none"},
		"account member":        {field: "include", value: []any{member}, want: "include: 1 cloudflare_account_member;"},
		"several kinds":         {field: "include", value: []any{mail, login, mail}, want: "include: 2 email, 1 login_method;"},
		"email with no address": {field: "include", value: []any{rule("email", map[string]any{"email": "secret"})}, want: "include: 1 email (not one plain address);"},
		"nothing":               {field: "include", value: []any{}, want: "include: none;"},
		"missing":               {field: "include", value: nil, want: "include: none;"},
		"unreadable list":       {field: "include", value: "secret", want: "include: unreadable;"},
		"unreadable rule":       {field: "include", value: []any{rule("saml", "secret")}, want: "include: 1 saml (unreadable);"},
		"unknown kind":          {field: "include", value: []any{rule("secret_kind", map[string]any{})}, want: "include: 1 unrecognised;"},
		"not a rule":            {field: "include", value: []any{"secret"}, want: "include: 1 unrecognised;"},
		"two keys in one rule":  {field: "include", value: []any{map[string]any{"email": map[string]any{}, "secret": map[string]any{}}}, want: "include: 1 unrecognised;"},
		"require":               {field: "require", value: []any{login}, want: "include: 1 email; require: 1 login_method; exclude: none"},
		"exclude":               {field: "exclude", value: []any{mail}, want: "exclude: 1 email)"},
		"another group":         {members: true, field: "include", value: []any{otherGroup}, want: "include: 1 group (not the members group);"},
		"group and more":        {members: true, field: "include", value: []any{theGroup, login}, want: "include: 1 group (the members group), 1 login_method;"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var all []rawApp
			for _, pol := range sharedPolicies() {
				all = append(all, pol)
			}
			broken := all[0]
			if tc.members {
				broken = all[1]
			}
			broken[tc.field] = tc.value

			p := &AccessProvisioner{cfg: AccessConfig{
				GroupID: testGroup, SelfPolicyID: testSelfPolicy, MembersPolicyID: testMembersPolicy,
			}}
			set, err := p.verifyPolicies(all)
			if !errors.Is(err, spinup.ErrRefused) {
				t.Fatalf("err = %v, want a refusal", err)
			}
			if set.self != "" || set.members != "" {
				t.Errorf("a refused policy set is usable: %+v", set)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the refusal does not say %q: %v", tc.want, err)
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "@") {
				t.Errorf("the refusal prints a value: %v", err)
			}
		})
	}
}
