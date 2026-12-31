package cloudflare

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMembersDomainRule(t *testing.T) {
	group := map[string]any{"group": map[string]any{"id": "g"}}
	domain := map[string]any{"email_domain": map[string]any{"domain": "Example.test"}}
	policy := func(include ...any) map[string]any {
		return map[string]any{"id": "members", "include": include}
	}
	cases := []struct {
		name             string
		status           int
		policy           map[string]any
		email            string
		rule, applies    bool
		wantUnknownError bool
	}{
		{name: "address at the domain", policy: policy(group, domain), email: "ada@example.test", rule: true, applies: true},
		{name: "address elsewhere", policy: policy(group, domain), email: "ada@elsewhere.test", rule: true},
		{name: "a subdomain is elsewhere", policy: policy(group, domain), email: "ada@mail.example.test", rule: true},
		{name: "no domain rule", policy: policy(group), email: "ada@example.test"},
		{name: "a domain rule beside an unreadable one", policy: policy(domain, "junk"), email: "ada@example.test", rule: true, applies: true},
		{name: "the read fails", status: http.StatusForbidden, policy: policy(group), email: "ada@example.test", wantUnknownError: true},
		{name: "no such policy", policy: map[string]any{"id": "other", "include": []any{group}}, email: "ada@example.test", wantUnknownError: true},
		{name: "no include", policy: map[string]any{"id": "members"}, email: "ada@example.test", wantUnknownError: true},
		{name: "an unreadable rule", policy: policy(group, "junk"), email: "ada@example.test", wantUnknownError: true},
		{name: "a domain rule with no domain", policy: policy(map[string]any{"email_domain": map[string]any{}}), email: "ada@example.test", wantUnknownError: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/accounts/acct/access/policies" {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": []any{tc.policy}})
			}))
			defer srv.Close()
			p := newAccessWithBase(t, srv.URL, AccessConfig{APIToken: "t", AccountID: "acct", MembersPolicyID: "members"})
			rule, applies, err := p.MembersDomainRule(context.Background(), tc.email)
			if (err != nil) != tc.wantUnknownError || rule != tc.rule || applies != tc.applies {
				t.Fatalf("got rule=%v applies=%v err=%v", rule, applies, err)
			}
		})
	}
}

func TestMembersDomainRuleReadsNothingWithoutAPolicy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()
	p := newAccessWithBase(t, srv.URL, AccessConfig{APIToken: "t", AccountID: "acct"})
	if rule, applies, err := p.MembersDomainRule(context.Background(), "ada@example.test"); rule || applies || err != nil {
		t.Fatalf("got rule=%v applies=%v err=%v", rule, applies, err)
	}
}
