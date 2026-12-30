package apitoken

import (
	"strings"
	"testing"

	"github.com/Einlanzerous/purser/internal/model"
)

// The stored form is pinned to a digest computed outside this codebase:
//
//	{ printf 'prsrread_'; printf 'A%.0s' $(seq 43); } | sha256sum
func TestHash_KnownAnswer(t *testing.T) {
	const wantHex = "f2233512b5e71fafc83f98807575bf1db1016c9dd7ecea86caca9d37af7441b9"
	in := Prefix(model.ScopeRead) + strings.Repeat("A", 43)
	if got := Hash(in); got != wantHex {
		t.Errorf("Hash = %s, want %s", got, wantHex)
	}
}

func TestGenerate(t *testing.T) {
	seen := map[string]bool{}
	for _, scope := range model.TokenScopes {
		for range 3 {
			got, err := Generate(scope)
			if err != nil {
				t.Fatal(err)
			}
			rest, ok := strings.CutPrefix(got, "prsr"+string(scope)+"_")
			// 32 bytes in unpadded base64.
			if !ok || len(rest) != 43 {
				t.Errorf("%s: wrong shape (length %d)", scope, len(got))
			}
			if seen[got] {
				t.Errorf("%s: repeated value", scope)
			}
			seen[got] = true
		}
	}
	if _, err := Generate("admin"); err == nil {
		t.Error("an unknown scope was accepted")
	}
}

func TestValidateName(t *testing.T) {
	for _, ok := range []string{"a", "n8n-flow", strings.Repeat("a", 32)} {
		if err := ValidateName(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "Ada", "a b", "a_b", strings.Repeat("a", 33), "a\n",
		model.ActorCLI, model.ActorLegacy, model.ActorUnauthenticated} {
		if err := ValidateName(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
