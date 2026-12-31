package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Einlanzerous/purser/internal/connector"
	"github.com/Einlanzerous/purser/internal/invite"
	"github.com/Einlanzerous/purser/internal/store"
	"github.com/Einlanzerous/purser/internal/testdb"
)

func TestPrintDomainRule(t *testing.T) {
	const email = "ada@example.test"
	cases := []struct {
		name          string
		rule, applies bool
		err           error
		want, never   []string
	}{
		{name: "at the domain", rule: true, applies: true,
			want: []string{"members\nemail domain", "mail domain or in Cloudflare", "THIS APPLIES TO THEM"}},
		{name: "elsewhere", rule: true,
			want: []string{"mail domain or in Cloudflare"}, never: []string{"APPLIES"}},
		{name: "unreadable", err: errors.New("403 naming example.test"),
			want: []string{"could not be read"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			printDomainRule(context.Background(), &out, func(context.Context, string) (bool, bool, error) {
				return tc.rule, tc.applies, tc.err
			}, email)
			for _, w := range tc.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("want %q in:\n%s", w, out.String())
				}
			}
			for _, n := range append(tc.never, "example.test") {
				if strings.Contains(out.String(), n) {
					t.Errorf("%q must not appear in:\n%s", n, out.String())
				}
			}
		})
	}
}

func TestPrintDomainRuleSaysNothingWithoutARule(t *testing.T) {
	var out strings.Builder
	printDomainRule(context.Background(), &out, func(context.Context, string) (bool, bool, error) {
		return false, false, nil
	}, "ada@example.test")
	if out.Len() != 0 {
		t.Fatalf("printed:\n%s", out.String())
	}
}

// An unreadable policy changes what offboard says and nothing else.
func TestOffboardGoesAheadWhenThePolicyCannotBeRead(t *testing.T) {
	ctx := context.Background()
	pool, err := store.Connect(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	svc := invite.New(store.New(pool), connector.NewRegistry(), nil)
	if _, err := svc.AddPerson(ctx, invite.AddPersonRequest{Name: "Ada", Email: "ada@example.test"}); err != nil {
		t.Fatal(err)
	}
	reads := 0
	a := &app{svc: svc, domainRule: func(context.Context, string) (bool, bool, error) {
		reads++
		return false, false, errors.New("no")
	}}
	for _, apply := range []bool{false, true} {
		if code := offboard(ctx, a, invite.OffboardRequest{Email: "ada@example.test", Apply: apply}); code != 0 {
			t.Fatalf("apply=%v: exit %d", apply, code)
		}
	}
	if reads != 2 {
		t.Fatalf("%d reads, want one for the preview and one for the result", reads)
	}
}
