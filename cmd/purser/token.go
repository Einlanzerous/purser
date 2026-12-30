package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"text/tabwriter"
	"time"

	"github.com/Einlanzerous/purser/internal/apitoken"
	"github.com/Einlanzerous/purser/internal/config"
	"github.com/Einlanzerous/purser/internal/model"
	"github.com/Einlanzerous/purser/internal/store"
)

const tokenUsage = `usage:
  purser token issue NAME --scope read|invite|edge [--show]   # prints the token once
  purser token list
  purser token revoke NAME --scope read|invite|edge`

// tokenCommand is one parsed `purser token …` invocation.
type tokenCommand struct {
	verb  string
	name  string
	scope model.TokenScope
	show  bool
}

// parseTokenCommand reads the arguments. NAME may come before or after the
// flags, which the flag package alone would not allow.
func parseTokenCommand(args []string) (tokenCommand, error) {
	var c tokenCommand
	if len(args) == 0 {
		return c, errors.New("token: which of issue, list or revoke?")
	}
	c.verb, args = args[0], args[1:]
	fs := flag.NewFlagSet("token "+c.verb, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var scope string
	switch c.verb {
	case "list":
	case "issue":
		fs.BoolVar(&c.show, "show", false, "print the token even to a terminal")
		fs.StringVar(&scope, "scope", "", "read, invite or edge")
	case "revoke":
		fs.StringVar(&scope, "scope", "", "read, invite or edge")
	default:
		return c, fmt.Errorf("token: unknown command %q", c.verb)
	}
	var operands []string
	for {
		if err := fs.Parse(args); err != nil {
			return c, fmt.Errorf("token %s: %w", c.verb, err)
		}
		if fs.NArg() == 0 {
			break
		}
		operands = append(operands, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if c.verb == "list" {
		if len(operands) != 0 {
			return c, errors.New("token list takes no arguments")
		}
		return c, nil
	}
	// Operands are not echoed: a token pasted here by mistake would be.
	if len(operands) != 1 {
		return c, fmt.Errorf("token %s takes exactly one NAME", c.verb)
	}
	c.name, c.scope = operands[0], model.TokenScope(scope)
	if !c.scope.Valid() {
		return c, fmt.Errorf("token %s needs --scope read, invite or edge", c.verb)
	}
	if c.verb == "issue" {
		if err := apitoken.ValidateName(c.name); err != nil {
			return c, err
		}
	}
	return c, nil
}

// tokenStore is what the token commands need. *store.Store satisfies it.
type tokenStore interface {
	InsertAPIToken(ctx context.Context, name string, scope model.TokenScope, sha256Hex string) error
	RevokeAPIToken(ctx context.Context, name string, scope model.TokenScope) error
	ListAPITokens(ctx context.Context) ([]model.APIToken, error)
}

// run carries the command out. `issue` writes the token, and nothing else, to
// stdout.
func (c tokenCommand) run(ctx context.Context, st tokenStore, stdout, stderr io.Writer) error {
	switch c.verb {
	case "issue":
		token, err := apitoken.Generate(c.scope)
		if err != nil {
			return err
		}
		if err := st.InsertAPIToken(ctx, c.name, c.scope, apitoken.Hash(token)); err != nil {
			if errors.Is(err, store.ErrTokenExists) {
				return fmt.Errorf("%q already holds a live %s token; revoke it first", c.name, c.scope)
			}
			return err
		}
		if _, err := fmt.Fprintln(stdout, token); err != nil {
			return fmt.Errorf("the token was recorded but could not be written; revoke %q (%s) and issue again: %w", c.name, c.scope, err)
		}
		fmt.Fprintf(stderr, "purser: issued %s token %q. It is not shown again.\n", c.scope, c.name)
	case "revoke":
		if err := st.RevokeAPIToken(ctx, c.name, c.scope); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("no live %s token by that name", c.scope)
			}
			return err
		}
		fmt.Fprintf(stderr, "purser: revoked the %s token %q; it is refused from the next request.\n", c.scope, c.name)
	case "list":
		tokens, err := st.ListAPITokens(ctx)
		if err != nil {
			return err
		}
		w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "NAME\tSCOPE\tCREATED\tREVOKED")
		for _, t := range tokens {
			revoked := "—"
			if t.RevokedAt != nil {
				revoked = t.RevokedAt.UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", t.Name, t.Scope, t.CreatedAt.UTC().Format(time.RFC3339), revoked)
		}
		return w.Flush()
	}
	return nil
}

// isTerminal reports whether f is a terminal, or another character device.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// runToken connects, migrates and runs one token command. It builds no
// connectors, so it works on a host where only the database is up.
func runToken(args []string) {
	c, err := parseTokenCommand(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "purser: %v\n%s\n", err, tokenUsage)
		os.Exit(2)
	}
	// Refused before anything is minted or recorded.
	if c.verb == "issue" && !c.show && isTerminal(os.Stdout) {
		fmt.Fprintln(os.Stderr, "purser: stdout is a terminal. Pipe the token into the secret store, or pass --show to print it.")
		os.Exit(2)
	}
	ctx := context.Background()
	pool, err := store.ConnectWithRetry(ctx, config.Load().DatabaseURL, 60*time.Second)
	if err != nil {
		log.Fatalf("connect database: %v", err)
	}
	defer pool.Close()
	if err := store.Migrate(ctx, pool); err != nil {
		log.Fatalf("migrate: %v", err)
	}
	if err := c.run(ctx, store.New(pool), os.Stdout, os.Stderr); err != nil {
		log.Fatal(err)
	}
}
