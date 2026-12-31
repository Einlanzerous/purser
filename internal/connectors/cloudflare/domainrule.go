package cloudflare

// The members policy may admit a whole email domain beside the members group, so
// leaving the group does not shut out an address at it. `offboard` says so
// (SERV-520).

import (
	"context"
	"errors"
	"strings"
)

// MembersDomainRule reads the shared members policy and reports whether it
// includes an email domain, and whether email is at it. It only reads, and reads
// nothing while no members policy is configured. Neither answer carries the
// domain.
//
// It looks at what the policy holds, not at whether the policy has the expected
// shape: a policy Purser would refuse to attach still admits whoever it admits.
// An error means the answer is unknown, not that there is no such rule.
func (p *AccessProvisioner) MembersDomainRule(ctx context.Context, email string) (hasRule, applies bool, err error) {
	if p.cfg.MembersPolicyID == "" {
		return false, false, nil
	}
	all, err := p.listPolicies(ctx)
	if err != nil {
		return false, false, err
	}
	for _, pol := range all {
		if appStr(pol, "id") != p.cfg.MembersPolicyID {
			continue
		}
		return domainRules(pol, email)
	}
	return false, false, errors.New("cloudflare: the account has no reusable policy with the id in " + membersPolicyVar)
}

func domainRules(pol rawApp, email string) (hasRule, applies bool, err error) {
	unreadable := errors.New("cloudflare: the members policy's include cannot be read")
	include, ok := pol["include"].([]any)
	if !ok {
		return false, false, unreadable
	}
	at := normalDomain(email[strings.LastIndex(email, "@")+1:])
	unknown := false
	for _, raw := range include {
		key, body, ok := soleRule(map[string]any{"include": []any{raw}})
		domain := normalDomain(mapStr(body, "domain"))
		switch {
		case !ok || (key == "email_domain" && domain == ""):
			unknown = true
		case key == "email_domain":
			hasRule = true
			applies = applies || domain == at
		}
	}
	// A rule that was read stands, whatever else could not be.
	if unknown && !hasRule {
		return false, false, unreadable
	}
	return hasRule, applies, nil
}
