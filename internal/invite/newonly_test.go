package invite

import (
	"context"
	"errors"
	"testing"

	"github.com/Einlanzerous/purser/internal/connector"
	"github.com/Einlanzerous/purser/internal/model"
)

func TestRun_NewOnly(t *testing.T) {
	st := newFakeStore()
	sw := &fakeConn{key: "switchyard", display: "Switchyard", fail: connector.ErrAccountExists}
	reg := connector.NewRegistry(sw)
	svc := New(seededStore(t, st, reg), reg, nil)
	req := Request{Actor: "n8n", NewOnly: true, Name: "Ada", Email: "ada@example.com", Services: []string{"switchyard"}}

	res, err := svc.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !sw.lastInput().NewOnly {
		t.Error("the connector was not told")
	}
	if got := outcome(res, "switchyard").Status; got != model.TaskFailed {
		t.Errorf("status %s, want failed", got)
	}
	if len(st.accounts) != 0 {
		t.Error("an account was recorded for one that already existed upstream")
	}

	if _, err := svc.Run(context.Background(), req); !errors.Is(err, ErrPersonExists) {
		t.Errorf("a recorded person: %v", err)
	}
	if sw.callCount() != 1 {
		t.Errorf("%d connector calls, want 1", sw.callCount())
	}
}

func TestRun_NeedsAnActor(t *testing.T) {
	st := newFakeStore()
	sw := &fakeConn{key: "switchyard", display: "Switchyard"}
	reg := connector.NewRegistry(sw)
	svc := New(seededStore(t, st, reg), reg, nil)
	_, err := svc.Run(context.Background(), Request{Name: "Ada", Email: "ada@example.com", Services: []string{"switchyard"}})
	if err == nil || st.personCount() != 0 || sw.callCount() != 0 {
		t.Errorf("err %v, people %d, calls %d", err, st.personCount(), sw.callCount())
	}
}
