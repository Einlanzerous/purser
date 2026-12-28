package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Einlanzerous/purser/internal/config"
	"github.com/Einlanzerous/purser/internal/connectors/cloudflare"
	"github.com/Einlanzerous/purser/internal/spinup"
	"github.com/Einlanzerous/purser/internal/store"
)

const setAccessUsage = "usage: purser set-access --to self|members --hostname HOST [--hostname HOST ...] [--apply]"

// hostList collects a repeated --hostname.
type hostList []string

func (h *hostList) String() string     { return strings.Join(*h, ",") }
func (h *hostList) Set(v string) error { *h = append(*h, v); return nil }

// runSetAccess is `purser set-access`: open an application to members, or close
// it to the owner (SERV-510). It previews unless --apply. It records nothing:
// the database is read only for people's names.
func runSetAccess(args []string) {
	fs := flag.NewFlagSet("set-access", flag.ExitOnError)
	var hosts hostList
	var (
		to    = fs.String("to", "", "who may reach the applications: self (the owner) or members (required)")
		apply = fs.Bool("apply", false, "make the change; without it this is a preview")
	)
	fs.Var(&hosts, "hostname", "a hostname to change; repeat for several (required)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, setAccessUsage)
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "Opens existing Access applications to members, or closes them to the")
		fmt.Fprintln(os.Stderr, "owner. Previews by default, naming who gains or loses access; --apply to")
		fmt.Fprintln(os.Stderr, "act. Closing also signs everyone out of each application, the owner")
		fmt.Fprintln(os.Stderr, "included. A hostname in PURSER_OWNER_ONLY_HOSTS cannot be opened.")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	requireNoOperands(fs, setAccessUsage)

	audience, err := parseAudienceFlag(*to)
	if err == nil && len(hosts) == 0 {
		err = fmt.Errorf("--hostname is required")
	}
	for _, h := range hosts {
		if err == nil {
			_, err = spinup.Hostname(h)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "purser: %v\n%s\n", err, setAccessUsage)
		os.Exit(2)
	}

	cfg := config.Load()
	req := cloudflare.AccessRequest{To: audience, Hosts: hosts, Locks: spinup.ParseLockList(cfg.OwnerOnlyHosts)}
	os.Exit(setAccess(context.Background(), cloudflare.NewAccess(accessConfig(cfg)), req, *apply,
		recordedNames(cfg.DatabaseURL), os.Stdout, os.Stderr))
}

func parseAudienceFlag(to string) (cloudflare.Audience, error) {
	switch to {
	case string(spinup.AccessSelf):
		return cloudflare.AudienceOwner, nil
	case "members":
		return cloudflare.AudienceMembers, nil
	case "":
		return "", fmt.Errorf("--to is required: self or members")
	}
	return "", fmt.Errorf("--to %q is neither self nor members", to)
}

// namer returns Purser's recorded name for each address it knows.
type namer func(ctx context.Context) (map[string]string, error)

// recordedNames reads the person table. It runs no migration: a preview writes
// nothing anywhere.
func recordedNames(dsn string) namer {
	return func(ctx context.Context) (map[string]string, error) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		pool, err := store.Connect(ctx, dsn)
		if err != nil {
			return nil, err
		}
		defer pool.Close()
		people, err := store.New(pool).ListPeople(ctx)
		if err != nil {
			return nil, err
		}
		out := map[string]string{}
		for _, p := range people {
			if p.Email != "" {
				out[strings.ToLower(p.Email)] = p.Name
			}
		}
		return out, nil
	}
}

// accessChanger is what set-access needs of the Access provisioner.
type accessChanger interface {
	PlanAccess(context.Context, cloudflare.AccessRequest) (cloudflare.AccessPlan, error)
	SetAccess(context.Context, cloudflare.AccessPlan) []cloudflare.AccessResult
}

// setAccess prints the plan, applies it when asked, and returns the exit code.
func setAccess(ctx context.Context, p accessChanger, req cloudflare.AccessRequest, apply bool, lookup namer, out, errOut io.Writer) int {
	plan, err := p.PlanAccess(ctx, req)
	if err != nil {
		fmt.Fprintf(errOut, "purser: %v\nNothing changed.\n", err)
		return 1
	}
	names := map[string]string{}
	if needsNames(plan) {
		if found, err := lookup(ctx); err != nil {
			fmt.Fprintf(errOut, "note: Purser's records could not be read, so people are listed by address: %v\n", err)
		} else {
			names = found
		}
	}
	printAccessPlan(out, errOut, plan, names)

	if plan.Refused() {
		fmt.Fprintln(errOut, "Nothing changed: a hostname was refused, so none is changed.")
		return 1
	}
	if !apply {
		fmt.Fprintln(out, "Nothing changed; add --apply.")
		return 0
	}
	return printAccessResults(out, errOut, plan.To, p.SetAccess(ctx, plan))
}

func needsNames(plan cloudflare.AccessPlan) bool {
	for _, t := range plan.Targets {
		if len(t.Gain)+len(t.Lose) > 0 {
			return true
		}
	}
	return false
}

func printAccessPlan(out, errOut io.Writer, plan cloudflare.AccessPlan, names map[string]string) {
	w := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "HOSTNAME\tNOW\tAFTER\tCHANGE")
	for _, t := range plan.Targets {
		now, after, change := orDash(string(t.Now)), string(plan.To), ""
		switch {
		case t.Refused != nil:
			after, change = dash, "refused"
		case t.Now == plan.To:
			change = "none"
		case t.Unlisted != "":
			change = "who gains or loses access could not be listed"
		default:
			change = peopleChange(t, names, plan.OwnerIsAccount)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", t.Hostname, now, after, change)
	}
	_ = w.Flush()

	for _, t := range plan.Targets {
		for _, c := range t.Beside {
			fmt.Fprintf(out, "also covering %s, and not changed by this: %q (%s) → %s — %s\n",
				t.Hostname, c.Name, c.ID, c.Domain, describeAudience(c.Audience, c.Reason))
		}
		if t.Unlisted != "" {
			fmt.Fprintf(errOut, "note: %s: %s\n", t.Hostname, t.Unlisted)
		}
		if t.Refused != nil {
			fmt.Fprintf(errOut, "! %s: %v\n", t.Hostname, t.Refused)
		}
	}
	if plan.Refused() {
		return
	}
	printUnnamedChanges(out, plan)
	if plan.To == cloudflare.AudienceMembers {
		fmt.Fprintln(out, "Anyone invited later gets in too.")
		fmt.Fprintln(out, "An app can also keep its own list of who may sign in (Alembic does), which this does not change.")
	} else {
		fmt.Fprintln(out, "--apply also signs everyone out of each app named, the owner included.")
	}
}

// printUnnamedChanges says who gains or loses access without being in the table:
// the members email domain, and the Cloudflare account's members when they are
// who the owner-only policy admits (SERV-519).
func printUnnamedChanges(out io.Writer, plan cloudflare.AccessPlan) {
	var changing, domain []string
	for _, t := range plan.Targets {
		if t.Now != plan.To {
			changing = append(changing, t.Hostname)
		}
		if t.DomainMoves {
			domain = append(domain, t.Hostname)
		}
	}
	if len(changing) == 0 {
		return
	}
	// Named only when it is not true of every hostname in the table.
	at := func(hosts []string) string {
		if len(hosts) == len(plan.Targets) {
			return ""
		}
		return " (" + strings.Join(hosts, ", ") + ")"
	}

	if plan.To == cloudflare.AudienceMembers {
		stillIn := "not in the members group"
		if len(domain) > 0 {
			fmt.Fprintf(out, "Anyone with an address at the members email domain gets in too.%s\n", at(domain))
			stillIn = "neither in the members group nor at the members email domain"
		}
		if plan.OwnerIsAccount {
			fmt.Fprintln(out, "The owner is not named here: the owner-only policy lets in members of the Cloudflare account, not an address.")
			fmt.Fprintf(out, "A member of the Cloudflare account, the owner included, who is %s loses access.%s\n", stillIn, at(changing))
		}
		return
	}
	if len(domain) > 0 {
		fmt.Fprintf(out, "Anyone with an address at the members email domain loses access too.%s\n", at(domain))
	}
	if plan.OwnerIsAccount {
		fmt.Fprintln(out, "Members of the Cloudflare account keep access, even if listed here. Any who did not have it gain it.")
	}
}

// peopleChange is the CHANGE column: who gains and who loses, by name.
func peopleChange(t cloudflare.AccessTarget, names map[string]string, ownerIsAccount bool) string {
	var parts []string
	for _, side := range []struct {
		emails []string
		verb   string
	}{{t.Gain, "gain"}, {t.Lose, "lose"}} {
		if len(side.emails) == 0 {
			continue
		}
		who := make([]string, len(side.emails))
		for i, email := range side.emails {
			if who[i] = names[email]; who[i] == "" {
				who[i] = email
			}
		}
		noun, verb := "people", side.verb
		if len(who) == 1 {
			noun, verb = "person", side.verb+"s"
		}
		parts = append(parts, fmt.Sprintf("%d %s %s access: %s", len(who), noun, verb, strings.Join(who, ", ")))
	}
	if len(parts) == 0 && (t.DomainMoves || ownerIsAccount) {
		return "no one who can be named; see below"
	}
	if len(parts) == 0 {
		return "no one gains or loses access"
	}
	return strings.Join(parts, "; ")
}

// printAccessResults says what did and did not change, and exits non-zero unless
// every hostname is what was asked for and, when closing, signed out.
func printAccessResults(out, errOut io.Writer, to cloudflare.Audience, results []cloudflare.AccessResult) int {
	fmt.Fprintln(out, "\nRESULT")
	byStatus := map[cloudflare.ChangeStatus][]string{}
	code := 0
	for _, r := range results {
		host := r.Target.Hostname
		byStatus[r.Status] = append(byStatus[r.Status], host)
		if !r.OK() {
			code = 1
		}
		switch r.Status {
		case cloudflare.Changed:
			fmt.Fprintf(out, "%s: changed, and read back as %s\n", host, to)
		case cloudflare.Unchanged:
			fmt.Fprintf(out, "%s: already %s, nothing written to it\n", host, to)
		default:
			why := "the run stopped before it"
			if r.Err != nil {
				why = r.Err.Error()
			}
			fmt.Fprintf(errOut, "! %s: %s: %s\n", host, strings.ToUpper(string(r.Status)), why)
		}
		if r.Warning != "" {
			fmt.Fprintf(errOut, "! %s: %s\n", host, r.Warning)
		}
		if to != cloudflare.AudienceOwner {
			continue
		}
		switch {
		case r.SignedOut:
			fmt.Fprintf(out, "%s: everyone signed out\n", host)
		case r.SignOutErr != nil:
			length := "its session length"
			if r.Target.SessionDuration != "" {
				length += " (" + r.Target.SessionDuration + ")"
			}
			state := "the app is closed, but"
			if r.Status != cloudflare.Changed && r.Status != cloudflare.Unchanged {
				state = "the app is not confirmed closed, and"
			}
			fmt.Fprintf(errOut, "! %s: SIGN-OUT FAILED: %s old sessions may last up to %s — run it again to retry: %v\n", host, state, length, r.SignOutErr)
		default:
			fmt.Fprintf(errOut, "! %s: not signed out\n", host)
		}
	}
	if len(byStatus[cloudflare.Changed])+len(byStatus[cloudflare.Unchanged]) != len(results) {
		for _, s := range []cloudflare.ChangeStatus{cloudflare.Changed, cloudflare.Unchanged, cloudflare.NotChanged, cloudflare.Unverified, cloudflare.NotAttempted} {
			fmt.Fprintf(errOut, "%s: %s\n", s, orDash(strings.Join(byStatus[s], ", ")))
		}
	}
	return code
}
