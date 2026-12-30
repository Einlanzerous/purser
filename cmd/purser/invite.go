package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/Einlanzerous/purser/internal/connector"
	"github.com/Einlanzerous/purser/internal/invite"
	"github.com/Einlanzerous/purser/internal/model"
)

// runInvite is the `purser invite` subcommand: provision one person into one or
// more services and print (or email) the credential block.
//
//	purser invite --name "Ada Lovelace" --email ada@example.com \
//	    --to switchyard,cloudflare --role member --deliver copypaste
func runInvite(args []string) {
	fs := flag.NewFlagSet("invite", flag.ExitOnError)
	var (
		name     = fs.String("name", "", "person's display name (required)")
		email    = fs.String("email", "", "person's email (required — the identity key)")
		to       = fs.String("to", "", "comma-separated services, e.g. switchyard,cloudflare")
		bundle   = fs.String("bundle", "", "named onboarding bundle to grant, e.g. media | all (see PURSER_BUNDLE_*)")
		role     = fs.String("role", "member", "preset: member | admin (shortcut for --instance-role + --scopes)")
		instRole = fs.String("instance-role", "", "Switchyard instance role: member | owner (overrides --role)")
		scopes   = fs.String("scopes", "", "explicit token scopes, comma-separated (overrides --role's default)")
		projects = fs.String("projects", "", "project memberships, e.g. '*:viewer,IDEA:editor' ('*' = all projects)")
		deliver  = fs.String("deliver", "copypaste", "delivery method: copypaste | email")
	)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: purser invite --name NAME --email EMAIL [--to svc1,svc2] [--bundle NAME]")
		fmt.Fprintln(os.Stderr, "       [--role member|admin] [--instance-role member|owner] [--scopes a,b,c]")
		fmt.Fprintln(os.Stderr, "       [--projects '*:viewer,IDEA:editor'] [--deliver copypaste|email]")
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "With neither --to nor --bundle, the default bundle is granted")
		fmt.Fprintln(os.Stderr, "(PURSER_DEFAULT_BUNDLE). Passing both takes the union.")
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "--email is required whichever delivery is used: it is the person's")
		fmt.Fprintln(os.Stderr, "identity key, and what makes re-running this invite idempotent.")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)

	services := splitServices(*to)
	// --to and --bundle are both optional: an invite with neither falls back to
	// the default bundle, which is the common "welcome to the family" path.
	//
	if strings.TrimSpace(*name) == "" {
		fs.Usage()
		os.Exit(2)
	}
	// --email is not optional, on any delivery method (PRSR-23). Without one
	// there is nothing for the person row to collide with, so each run recorded a
	// new person — and with it a new idempotency key, which turned every re-run
	// into a fresh round of provisioning.
	//
	// NormalizeEmail owns both halves of the rule, absent and malformed, and says
	// which — so there is no second copy of "is this an identity key?" here, and
	// the operator gets the reason rather than another dump of the flag list.
	// Checked before setup(), so the mistake costs an exit 2 rather than a
	// database connect; Validate checks it again for every other caller.
	if _, err := invite.NormalizeEmail(*email); err != nil {
		fmt.Fprintf(os.Stderr, "purser: %v\n", err)
		fmt.Fprintln(os.Stderr, "usage: purser invite --name NAME --email EMAIL [--to svc1,svc2] [--bundle NAME]")
		os.Exit(2)
	}

	ctx := context.Background()
	a, err := setup(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "purser: %v\n", err)
		os.Exit(1)
	}
	defer a.cleanup()

	res, err := a.svc.Run(ctx, invite.Request{
		Actor:        model.ActorCLI,
		Name:         *name,
		Email:        *email,
		Services:     services,
		Bundle:       *bundle,
		Role:         *role,
		InstanceRole: *instRole,
		Scopes:       splitCSV(*scopes),
		Projects:     parseProjects(*projects),
		Delivery:     model.DeliveryMethod(*deliver),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "purser: %v\n", err)
		// Nothing was provisioned and nothing was sent, so this is a re-runnable
		// mistake rather than a failure — exit 2 like the other usage errors.
		if errors.Is(err, invite.ErrNameConflictOnEmail) {
			os.Exit(2)
		}
		os.Exit(1)
	}

	printResult(res)
}

func splitServices(csv string) []string { return splitCSV(csv) }

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseProjects parses "*:viewer,IDEA:editor" into project grants, sharing the
// parser with bundle definitions so a spec means the same thing in both places.
// A malformed entry is fatal rather than skipped: silently dropping it would
// provision the person at the wrong access level, which is worse than a retry.
func parseProjects(s string) []connector.ProjectGrant {
	grants, err := invite.ParseProjectGrants(s)
	if err != nil {
		fmt.Fprintf(os.Stderr, "purser: --projects: %v\n", err)
		os.Exit(2)
	}
	return grants
}

// printResult writes a human summary to stderr and the credential block to
// stdout, so `purser invite … | pbcopy` (or piping to a file) captures exactly
// the copy-pasteable block.
//
// The failure list stays on stderr, where the per-outcome loop below already
// renders it with each connector's error — so res.OperatorNote is not printed a
// second time. That split is what PRSR-19 is about: stdout is the recipient's
// message and nothing else, stderr is the operator's.
func printResult(res *invite.Result) {
	bundleNote := ""
	if res.Bundle != "" {
		bundleNote = fmt.Sprintf(" bundle=%s", res.Bundle)
	}
	fmt.Fprintf(os.Stderr, "\ninvite %s for %s (delivery=%s%s)\n", res.InviteID, res.Person.Name, res.Delivery, bundleNote)

	// Loud, and above the per-service lines: the operator asked for one person
	// by name and got a different one, so this changes what the whole run means.
	if c := res.NameConflict; c != nil {
		fmt.Fprintf(os.Stderr, "  ! %s is recorded as %q, not %q — kept the recorded name\n", c.Email, c.Stored, c.Requested)
		fmt.Fprintf(os.Stderr, "    to change it: purser person add --email %s --name %q --rename\n", c.Email, c.Requested)
	}
	for _, o := range res.Outcomes {
		fmt.Fprintf(os.Stderr, "  %s %-24s %s", statusMark(o.Status), o.DisplayName, o.Status)
		if o.Error != "" {
			fmt.Fprintf(os.Stderr, " — %s", o.Error)
		}
		fmt.Fprintln(os.Stderr)
	}

	if res.Delivery == model.DeliverEmail {
		if res.Delivered {
			fmt.Fprintf(os.Stderr, "\nCredential block emailed to %s.\n", res.Person.Email)
		} else {
			// Not sending is deliberate when nothing succeeded, but it must never
			// be silent — the operator would otherwise assume the invite landed.
			fmt.Fprintf(os.Stderr, "\nNothing emailed to %s — no service provisioned successfully.\n", res.Person.Email)
			fmt.Fprintln(os.Stderr, retryAdvice(res.Outcomes))
		}
		return
	}

	fmt.Fprintln(os.Stderr, "\n--- credential block (stdout) ---")
	fmt.Println(res.CredentialBlock)
}

// retryAdvice says what actually stands between this invite and a working one.
//
// An invite can provision nothing without anything having *failed*: every
// service unavailable means nothing broke and nothing above needs fixing, so
// telling the operator to fix the failures sends them hunting for a breakage
// that isn't there. This is the operator's primary surface, and it was the last
// place still calling every non-success a failure (PRSR-21).
func retryAdvice(outcomes []invite.ServiceOutcome) string {
	var failed, unavailable bool
	for _, o := range outcomes {
		switch o.Status {
		case model.TaskSucceeded, model.TaskSkipped:
		case model.TaskUnavailable:
			unavailable = true
		default:
			failed = true
		}
	}
	switch {
	case failed && unavailable:
		return "Re-run once the failures are fixed and the unavailable connectors are configured; it retries only what didn't provision."
	case unavailable:
		return "Nothing failed — those connectors aren't configured yet. Re-run once they are; it retries only what didn't provision."
	default:
		return "Re-run the same invite once the failures above are fixed; it retries only what failed."
	}
}

func statusMark(status model.TaskStatus) string {
	switch status {
	case model.TaskSucceeded:
		return "✓"
	case model.TaskSkipped:
		return "•"
	case model.TaskUnavailable:
		return "…"
	default:
		return "✗"
	}
}
