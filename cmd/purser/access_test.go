package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Einlanzerous/purser/internal/config"
	"github.com/Einlanzerous/purser/internal/connectors/cloudflare"
)

func TestPrintAccess(t *testing.T) {
	l := cloudflare.Listing{
		Locked:   []string{"a.example.com"},
		Policies: []cloudflare.PolicyRef{{ID: "pol-self", Name: "Self-Only"}},
		Admits:   []string{"owner only: members of this Cloudflare account"},
		Apps: []cloudflare.ListedApp{{
			Hostname: "a.example.com", ID: "app-1", AUD: "aud-1", Name: "A", Domain: "a.example.com",
			LogoURL: "https://x.example.com/a.png", UpdatedAt: "2026-01-01T00:00:00Z",
			Audience: cloudflare.AudienceOwner, Locked: true, Policies: []string{"Self-Only"},
			Beside: []cloudflare.CoveringApp{{ID: "app-2", Name: "W", Domain: "*.example.com",
				Audience: cloudflare.AudienceCustom, Reason: "wildcard"}},
		}},
	}
	var out, errOut bytes.Buffer
	if code := printAccess(&out, &errOut, l); code != 0 {
		t.Errorf("exit %d with no problems", code)
	}
	for _, want := range []string{"Self-Only", "CHECKED POLICIES ADMIT\n  owner only: members of this Cloudflare account\n", "owner only — locked", "app-1", "aud-1", "2026-01-01", "a.png", "also covering it", "custom: wildcard"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	l.Problems = []string{"a.example.com is locked, and something is wrong"}
	if code := printAccess(&out, &errOut, l); code != 1 {
		t.Errorf("exit %d with a problem, want 1", code)
	}
	if !strings.Contains(errOut.String(), "something is wrong") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestAccessConfig_CarriesThePolicySettings(t *testing.T) {
	var cfg config.Config
	cfg.Cloudflare.SelfPolicyID, cfg.Cloudflare.MembersPolicyID, cfg.Cloudflare.GroupID = "s", "m", "g"
	cfg.Cloudflare.MembersDomain = "d"
	got := accessConfig(cfg)
	if got.MembersDomain != "d" || got.SelfPolicyID != "s" || got.MembersPolicyID != "m" || got.GroupID != "g" {
		t.Errorf("accessConfig = %+v", got)
	}
}
