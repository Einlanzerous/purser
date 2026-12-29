package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Einlanzerous/purser/internal/invite"
	"github.com/Einlanzerous/purser/internal/model"
)

const reissueUsage = "usage: purser reissue --email EMAIL --to catenary [--deliver copypaste|email]"

// runReissue is `purser reissue`: a fresh enrollment token for somebody who is
// already provisioned (SERV-534), which `invite` skips.
//
//	purser reissue --email ada@example.com --to catenary
//	purser reissue --email ada@example.com --to catenary --deliver email
func runReissue(args []string) {
	fs := flag.NewFlagSet("reissue", flag.ExitOnError)
	var (
		email   = fs.String("email", "", "the person's email (required — the identity key)")
		to      = fs.String("to", "", "the service (required; only catenary can reissue)")
		deliver = fs.String("deliver", "copypaste", "delivery method: copypaste | email")
	)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, reissueUsage)
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "Delivers a fresh enrollment token to a person whose account is already")
		fmt.Fprintln(os.Stderr, "active, so they can enroll a device. It replaces any unused invitation")
		fmt.Fprintln(os.Stderr, "they have. Refuses unless Purser and the service both say the account is")
		fmt.Fprintln(os.Stderr, "active. There is no preview: it acts.")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	requireNoOperands(fs, reissueUsage)

	wanted, err := invite.NormalizeEmail(*email)
	if err == nil && strings.TrimSpace(*to) == "" {
		err = fmt.Errorf("--to is required")
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "purser: %v\n", err)
		fmt.Fprintln(os.Stderr, reissueUsage)
		os.Exit(2)
	}

	ctx := context.Background()
	a, err := setup(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "purser: %v\n", err)
		os.Exit(1)
	}

	res, err := a.svc.Reissue(ctx, invite.ReissueRequest{
		Email:    wanted,
		Service:  strings.TrimSpace(*to),
		Delivery: model.DeliveryMethod(*deliver),
	})
	a.cleanup()
	if err != nil {
		fmt.Fprintf(os.Stderr, "purser: %v\n", err)
		os.Exit(1)
	}
	printReissue(os.Stdout, os.Stderr, res)
}

// printReissue keeps invite's split: stdout is the recipient's message and
// nothing else, stderr is the operator's.
func printReissue(stdout, stderr io.Writer, res *invite.ReissueResult) {
	_, _ = fmt.Fprintf(stderr, "\nNew %s enrollment token for %s <%s> (delivery=%s)\n",
		res.ServiceName, res.Person.Name, res.Person.Email, res.Delivery)
	_, _ = fmt.Fprintln(stderr, "This replaces any unused invitation they had. Devices already enrolled are not touched.")
	if res.Delivered {
		_, _ = fmt.Fprintf(stderr, "\nEmailed to %s.\n", res.Person.Email)
		return
	}
	_, _ = fmt.Fprintln(stderr, "\n--- credential block (stdout) ---")
	_, _ = fmt.Fprintln(stdout, res.CredentialBlock)
}
