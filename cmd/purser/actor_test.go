package main

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Einlanzerous/purser/internal/testdb"
)

// Rows made by the command line carry cli (SERV-551). The invite is run for
// real, against a connector with no credential, so it contacts nothing.
func TestCLIInviteIsRecordedAsCLI(t *testing.T) {
	dsn := testdb.New(t)
	code, errOut := purser(t, io.Discard, []string{"PURSER_DATABASE_URL=" + dsn},
		"invite", "--name", "Ada", "--email", "ada@example.com", "--to", "cloudflare")
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var actor string
	if err := conn.QueryRow(ctx, `SELECT created_by FROM invite`).Scan(&actor); err != nil {
		t.Fatalf("exit %d: %v\n%s", code, err, errOut)
	}
	if actor != "cli" {
		t.Errorf("created_by = %q, want cli", actor)
	}
}

// The two commands that write edge rows name cli on their requests. Neither can
// be run to a write here without a Cloudflare account.
func TestCLISpinupRequestsNameCLI(t *testing.T) {
	for _, file := range []string{"provision.go", "teardown.go"} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(strings.Fields(string(src)), " "), "Actor: model.ActorCLI") {
			t.Errorf("%s does not set the actor", file)
		}
	}
}
