package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Einlanzerous/purser/internal/invite"
	"github.com/Einlanzerous/purser/internal/model"
)

// stdout is the recipient's block alone; the operator is told on stderr that an
// unused invitation is gone.
func TestPrintReissue(t *testing.T) {
	person := model.Person{Name: "Ada", Email: "ada@example.com"}
	for _, delivered := range []bool{false, true} {
		res := &invite.ReissueResult{Person: person, ServiceName: "Catenary", Delivered: delivered}
		if !delivered {
			res.CredentialBlock = "BLOCK"
		}
		var out, errOut bytes.Buffer
		printReissue(&out, &errOut, res)
		if !strings.Contains(errOut.String(), "replaces any unused invitation") {
			t.Errorf("delivered=%v: stderr lacks the replacement notice: %s", delivered, errOut.String())
		}
		want := "BLOCK\n"
		if delivered {
			want = ""
		}
		if out.String() != want {
			t.Errorf("delivered=%v: stdout = %q, want %q", delivered, out.String(), want)
		}
	}
}
