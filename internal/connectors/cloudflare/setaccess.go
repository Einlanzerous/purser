package cloudflare

// `purser set-access` (SERV-510): opening an existing application to members,
// or closing it back to the owner. It is the one place Purser takes a policy off
// an application, and the only write it makes to one is that swap.
//
// PlanAccess reads only, and is both the preview and the check SetAccess repeats
// before every write. SetAccess acts only on what PlanAccess passed, so the two
// cannot disagree about what is allowed.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/Einlanzerous/purser/internal/spinup"
)

// AccessRequest names the applications and the audience they should have.
type AccessRequest struct {
	// To is AudienceOwner or AudienceMembers. There is no default.
	To    Audience
	Hosts []string
	Locks spinup.LockList
}

// AccessTarget is what one hostname's application is now and would become.
type AccessTarget struct {
	Hostname        string
	Now             Audience
	Reason          string
	AppID, Name     string
	Gain, Lose      []string
	SessionDuration string
	// Unlisted says why Gain and Lose could not be worked out. Only closing
	// goes ahead without them.
	Unlisted string
	// DomainMoves: the members email domain gains access with this change when
	// opening, and loses it when closing. Its people cannot be listed.
	DomainMoves bool
	// Beside are other applications that also cover the hostname.
	Beside []CoveringApp
	// Refused is why this application will not be touched.
	Refused error

	app rawApp
}

// AccessPlan is the answer for every hostname asked about.
type AccessPlan struct {
	To      Audience
	Targets []AccessTarget
	// OwnerIsAccount: the owner-only policy admits the members of the
	// Cloudflare account, so Gain and Lose cannot name the owner.
	OwnerIsAccount bool

	req     AccessRequest
	set     policySet
	members []string
}

// Refused reports that at least one hostname was refused, so none is changed.
func (pl AccessPlan) Refused() bool {
	return slices.ContainsFunc(pl.Targets, func(t AccessTarget) bool { return t.Refused != nil })
}

// PlanAccess reads the account and says what a change would do. It writes
// nothing. An error is one that covers every hostname; a single hostname's
// refusal is on its target.
func (p *AccessProvisioner) PlanAccess(ctx context.Context, req AccessRequest) (AccessPlan, error) {
	out := AccessPlan{To: req.To}

	var shape spinup.AccessShape
	switch req.To {
	case AudienceOwner:
		shape = spinup.AccessSelf
	case AudienceMembers:
		shape = spinup.AccessGated
	default:
		return out, fmt.Errorf("%w: cloudflare: access can be set to %s or %s, not %q",
			spinup.ErrRefused, AudienceOwner, AudienceMembers, req.To)
	}
	opening := req.To != AudienceOwner

	var hosts []string
	for _, raw := range req.Hosts {
		host, err := spinup.Hostname(raw)
		if err != nil {
			return out, err
		}
		if !slices.Contains(hosts, host) {
			hosts = append(hosts, host)
		}
	}
	if len(hosts) == 0 {
		return out, fmt.Errorf("%w: cloudflare: no hostname was named", spinup.ErrRefused)
	}
	req.Hosts = hosts
	out.req = req

	// Opening needs a usable lock list. Closing needs none: the lock stops
	// opening only.
	if opening {
		if err := req.Locks.Err(); err != nil {
			return out, fmt.Errorf("%w, so no application can be opened until it is set correctly", err)
		}
	}
	if err := p.available(spinup.ServiceSpec{Access: shape}); err != nil {
		return out, err
	}

	policies, err := p.listPolicies(ctx)
	if err != nil {
		return out, err
	}
	set, err := p.verifyPolicies(policies)
	if err != nil {
		return out, err
	}
	// available has checked the settings are there; these say the policies
	// behind them were read and passed.
	if opening && set.members == "" || !opening && set.self == "" {
		return out, fmt.Errorf("%w: cloudflare: no checked policy for %s, so nothing can be changed", spinup.ErrRefused, req.To)
	}
	out.set, out.OwnerIsAccount = set, set.selfIsAccount

	apps, err := p.listApps(ctx)
	if err != nil {
		return out, err
	}

	// The members group is who opening lets in, so opening is refused when it
	// cannot be listed. Closing goes ahead and says it could not list them.
	members, membersErr := p.groupEmails(ctx)
	if opening && membersErr != nil {
		return out, membersErr
	}
	out.members = members
	owner := ownerEmail(policies, set.self)

	for _, host := range hosts {
		t := AccessTarget{Hostname: host}
		l, err := sortApps(apps, host)
		switch {
		case err != nil:
			t.Refused = err
		case l.own == nil:
			t.Refused = fmt.Errorf("%w: cloudflare: %s has no Access application of its own%s",
				spinup.ErrRefused, host, pathNote(l.beside))
		default:
			t.app = l.own
			t.AppID, t.Name = appStr(l.own, "id"), appStr(l.own, "name")
			t.SessionDuration = appStr(l.own, "session_duration")
			t.Now, t.Reason = audienceOf(l.own, set)
			t.Refused = p.changeable(t, req.To)
		}
		for _, other := range l.beside {
			c := CoveringApp{ID: appStr(other, "id"), Name: appStr(other, "name"), Domain: appStr(other, "domain")}
			c.Audience, c.Reason = audienceOf(other, set)
			t.Beside = append(t.Beside, c)
		}
		// Said over whatever else is wrong: a locked hostname is not opened,
		// whatever its application looks like, and even if it is open already.
		if opening {
			if err := req.Locks.Check(host, shape); err != nil {
				t.Refused = err
			}
		}
		if t.Refused == nil && t.Now != req.To {
			t.DomainMoves = set.membersDomain && (opening || set.onSharedMembers(t.app))
			// An owner at the members email domain is let in by it.
			members := members
			if t.DomainMoves && strings.HasSuffix(owner, "@"+normalDomain(p.cfg.MembersDomain)) {
				members = append(slices.Clone(members), owner)
			}
			switch {
			case membersErr != nil:
				t.Unlisted = membersErr.Error()
			case opening:
				t.Gain, t.Lose = without(members, []string{owner}), without([]string{owner}, members)
			default:
				t.Gain, t.Lose = without([]string{owner}, members), without(members, []string{owner})
			}
		}
		out.Targets = append(out.Targets, t)
	}
	return out, nil
}

// changeable refuses every application that is not plainly owner only or
// members.
func (p *AccessProvisioner) changeable(t AccessTarget, to Audience) error {
	name := fmt.Sprintf("%q (%s)", t.Name, t.AppID)
	switch t.Now {
	case AudienceOwner, AudienceMembers:
	case AudienceUnknown:
		return fmt.Errorf("%w: cloudflare: %s cannot be told apart from owner only or members until %s, %s and %s are all set",
			spinup.ErrUnavailable, name, selfPolicyVar, membersPolicyVar, groupVar)
	default:
		found := string(t.Now)
		if t.Reason != "" {
			found += " (" + t.Reason + ")"
		}
		return fmt.Errorf("%w: cloudflare: %s is %s. set-access changes only an application that is %s or %s, so this one is changed in the Cloudflare dashboard, locked or not",
			spinup.ErrRefused, name, found, AudienceOwner, AudienceMembers)
	}
	if t.AppID == "" {
		return fmt.Errorf("%w: cloudflare: %s came back with no id", spinup.ErrRefused, name)
	}
	if t.Now != to && appStr(t.app, "aud") == "" {
		return fmt.Errorf("%w: cloudflare: %s came back with no audience tag, so a write to it could not be verified", spinup.ErrRefused, name)
	}
	return nil
}

// ─── applying ───────────────────────────────────────────────────────────────

// ChangeStatus is what became of one application.
type ChangeStatus string

const (
	// Changed — written, read back, and it is what was asked for.
	Changed ChangeStatus = "changed"
	// Unchanged — it already was.
	Unchanged ChangeStatus = "already"
	// NotChanged — the write did not land: it still reads as it did.
	NotChanged ChangeStatus = "not changed"
	// Unverified — a write was sent and what it did is not established.
	Unverified ChangeStatus = "unverified"
	// NotAttempted — the run stopped before writing this one.
	NotAttempted ChangeStatus = "not attempted"
)

// AccessResult is one hostname's outcome.
type AccessResult struct {
	Target AccessTarget
	Status ChangeStatus
	Err    error
	// SignedOut and SignOutErr report the sign-out that closing calls. Both are
	// zero when it was not called.
	SignedOut  bool
	SignOutErr error
	// Warning names other fields that read differently after the write.
	Warning string
}

// OK reports that the application is what was asked for and, when closing, that
// its sessions were ended.
func (r AccessResult) OK() bool {
	return (r.Status == Changed || r.Status == Unchanged) && r.SignOutErr == nil
}

// SetAccess carries out a plan with no refusals. It stops at the first
// application that is not what was asked for, and reports every one.
//
// Before each write the whole check is run again over every hostname not yet
// done: an application that changed since the plan stops the run, and before the
// first write that means nothing at all changes.
func (p *AccessProvisioner) SetAccess(ctx context.Context, plan AccessPlan) []AccessResult {
	out := make([]AccessResult, len(plan.Targets))
	for i, t := range plan.Targets {
		out[i] = AccessResult{Target: t, Status: NotAttempted}
	}
	if len(plan.Targets) == 0 || plan.Refused() {
		return out
	}

	for i := range plan.Targets {
		fresh, err := p.recheck(ctx, plan, i)
		if err != nil {
			out[i].Err = err
			break
		}
		r := &out[i]
		t := fresh.Targets[0]
		if t.Now == plan.To {
			r.Status = Unchanged
		} else {
			r.Status, r.Warning, r.Err = p.swapPolicy(ctx, t, fresh.set, plan.To)
		}
		// Closing always signs everyone out, the owner included, and also when
		// the application was owner only already or the write is in doubt:
		// Cloudflare checks a person at sign-in, so a session outlives the
		// policy that admitted it.
		if plan.To == AudienceOwner {
			if err := p.signOut(ctx, t.AppID); err != nil {
				r.SignOutErr = err
			} else {
				r.SignedOut = true
			}
		}
		// A failed sign-out does not stop the run: the application is closed,
		// and stopping would leave the ones after it open.
		if r.Status != Changed && r.Status != Unchanged {
			break
		}
	}
	return out
}

// recheck plans the remaining hostnames again and refuses to go on unless every
// one is still what the plan found. The first target of the result is the one
// about to be written.
func (p *AccessProvisioner) recheck(ctx context.Context, plan AccessPlan, from int) (AccessPlan, error) {
	req := plan.req
	req.Hosts = nil
	for _, t := range plan.Targets[from:] {
		req.Hosts = append(req.Hosts, t.Hostname)
	}
	fresh, err := p.PlanAccess(ctx, req)
	if err != nil {
		return fresh, fmt.Errorf("the check before writing failed: %w", err)
	}
	if len(fresh.Targets) != len(plan.Targets[from:]) {
		return fresh, errors.New("the check before writing did not cover every hostname")
	}
	for i, now := range fresh.Targets {
		was := plan.Targets[from+i]
		if now.Refused != nil {
			return fresh, fmt.Errorf("%s is refused since the check: %w", now.Hostname, now.Refused)
		}
		if !reflect.DeepEqual(comparable(now.app), comparable(was.app)) {
			return fresh, fmt.Errorf("%w: cloudflare: the application for %s changed since the check — run it again to see what it is now",
				spinup.ErrRefused, now.Hostname)
		}
	}
	if fresh.set != plan.set {
		return fresh, fmt.Errorf("%w: cloudflare: who the shared policies let in changed since the check — run it again to see who that is now", spinup.ErrRefused)
	}
	if plan.To != AudienceOwner && !slices.Equal(fresh.members, plan.members) {
		return fresh, fmt.Errorf("%w: cloudflare: the members group changed since the check — run it again to see who would get in", spinup.ErrRefused)
	}
	return fresh, nil
}

// comparable is an application without the one thing in it that this run's own
// writes move: a shared policy's count of the applications using it, where
// Cloudflare reports it inside the application.
func comparable(app rawApp) rawApp {
	out := rawApp{}
	for k, v := range app {
		out[k] = v
	}
	if list, ok := app["policies"].([]any); ok {
		policies := make([]any, len(list))
		for i, raw := range list {
			pol, ok := raw.(map[string]any)
			if !ok {
				policies[i] = raw
				continue
			}
			c := map[string]any{}
			for k, v := range pol {
				if k != "app_count" {
					c[k] = v
				}
			}
			policies[i] = c
		}
		out["policies"] = policies
	}
	return out
}

// swapPolicy replaces the one policy on an application with a reference to the
// shared one, sends everything else back as read, and reads the result back.
// Only that read can report a change: the answer to the write is not trusted
// either way.
func (p *AccessProvisioner) swapPolicy(ctx context.Context, t AccessTarget, set policySet, to Audience) (ChangeStatus, string, error) {
	policy := set.members
	if to == AudienceOwner {
		policy = set.self
	}
	if policy == "" {
		return NotAttempted, "", fmt.Errorf("%w: cloudflare: no checked policy for %s", spinup.ErrRefused, to)
	}
	body := withoutServerOwned(t.app)
	body["policies"] = []any{map[string]any{"id": policy, "precedence": 1}}
	_, writeErr := p.updateApp(ctx, t.AppID, body)

	apps, err := p.listApps(ctx)
	if err != nil {
		if writeErr != nil {
			return Unverified, "", fmt.Errorf("the write failed (%v) and the application could not be read back: %w", writeErr, err)
		}
		return Unverified, "", fmt.Errorf("the write was accepted and the application could not be read back: %w", err)
	}
	var after rawApp
	for _, app := range apps {
		if appStr(app, "id") == t.AppID {
			after = app
		}
	}
	if after == nil {
		return Unverified, "", fmt.Errorf("application %s is not in the account after the write (write error: %v)", t.AppID, writeErr)
	}
	got, why := audienceOf(after, set)
	reads := string(got)
	if why != "" {
		reads += " (" + why + ")"
	}
	if writeErr != nil {
		// A write that reported failure is never success, even if the
		// application now reads as asked.
		if got == t.Now && reflect.DeepEqual(after["policies"], t.app["policies"]) {
			return NotChanged, "", fmt.Errorf("the write failed, and it still reads as %s: %w", reads, writeErr)
		}
		return Unverified, "", fmt.Errorf("the write failed, yet the application now reads as %s: %w", reads, writeErr)
	}
	l, err := sortApps(apps, t.Hostname)
	switch {
	case err != nil:
		return Unverified, "", fmt.Errorf("written, but the hostname can no longer be told apart: %w", err)
	case appStr(l.own, "id") != t.AppID:
		return Unverified, "", fmt.Errorf("written, but application %s no longer reads as the one for %s", t.AppID, t.Hostname)
	case got != to:
		return Unverified, "", fmt.Errorf("written, but it reads back as %s, not %s", reads, to)
	case appStr(after, "aud") != appStr(t.app, "aud"):
		return Unverified, "", fmt.Errorf("written, but its audience tag (AUD) changed, so whatever checks tokens against the old one will refuse them")
	}
	return Changed, otherChanges(t.app, after), nil
}

// otherChanges names the fields, apart from the policy list and what Cloudflare
// assigns, that read differently after the write.
func otherChanges(before, after rawApp) string {
	a, b := withoutServerOwned(before), withoutServerOwned(after)
	delete(a, "policies")
	delete(b, "policies")
	var keys []string
	for k, v := range a {
		if !reflect.DeepEqual(v, b[k]) {
			keys = append(keys, k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	return "these settings also read differently after the write, so check them in the Cloudflare dashboard: " + strings.Join(keys, ", ")
}

// signOut ends every session of one application.
func (p *AccessProvisioner) signOut(ctx context.Context, id string) error {
	path := fmt.Sprintf("/accounts/%s/access/apps/%s/revoke_tokens", p.cfg.AccountID, id)
	_, err := p.api.do(ctx, http.MethodPost, path, nil)
	return err
}

// ─── who gets in ────────────────────────────────────────────────────────────

// groupEmails lists the members group, or fails: a group that admits by anything
// but an email address, or narrows with require or exclude, is one whose members
// cannot be named. The error never prints a rule's contents.
func (p *AccessProvisioner) groupEmails(ctx context.Context) ([]string, error) {
	unlisted := func(why string) error {
		return fmt.Errorf("%w: cloudflare: the members group (%s) cannot be listed as people: %s", spinup.ErrRefused, groupVar, why)
	}
	if p.cfg.GroupID == "" {
		return nil, unlisted("it is not set")
	}
	raw, err := p.api.do(ctx, http.MethodGet, fmt.Sprintf("/accounts/%s/access/groups/%s", p.cfg.AccountID, p.cfg.GroupID), nil)
	if err != nil {
		return nil, fmt.Errorf("cloudflare: the members group could not be read: %w", err)
	}
	var env struct {
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("cloudflare: decode the members group: %w", err)
	}
	include, ok := env.Result["include"].([]any)
	if !ok || len(include) == 0 {
		return nil, unlisted("it has no include list")
	}
	if !emptyRules(env.Result, "require") || !emptyRules(env.Result, "exclude") {
		return nil, unlisted("it has something in require or exclude")
	}
	var out []string
	for _, raw := range include {
		key, body, ok := soleRule(map[string]any{"include": []any{raw}})
		email := strings.ToLower(strings.TrimSpace(mapStr(body, "email")))
		if !ok || key != "email" || len(body) != 1 || strings.Count(email, "@") != 1 {
			return nil, unlisted("it includes something that is not an email address")
		}
		if !slices.Contains(out, email) {
			out = append(out, email)
		}
	}
	sort.Strings(out)
	return out, nil
}

// ownerEmail is the address the verified owner policy admits, or "" when it
// admits the Cloudflare account's members instead.
func ownerEmail(policies []rawApp, id string) string {
	for _, pol := range policies {
		if id != "" && appStr(pol, "id") == id {
			_, body, _ := soleRule(pol)
			return strings.ToLower(strings.TrimSpace(mapStr(body, "email")))
		}
	}
	return ""
}

// without returns what is in a and not in b.
func without(a, b []string) []string {
	var out []string
	for _, v := range a {
		if v != "" && !slices.Contains(b, v) {
			out = append(out, v)
		}
	}
	return out
}

// pathNote mentions what covers only part of a hostname that has no application.
func pathNote(others []rawApp) string {
	if len(others) == 0 {
		return ""
	}
	return " (only for part of it: " + describeApps(others) + ")"
}
