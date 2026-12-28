package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Einlanzerous/purser/internal/config"
	"github.com/Einlanzerous/purser/internal/connectors/cloudflare"
	"github.com/Einlanzerous/purser/internal/spinup"
)

const accessUsage = "usage: purser access"

// runAccess is `purser access`: every Access application, who may reach it, and
// whether the owner-only hostnames are still only that (SERV-509). It reads
// Cloudflare and nothing else — no database, so no migration runs — and writes
// nothing.
func runAccess(args []string) {
	fs := flag.NewFlagSet("access", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, accessUsage)
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "Lists every Cloudflare Access application and who may reach it, the")
		fmt.Fprintln(os.Stderr, "reusable policies, and the hostnames in PURSER_OWNER_ONLY_HOSTS. Reads")
		fmt.Fprintln(os.Stderr, "only. Exits non-zero when that list is unset, blank or malformed, or a")
		fmt.Fprintln(os.Stderr, "locked hostname is not fully owner only.")
	}
	_ = fs.Parse(args)
	requireNoOperands(fs, accessUsage)

	cfg := config.Load()
	locks := spinup.ParseLockList(cfg.OwnerOnlyHosts)
	listing, err := cloudflare.NewAccess(accessConfig(cfg)).List(context.Background(), locks)
	if err != nil {
		if lockErr := locks.Err(); lockErr != nil {
			fmt.Fprintf(os.Stderr, "purser: %v\n", lockErr)
		}
		fmt.Fprintf(os.Stderr, "purser: %v\n", err)
		os.Exit(1)
	}
	os.Exit(printAccess(os.Stdout, os.Stderr, listing))
}

// printAccess writes the listing and returns the exit code. One block per
// application, in a stable order, so two runs can be compared as text.
func printAccess(out, errOut io.Writer, l cloudflare.Listing) int {
	fmt.Fprintln(out, "REUSABLE POLICIES")
	for _, p := range l.Policies {
		fmt.Fprintf(out, "  %s  %s\n", p.ID, p.Name)
	}
	fmt.Fprintln(out, "\nCHECKED POLICIES ADMIT")
	if len(l.Admits) == 0 {
		fmt.Fprintf(out, "  %s\n", dash)
	}
	for _, a := range l.Admits {
		fmt.Fprintf(out, "  %s\n", a)
	}
	fmt.Fprintf(out, "\nLOCKED TO OWNER ONLY: %s\n", orDash(strings.Join(l.Locked, ", ")))
	fmt.Fprintln(out, "\nAPPLICATIONS")
	for _, a := range l.Apps {
		head := fmt.Sprintf("%s — %s", orDash(a.Hostname), describeAudience(a.Audience, a.Reason))
		if a.Locked {
			head += " — locked"
		}
		fmt.Fprintf(out, "\n%s\n", head)
		fmt.Fprintf(out, "  name:     %s\n", orDash(a.Name))
		fmt.Fprintf(out, "  domain:   %s\n", orDash(a.Domain))
		fmt.Fprintf(out, "  policies: %s\n", orDash(strings.Join(a.Policies, ", ")))
		fmt.Fprintf(out, "  id:       %s\n", orDash(a.ID))
		fmt.Fprintf(out, "  aud:      %s\n", orDash(a.AUD))
		fmt.Fprintf(out, "  changed:  %s\n", orDash(a.UpdatedAt))
		fmt.Fprintf(out, "  logo:     %s\n", orDash(a.LogoURL))
		for _, c := range a.Beside {
			fmt.Fprintf(out, "  also covering it: %q (%s) → %s — %s\n", c.Name, c.ID, c.Domain, describeAudience(c.Audience, c.Reason))
		}
	}
	for _, n := range l.Notes {
		fmt.Fprintf(errOut, "note: %s\n", n)
	}
	for _, p := range l.Problems {
		fmt.Fprintf(errOut, "! %s\n", p)
	}
	if len(l.Problems) > 0 {
		return 1
	}
	return 0
}

func describeAudience(a cloudflare.Audience, reason string) string {
	if reason == "" {
		return string(a)
	}
	return fmt.Sprintf("%s: %s", a, reason)
}
