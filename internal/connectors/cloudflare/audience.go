package cloudflare

// This file answers one question about an Access application, who may reach it,
// and one about a hostname, which applications cover it (SERV-509). Both are
// answered by allow-list: anything this does not recognise is never called owner
// only, and never treated as not there.
//
// Nothing here calls Cloudflare, so the provisioner, `purser access` and
// `purser set-access` read an application the same way.

import (
	"fmt"
	"strings"

	"github.com/Einlanzerous/purser/internal/spinup"
)

// Audience is who an application admits.
type Audience string

const (
	// AudienceOwner — self_hosted, one hostname, exactly one policy: the shared
	// owner-only one.
	AudienceOwner Audience = "owner only"
	// AudienceMembers — the same with the shared members policy, or with the
	// private copy of the members rule that earlier releases wrote.
	AudienceMembers Audience = "members"
	// AudienceCustom — anything else, always with a reason.
	AudienceCustom Audience = "custom"
	// AudienceBookmark — a launcher tile, which gates nothing.
	AudienceBookmark Audience = "bookmark"
	// AudienceUnreadable — the policy list is missing or cannot be read.
	AudienceUnreadable Audience = "unreadable"
	// AudienceUnknown — the shared policy ids this would be compared with are
	// not configured or did not pass their checks.
	AudienceUnknown Audience = "unknown"
)

const (
	appTypeSelfHosted = "self_hosted"
	appTypeBookmark   = "bookmark"
)

// policySet is what an application's policy is compared against. An id is set
// only once verifyPolicies has checked the policy it names, so an unchecked id
// can never make anything read as owner only.
type policySet struct {
	self    string
	members string
	// selfIsAccount: the owner policy admits the members of this Cloudflare
	// account, so it names no address.
	selfIsAccount bool
	// membersDomain: the members policy also admits one email domain, whose
	// people cannot be listed.
	membersDomain bool
	// group is the members Access group, which is all the private legacy copy
	// is recognised by.
	group string
}

// complete reports whether both shared policies are known.
func (s policySet) complete() bool { return s.self != "" && s.members != "" }

// audienceOf classifies an application. The reason is set for custom and
// unreadable.
func audienceOf(app rawApp, set policySet) (Audience, string) {
	switch t := appStr(app, "type"); t {
	case appTypeBookmark:
		return AudienceBookmark, ""
	case appTypeSelfHosted:
	default:
		return AudienceCustom, fmt.Sprintf("its type is %q, not %s", t, appTypeSelfHosted)
	}

	list, ok := app["policies"].([]any)
	if !ok {
		return AudienceUnreadable, "the policy list is missing"
	}
	policies := make([]map[string]any, 0, len(list))
	for _, raw := range list {
		pol, ok := raw.(map[string]any)
		if !ok || (mapStr(pol, "id") == "" && mapStr(pol, "decision") == "") {
			return AudienceUnreadable, "the policy list holds an entry that cannot be read"
		}
		policies = append(policies, pol)
	}

	if why := notOneHostname(app); why != "" {
		return AudienceCustom, why
	}
	switch len(policies) {
	case 0:
		return AudienceCustom, "it has no policy"
	case 1:
	default:
		return AudienceCustom, fmt.Sprintf("it has %d policies", len(policies))
	}

	pol := policies[0]
	switch d := mapStr(pol, "decision"); d {
	case "allow", "":
	case "bypass":
		return AudienceCustom, "its policy is a Bypass, which asks nobody to sign in"
	default:
		return AudienceCustom, fmt.Sprintf("its policy's decision is %q, not allow", d)
	}

	id := mapStr(pol, "id")
	switch {
	case id != "" && id == set.self:
		return AudienceOwner, ""
	case id != "" && id == set.members:
		return AudienceMembers, ""
	case isPrivateMembersCopy(pol, set.group):
		return AudienceMembers, ""
	case !set.complete():
		return AudienceUnknown, ""
	}
	return AudienceCustom, "its one policy is neither of the two shared ones"
}

// isPrivateMembersCopy recognises the application-scoped policy earlier releases
// wrote into each members app: not reusable, allow, one include naming the
// members group, nothing in require or exclude.
func isPrivateMembersCopy(pol map[string]any, group string) bool {
	if reusable, ok := pol["reusable"].(bool); !ok || reusable {
		return false
	}
	return mapStr(pol, "decision") == "allow" && includesOnlyGroup(pol, group) &&
		emptyRules(pol, "require") && emptyRules(pol, "exclude")
}

// soleRule returns the single include rule of a policy and its single key.
func soleRule(pol map[string]any) (string, map[string]any, bool) {
	include, ok := pol["include"].([]any)
	if !ok || len(include) != 1 {
		return "", nil, false
	}
	rule, ok := include[0].(map[string]any)
	if !ok || len(rule) != 1 {
		return "", nil, false
	}
	for key, v := range rule {
		body, ok := v.(map[string]any)
		return key, body, ok
	}
	return "", nil, false
}

func includesOnlyGroup(pol map[string]any, group string) bool {
	key, body, ok := soleRule(pol)
	return ok && key == "group" && group != "" && mapStr(body, "id") == group
}

// emptyRules reports that a require or exclude list admits no condition: absent,
// null or empty. Anything else, including a shape this cannot read, is not.
func emptyRules(pol map[string]any, field string) bool {
	v, present := pol[field]
	if !present || v == nil {
		return true
	}
	list, ok := v.([]any)
	return ok && len(list) == 0
}

func mapStr(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// ─── hostnames ──────────────────────────────────────────────────────────────

// hostEntry is one thing an application says it fronts.
type hostEntry struct {
	// host is the lowercased hostname, possibly a wildcard pattern.
	host string
	// whole is false for a path beneath the host, or a port.
	whole bool
}

func (e hostEntry) wildcard() bool { return strings.Contains(e.host, "*") }

// covers reports whether the entry's host names hostname. A `*` matches any run
// of characters, dots included: reading a wildcard too widely costs a refusal,
// and reading it too narrowly puts a second application over somebody's gate.
func (e hostEntry) covers(hostname string) bool {
	if !e.wildcard() {
		return e.host == hostname
	}
	parts := strings.Split(e.host, "*")
	if !strings.HasPrefix(hostname, parts[0]) {
		return false
	}
	rest := hostname[len(parts[0]):]
	for _, part := range parts[1 : len(parts)-1] {
		i := strings.Index(rest, part)
		if i < 0 {
			return false
		}
		rest = rest[i+len(part):]
	}
	return strings.HasSuffix(rest, parts[len(parts)-1])
}

func parseHostEntry(s string) hostEntry {
	d := strings.TrimSpace(strings.ToLower(s))
	if i := strings.Index(d, "://"); i >= 0 {
		d = d[i+3:]
	}
	host, rest := d, ""
	if i := strings.IndexAny(d, "/?#"); i >= 0 {
		host, rest = d[:i], d[i:]
	}
	whole := strings.TrimRight(rest, "/") == "" || rest == "/*"
	if i := strings.Index(host, ":"); i >= 0 {
		host, whole = host[:i], false
	}
	return hostEntry{host: strings.TrimRight(host, "."), whole: whole}
}

// appEntries collects every hostname an application lists, under all of
// `domain`, `self_hosted_domains` and `destinations`. problem is set when a part
// of that cannot be read as a public hostname; the entries that could be read
// are returned either way, so a problem never hides coverage.
func appEntries(app rawApp) (entries []hostEntry, problem string) {
	add := func(s string) {
		if e := parseHostEntry(s); e.host != "" {
			entries = append(entries, e)
		}
	}
	if d := appStr(app, "domain"); d != "" {
		add(d)
	} else {
		problem = "it has no domain"
	}

	if v, present := app["self_hosted_domains"]; present && v != nil {
		list, ok := v.([]any)
		if !ok {
			problem = "`self_hosted_domains` cannot be read"
		}
		for _, raw := range list {
			s, ok := raw.(string)
			if !ok || s == "" {
				problem = "`self_hosted_domains` cannot be read"
				continue
			}
			add(s)
		}
	}

	if v, present := app["destinations"]; present && v != nil {
		list, ok := v.([]any)
		if !ok {
			problem = "`destinations` cannot be read"
		}
		for _, raw := range list {
			d, ok := raw.(map[string]any)
			if !ok {
				problem = "`destinations` cannot be read"
				continue
			}
			uri := mapStr(d, "uri")
			add(uri)
			add(mapStr(d, "hostname"))
			switch kind := mapStr(d, "type"); {
			case kind != "" && kind != "public":
				problem = fmt.Sprintf("it has a %q destination", kind)
			case uri == "":
				problem = "`destinations` cannot be read"
			}
		}
	}
	return entries, problem
}

// notOneHostname explains why an application does not serve exactly one
// hostname, or returns "".
func notOneHostname(app rawApp) string {
	entries, problem := appEntries(app)
	if problem != "" {
		return problem
	}
	var hosts []string
	seen := map[string]bool{}
	for _, e := range entries {
		if e.wildcard() {
			return fmt.Sprintf("it covers a wildcard (%s)", e.host)
		}
		if !seen[e.host] {
			seen[e.host] = true
			hosts = append(hosts, e.host)
		}
	}
	switch {
	case len(hosts) == 0:
		return "it lists no hostname"
	case len(hosts) > 1:
		return fmt.Sprintf("it serves several hostnames (%s)", strings.Join(hosts, ", "))
	}
	if isWholeHost(appStr(app, "domain"), hosts[0]) {
		switch servesWholeHost(app, hosts[0]) {
		case hostAmbiguous:
			return "its hostname fields disagree about whether it covers the whole host or a path"
		case hostPath:
			return "its `domain` names the whole host and its other hostname fields only a path or port"
		}
	}
	return ""
}

// relation is what one application is to one hostname.
type relation int

const (
	relNone relation = iota
	// relOwn — its `domain` is the hostname, whole, and neither of its lists
	// narrows that to a path: this hostname's application.
	relOwn
	// relAmbiguous — relOwn or relPath, and its own fields disagree which.
	relAmbiguous
	// relListed — another application that lists this hostname, whole, among
	// its extra ones.
	relListed
	// relWildcard — another application whose wildcard covers the whole host.
	relWildcard
	// relPath — it covers only a path beneath the hostname.
	relPath
)

func relate(app rawApp, hostname string) relation {
	domain := appStr(app, "domain")
	if isWholeHost(domain, hostname) {
		switch servesWholeHost(app, hostname) {
		case hostAmbiguous:
			return relAmbiguous
		case hostWhole:
			return relOwn
		}
		// A bare `domain` over lists that name only a path beneath it gates that
		// path and not the host. A wildcard in those lists still covers it all.
		for _, uri := range append(destinationURIs(app), selfHostedDomains(app)...) {
			if e := parseHostEntry(uri); e.wildcard() && e.whole && e.covers(hostname) {
				return relWildcard
			}
		}
		return relPath
	}
	// A bookmark gates nothing, so it covers nothing: at most it is a tile
	// pointing at a page on the host.
	if appStr(app, "type") == appTypeBookmark {
		if parseHostEntry(domain).host == hostname {
			return relPath
		}
		return relNone
	}
	entries, _ := appEntries(app)
	rel := relNone
	for _, e := range entries {
		switch {
		case !e.covers(hostname):
		case e.whole && !e.wildcard():
			return relListed
		case e.whole:
			rel = relWildcard
		case rel == relNone:
			rel = relPath
		}
	}
	return rel
}

// wantedAudience is the audience a gate shape asks for.
func wantedAudience(shape spinup.AccessShape) Audience {
	if shape == spinup.AccessSelf {
		return AudienceOwner
	}
	return AudienceMembers
}

// isGate reports whether a shape puts a sign-in in front of the hostname.
func isGate(shape spinup.AccessShape) bool {
	return shape == spinup.AccessSelf || shape == spinup.AccessGated
}
