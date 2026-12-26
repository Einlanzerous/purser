package cloudflare

// The two shared (reusable) Access policies a gate references, and the check
// that each is exactly what its setting says it is (SERV-509). Purser attaches
// them by id and never edits one. A wrong id could open private apps, so
// neither is used until the policies behind the ids have been read.

import (
	"context"
	"fmt"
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
		pol, err := sharedPolicy(all, selfPolicyVar, self)
		if err != nil {
			return none, err
		}
		key, body, ok := soleRule(pol)
		email := mapStr(body, "email")
		if !ok || key != "email" || len(body) != 1 || strings.Count(email, "@") != 1 {
			return none, wrongPolicy(pol, selfPolicyVar, "it must include exactly one email address and nothing else")
		}
		set.self = self
	}

	if members != "" && p.cfg.GroupID != "" {
		pol, err := sharedPolicy(all, membersPolicyVar, members)
		if err != nil {
			return none, err
		}
		if !includesOnlyGroup(pol, p.cfg.GroupID) {
			return none, wrongPolicy(pol, membersPolicyVar, "it must include the members group ("+groupVar+") and nothing else")
		}
		set.members = members
	}
	return set, nil
}

// sharedPolicy finds one configured policy and checks what both must satisfy.
func sharedPolicy(all []rawApp, variable, id string) (rawApp, error) {
	for _, pol := range all {
		if appStr(pol, "id") != id {
			continue
		}
		if v, present := pol["reusable"]; present && v != true {
			return nil, wrongPolicy(pol, variable, "it must be a reusable policy")
		}
		if appStr(pol, "decision") != "allow" {
			return nil, wrongPolicy(pol, variable, "its decision must be allow")
		}
		if !emptyRules(pol, "require") || !emptyRules(pol, "exclude") {
			return nil, wrongPolicy(pol, variable, "it must have nothing in require or exclude")
		}
		return pol, nil
	}
	return nil, fmt.Errorf("%w: cloudflare: %s names %s, and the account has no reusable policy with that id",
		spinup.ErrRefused, variable, id)
}

// wrongPolicy names the setting, the policy and the rule. It never prints the
// policy's contents, which hold people's addresses.
func wrongPolicy(pol rawApp, variable, rule string) error {
	return fmt.Errorf("%w: cloudflare: %s names policy %q (%s), which is not the expected shape: %s — neither shared policy is used until this is put right",
		spinup.ErrRefused, variable, appStr(pol, "name"), appStr(pol, "id"), rule)
}
