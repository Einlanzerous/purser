package cloudflare

// The read behind `purser access` (SERV-509): every application, who may reach
// it, and whether each locked hostname is fully owner only. Reads only.

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/Einlanzerous/purser/internal/spinup"
)

// PolicyRef names a reusable policy.
type PolicyRef struct{ ID, Name string }

// CoveringApp is another application that also covers a listed one's hostname.
type CoveringApp struct {
	ID, Name, Domain string
	Audience         Audience
	Reason           string
}

// ListedApp is one application as `purser access` prints it.
type ListedApp struct {
	// Hostname is the host of the application's `domain`.
	Hostname              string
	ID, AUD, Name, Domain string
	LogoURL, UpdatedAt    string
	Audience              Audience
	Reason                string
	Policies              []string
	Locked                bool
	Beside                []CoveringApp
}

// Listing is the whole answer.
type Listing struct {
	Apps     []ListedApp
	Policies []PolicyRef
	// Admits says, for each shared policy that passed its checks, who it lets in.
	Admits []string
	// Locked are the locked hostnames; empty when the lock list is unusable.
	Locked []string
	// Notes explain why audiences read `unknown`.
	Notes []string
	// Problems is what makes the command exit non-zero.
	Problems []string
}

// List reads every Access application and reusable policy. It writes nothing.
func (p *AccessProvisioner) List(ctx context.Context, locks spinup.LockList) (Listing, error) {
	out := Listing{Locked: locks.Hosts()}
	if err := p.available(spinup.ServiceSpec{}); err != nil {
		return out, err
	}
	apps, err := p.listApps(ctx)
	if err != nil {
		return out, err
	}
	policies, err := p.listPolicies(ctx)
	if err != nil {
		return out, err
	}
	names := map[string]string{}
	for _, pol := range policies {
		out.Policies = append(out.Policies, PolicyRef{ID: appStr(pol, "id"), Name: appStr(pol, "name")})
		names[appStr(pol, "id")] = appStr(pol, "name")
	}
	sort.Slice(out.Policies, func(i, j int) bool { return out.Policies[i].Name < out.Policies[j].Name })

	set, err := p.verifyPolicies(policies)
	if err != nil {
		out.Notes = append(out.Notes, err.Error())
	}
	out.Admits = set.admits()
	for _, missing := range []struct{ name, value string }{
		{selfPolicyVar, p.cfg.SelfPolicyID},
		{membersPolicyVar, p.cfg.MembersPolicyID},
		{groupVar, p.cfg.GroupID},
	} {
		if missing.value == "" {
			out.Notes = append(out.Notes, missing.name+" is not set")
		}
	}
	// Until both shared policies are known and checked, no gate is named owner
	// only or members: a half-configured Purser must not look configured.
	audience := func(app rawApp) (Audience, string) {
		a, why := audienceOf(app, set)
		if !set.complete() && (a == AudienceOwner || a == AudienceMembers) {
			return AudienceUnknown, ""
		}
		return a, why
	}

	for _, app := range apps {
		entry := parseHostEntry(appStr(app, "domain"))
		l := ListedApp{
			Hostname:  entry.host,
			ID:        appStr(app, "id"),
			AUD:       appStr(app, "aud"),
			Name:      appStr(app, "name"),
			Domain:    appStr(app, "domain"),
			LogoURL:   appStr(app, "logo_url"),
			UpdatedAt: appStr(app, "updated_at"),
			Locked:    locks.Locked(entry.host),
		}
		l.Audience, l.Reason = audience(app)
		if list, ok := app["policies"].([]any); ok {
			for _, raw := range list {
				pol, _ := raw.(map[string]any)
				name := mapStr(pol, "name")
				if name == "" {
					name = names[mapStr(pol, "id")]
				}
				if name == "" {
					name = "(unreadable)"
				}
				l.Policies = append(l.Policies, name)
			}
		}
		// Every hostname this application lists, so another one covering any of
		// them is shown.
		entries, _ := appEntries(app)
		for _, other := range apps {
			if appStr(other, "id") == l.ID {
				continue
			}
			for _, e := range entries {
				if relate(other, e.host) == relNone {
					continue
				}
				c := CoveringApp{ID: appStr(other, "id"), Name: appStr(other, "name"), Domain: appStr(other, "domain")}
				c.Audience, c.Reason = audience(other)
				l.Beside = append(l.Beside, c)
				break
			}
		}
		sort.Slice(l.Beside, func(i, j int) bool { return l.Beside[i].ID < l.Beside[j].ID })
		out.Apps = append(out.Apps, l)
	}
	sort.Slice(out.Apps, func(i, j int) bool {
		if out.Apps[i].Hostname != out.Apps[j].Hostname {
			return out.Apps[i].Hostname < out.Apps[j].Hostname
		}
		return out.Apps[i].ID < out.Apps[j].ID
	})

	out.Problems = lockProblems(locks, apps, audience)
	return out, nil
}

// lockProblems reports every way a locked hostname is not fully owner only: its
// own application, everything else that covers it, and having no application at
// all, which is how a typo in the list shows up.
func lockProblems(locks spinup.LockList, apps []rawApp, audience func(rawApp) (Audience, string)) []string {
	if err := locks.Err(); err != nil {
		return []string{err.Error()}
	}
	var out []string
	for _, host := range locks.Hosts() {
		own := false
		for _, app := range apps {
			rel := relate(app, host)
			// A bookmark admits nobody, so one beside the gate is not a way in.
			if rel == relNone || appStr(app, "type") == appTypeBookmark {
				continue
			}
			own = own || rel == relOwn
			if a, why := audience(app); a != AudienceOwner {
				detail := string(a)
				if why != "" {
					detail += ": " + why
				}
				out = append(out, fmt.Sprintf("%s is locked, and %q (%s) → %s is %s",
					host, appStr(app, "name"), appStr(app, "id"), appStr(app, "domain"), strings.TrimSpace(detail)))
			}
		}
		if !own {
			out = append(out, fmt.Sprintf("%s is locked and has no Access application of its own", host))
		}
	}
	return out
}
