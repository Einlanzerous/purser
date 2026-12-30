package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Einlanzerous/purser/internal/apitoken"
	"github.com/Einlanzerous/purser/internal/model"
	"github.com/Einlanzerous/purser/internal/store"
	"github.com/Einlanzerous/purser/internal/testdb"
)

func TestParseTokenCommand(t *testing.T) {
	want := tokenCommand{verb: "issue", name: "n8n", scope: model.ScopeInvite, show: true}
	for _, args := range [][]string{
		{"issue", "n8n", "--scope", "invite", "--show"},
		{"issue", "--scope=invite", "--show", "n8n"},
		{"issue", "--scope", "invite", "n8n", "--show"},
	} {
		if got, err := parseTokenCommand(args); err != nil || got != want {
			t.Errorf("%v: %+v, %v", args, got, err)
		}
	}
	for _, args := range [][]string{
		{}, {"mint"}, {"issue"}, {"issue", "n8n"}, {"issue", "n8n", "--scope", "admin"},
		{"issue", "cli", "--scope", "read"}, {"issue", "Bad", "--scope", "read"},
		{"issue", "a", "b", "--scope", "read"}, {"list", "x"}, {"revoke", "n8n"},
		{"revoke", "n8n", "--scope", "read", "--show"},
	} {
		if _, err := parseTokenCommand(args); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
}

type memTokens struct {
	hashes []string
	list   []model.APIToken
	err    error
}

func (m *memTokens) InsertAPIToken(_ context.Context, _ string, _ model.TokenScope, h string) error {
	m.hashes = append(m.hashes, h)
	return m.err
}
func (m *memTokens) RevokeAPIToken(context.Context, string, model.TokenScope) error { return m.err }
func (m *memTokens) ListAPITokens(context.Context) ([]model.APIToken, error)        { return m.list, m.err }

func TestTokenIssue_StdoutIsTheTokenAlone(t *testing.T) {
	st := &memTokens{}
	var out, errOut bytes.Buffer
	c := tokenCommand{verb: "issue", name: "n8n", scope: model.ScopeEdge}
	if err := c.run(context.Background(), st, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	value := strings.TrimSuffix(out.String(), "\n")
	if !strings.HasPrefix(value, "prsredge_") || strings.ContainsAny(value, " \n") {
		t.Errorf("stdout is not one token")
	}
	if len(st.hashes) != 1 || st.hashes[0] != apitoken.Hash(value) {
		t.Error("what was stored is not the hash of what was printed")
	}
	if strings.Contains(errOut.String(), value) || strings.Contains(errOut.String(), st.hashes[0]) {
		t.Error("stderr carries the token or its hash")
	}

	st = &memTokens{err: store.ErrTokenExists}
	out.Reset()
	if err := c.run(context.Background(), st, &out, &errOut); err == nil || out.Len() != 0 {
		t.Errorf("a refused issue: err %v, %d bytes printed", err, out.Len())
	}
}

func TestTokenList_PrintsNoHash(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	st := &memTokens{list: []model.APIToken{
		{Name: "n8n", Scope: model.ScopeInvite, CreatedAt: now},
		{Name: "old", Scope: model.ScopeRead, CreatedAt: now, RevokedAt: &now},
	}}
	var out bytes.Buffer
	if err := (tokenCommand{verb: "list"}).run(context.Background(), st, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	// model.APIToken has no hash field; this pins the columns.
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 || strings.Join(strings.Fields(lines[0]), " ") != "NAME SCOPE CREATED REVOKED" {
		t.Errorf("got:\n%s", out.String())
	}
}

// TestMain lets a test run the real command: with PURSER_TEST_RUN_MAIN set the
// test binary is purser.
func TestMain(m *testing.M) {
	if os.Getenv("PURSER_TEST_RUN_MAIN") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// purser runs the command with only the environment given, so nothing from the
// host's configures it.
func purser(t *testing.T, stdout io.Writer, env []string, args ...string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append([]string{"PURSER_TEST_RUN_MAIN=1", "PURSER_ADDR=127.0.0.1:0"}, env...)
	var errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = stdout, &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), errOut.String()
	}
	if err != nil {
		t.Fatal(err)
	}
	return 0, errOut.String()
}

// /dev/null is a character device, as a terminal is. The refusal comes before
// the database is reached, so this needs none.
func TestTokenIssue_RefusesATerminalWithoutShow(t *testing.T) {
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	code, errOut := purser(t, null, nil, "token", "issue", "n8n", "--scope", "read")
	if code != 2 || !strings.Contains(errOut, "--show") {
		t.Errorf("exit %d: %s", code, errOut)
	}
}

func TestServe_RefusesToStartWithNothingToAuthenticate(t *testing.T) {
	dsn := "PURSER_DATABASE_URL=" + testdb.New(t)
	for name, env := range map[string][]string{
		"unset":    nil,
		"blank":    {"PURSER_API_TOKEN=   ", "PURSER_ALLOW_NO_TOKEN="},
		"not true": {"PURSER_ALLOW_NO_TOKEN=TRUE"},
		"yes":      {"PURSER_ALLOW_NO_TOKEN=yes"},
		"padded":   {"PURSER_ALLOW_NO_TOKEN=true "},
	} {
		code, errOut := purser(t, io.Discard, append([]string{dsn}, env...), "serve")
		if code == 0 || !strings.Contains(errOut, "refusing to start") {
			t.Errorf("%s: exit %d: %s", name, code, errOut)
		}
	}

	// The commands themselves, against a real database.
	var out bytes.Buffer
	code, errOut := purser(t, &out, []string{dsn}, "token", "issue", "n8n", "--scope", "invite")
	value := strings.TrimSpace(out.String())
	if code != 0 || !strings.HasPrefix(value, "prsrinvite_") || strings.Contains(errOut, value) {
		t.Fatalf("issue: exit %d, stderr %s", code, errOut)
	}
	out.Reset()
	if code, errOut := purser(t, &out, []string{dsn}, "token", "list"); code != 0 ||
		!strings.Contains(out.String(), "n8n") || strings.Contains(out.String()+errOut, apitoken.Hash(value)) {
		t.Errorf("list: exit %d\n%s%s", code, out.String(), errOut)
	}
	if code, errOut := purser(t, io.Discard, []string{dsn}, "token", "revoke", "n8n", "--scope", "invite"); code != 0 {
		t.Errorf("revoke: exit %d: %s", code, errOut)
	}
	// All revoked is still nothing to authenticate with.
	if code, errOut := purser(t, io.Discard, []string{dsn}, "serve"); code == 0 || !strings.Contains(errOut, "refusing to start") {
		t.Errorf("all revoked: exit %d: %s", code, errOut)
	}
}
