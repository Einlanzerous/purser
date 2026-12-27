package cloudflare

// The two shared (reusable) Access policies a gate references, and the check
// that each is exactly what its setting says it is (SERV-509). Purser attaches
// them by id and never edits one. A wrong id could open private apps, so
// neither is used until the policies behind the ids have been read.

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Einlanzerous/purser/internal/spinup"
)

const (
	selfPolicyVar    = "PURSER_CF_ACCESS_SELF_POLICY_ID"
	membersPolicyVar = "PURSER_CF_ACCESS_MEMBERS_POLICY_ID"
	groupVar         = "PURSER_CF_ACCESS_GROUP_ID"
)

// listPolicies returns every reusable policy in the account. The account
// endpoint lists only reusable ones (observed, PRSR-40).
func (p *AccessProvisioner) listPolicies(ctx context.Context) ([]rawApp, error) {
	return p.listAll(ctx, fmt.Sprintf("/accounts/%s/access/policies", p.cfg.AccountID), "reusable Access policies")
}

// verifiedPolicies reads the reusable policies and checks the configured ids.
func (p *AccessProvisioner) verifiedPolicies(ctx context.Context) (policySet, error) {
	if p.cfg.SelfPolicyID == "" && p.cfg.MembersPolicyID == "" {
		return policySet{group: p.cfg.GroupID}, nil
	}
	all, err := p.listPolicies(ctx)
	if err != nil {
		return policySet{group: p.cfg.GroupID}, err
	}
	return p.verifyPolicies(all)
}

// verifyPolicies returns the ids that may be used. Every configured policy must
// pass, or neither is used: swapped or equal ids are one mistake about two
// settings. An unset id is left empty, which only disables what needs it, and so
// is the members id when there is no group to check it against.
//
// The error wraps spinup.ErrRefused: the read worked, and re-running changes
// nothing until a setting or a policy does.
func (p *AccessProvisioner) verifyPolicies(all []rawApp) (policySet, error) {
	none := policySet{group: p.cfg.GroupID}
	self, members := p.cfg.SelfPolicyID, p.cfg.MembersPolicyID
	if self != "" && self == members {
		return none, fmt.Errorf("%w: cloudflare: %s and %s name the same policy (%s)",
			spinup.ErrRefused, selfPolicyVar, membersPolicyVar, self)
	}
	set := none

	if self != "" {
		pol, err := p.sharedPolicy(all, selfPolicyVar, self)
		if err != nil {
			return none, err
		}
		key, body, ok := soleRule(pol)
		email := mapStr(body, "email")
		if !ok || key != "email" || len(body) != 1 || strings.Count(email, "@") != 1 {
			return none, p.wrongPolicy(pol, selfPolicyVar, "it must include exactly one email address and nothing else")
		}
		set.self = self
	}

	if members != "" && p.cfg.GroupID != "" {
		pol, err := p.sharedPolicy(all, membersPolicyVar, members)
		if err != nil {
			return none, err
		}
		if !includesOnlyGroup(pol, p.cfg.GroupID) {
			return none, p.wrongPolicy(pol, membersPolicyVar, "it must include the members group ("+groupVar+") and nothing else")
		}
		set.members = members
	}
	return set, nil
}

// sharedPolicy finds one configured policy and checks what both must satisfy.
func (p *AccessProvisioner) sharedPolicy(all []rawApp, variable, id string) (rawApp, error) {
	for _, pol := range all {
		if appStr(pol, "id") != id {
			continue
		}
		if v, present := pol["reusable"]; present && v != true {
			return nil, p.wrongPolicy(pol, variable, "it must be a reusable policy")
		}
		if appStr(pol, "decision") != "allow" {
			return nil, p.wrongPolicy(pol, variable, "its decision must be allow")
		}
		if !emptyRules(pol, "require") || !emptyRules(pol, "exclude") {
			return nil, p.wrongPolicy(pol, variable, "it must have nothing in require or exclude")
		}
		return pol, nil
	}
	return nil, fmt.Errorf("%w: cloudflare: %s names %s, and the account has no reusable policy with that id",
		spinup.ErrRefused, variable, id)
}

// wrongPolicy names the setting, the policy, the rule it breaks and the kinds of
// rule it holds. It never prints a value from inside a rule: those are people's
// addresses, and ids and claims that describe how they sign in.
func (p *AccessProvisioner) wrongPolicy(pol rawApp, variable, rule string) error {
	return fmt.Errorf("%w: cloudflare: %s names policy %q (%s), which is not the expected shape: %s (found %s) — neither shared policy is used until this is put right",
		spinup.ErrRefused, variable, appStr(pol, "name"), appStr(pol, "id"), rule, describeRules(pol, p.cfg.GroupID))
}

// ruleKinds are Cloudflare's documented Access rule kinds, and the only text
// from inside a rule that describeRules prints. Three are listed in both of the
// spellings Cloudflare uses.
var ruleKinds = map[string]bool{
	"any_valid_service_token":   true,
	"auth_context":              true,
	"auth_method":               true,
	"azureAD":                   true,
	"azure_ad":                  true,
	"certificate":               true,
	"cloudflare_account_member": true,
	"common_name":               true,
	"device_posture":            true,
	"email":                     true,
	"email_domain":              true,
	"email_list":                true,
	"everyone":                  true,
	"external_evaluation":       true,
	"geo":                       true,
	"github-organization":       true,
	"github_organization":       true,
	"group":                     true,
	"gsuite":                    true,
	"ip":                        true,
	"ip_list":                   true,
	"linked_app_token":          true,
	"login_method":              true,
	"oidc":                      true,
	"okta":                      true,
	"saml":                      true,
	"service_token":             true,
	"service_token_tag":         true,
	"user_risk_score":           true,
}

// describeRules counts a policy's rules by kind, such as "include: 1 email,
// 1 login_method; require: none; exclude: none".
func describeRules(pol rawApp, group string) string {
	var parts []string
	for _, field := range []string{"include", "require", "exclude"} {
		parts = append(parts, field+": "+describeRuleList(pol[field], group))
	}
	return strings.Join(parts, "; ")
}

func describeRuleList(v any, group string) string {
	if v == nil {
		return "none"
	}
	list, ok := v.([]any)
	if !ok {
		return "unreadable"
	}
	if len(list) == 0 {
		return "none"
	}
	counts := map[string]int{}
	for _, raw := range list {
		counts[describeRule(raw, group)]++
	}
	var out []string
	for _, kind := range slices.Sorted(maps.Keys(counts)) {
		out = append(out, fmt.Sprintf("%d %s", counts[kind], kind))
	}
	return strings.Join(out, ", ")
}

// describeRule names one rule's kind. It adds a note where the kind is an
// expected one and the reason for the refusal is inside the rule.
func describeRule(raw any, group string) string {
	key, body, ok := soleRule(map[string]any{"include": []any{raw}})
	switch {
	case !ruleKinds[key]:
		return "unrecognised"
	case !ok:
		return key + " (unreadable)"
	case key == "group" && group != "" && mapStr(body, "id") == group:
		return "group (the members group)"
	case key == "group" && group != "":
		return "group (not the members group)"
	case key == "email" && (len(body) != 1 || strings.Count(mapStr(body, "email"), "@") != 1):
		return "email (not one plain address)"
	}
	return key
}
