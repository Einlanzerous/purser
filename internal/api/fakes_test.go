package api

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/Einlanzerous/purser/internal/connector"
	"github.com/Einlanzerous/purser/internal/model"
	"github.com/Einlanzerous/purser/internal/store"
)

// fakeTokens is the token table.
type fakeTokens struct {
	rows []model.APITokenDigest
	err  error
}

func (f *fakeTokens) APITokenDigests(context.Context) ([]model.APITokenDigest, error) {
	return f.rows, f.err
}

// openAuth is /v1 with no check: no token ever issued, and open mode asked for.
func openAuth() Auth { return Auth{Tokens: &fakeTokens{}, AllowNoToken: true} }

// fakeInvites is the orchestrator's store. It counts every call, so a refused
// request can be shown to have touched nothing.
type fakeInvites struct {
	mu      sync.Mutex
	calls   int
	people  map[string]model.Person
	invites map[uuid.UUID]model.Invite
}

func newFakeInvites() *fakeInvites {
	return &fakeInvites{people: map[string]model.Person{}, invites: map[uuid.UUID]model.Invite{}}
}

func (f *fakeInvites) hit() func() {
	f.mu.Lock()
	f.calls++
	return f.mu.Unlock
}

func (f *fakeInvites) InsertPersonIfAbsent(_ context.Context, name, email string, typ model.PersonType) (model.Person, bool, error) {
	defer f.hit()()
	if _, ok := f.people[email]; ok {
		return model.Person{}, false, nil
	}
	p := model.Person{ID: uuid.New(), Name: name, Email: email, Type: typ}
	f.people[email] = p
	return p, true, nil
}

func (f *fakeInvites) RenamePerson(context.Context, string, string) (model.Person, string, error) {
	return model.Person{}, "", store.ErrNotFound
}

func (f *fakeInvites) PersonByEmail(_ context.Context, email string) (model.Person, error) {
	defer f.hit()()
	return f.people[email], nil
}

func (f *fakeInvites) ServiceByKey(_ context.Context, key string) (model.Service, error) {
	defer f.hit()()
	return model.Service{ID: uuid.New(), Key: key}, nil
}

func (f *fakeInvites) CreateInvite(_ context.Context, actor string, person uuid.UUID, d model.DeliveryMethod, role string) (model.Invite, error) {
	defer f.hit()()
	inv := model.Invite{ID: uuid.New(), PersonID: person, Delivery: d, Role: role, CreatedBy: actor}
	f.invites[inv.ID] = inv
	return inv, nil
}

func (f *fakeInvites) MarkInviteDelivered(context.Context, uuid.UUID) error { return nil }

func (f *fakeInvites) AccountFor(context.Context, uuid.UUID, uuid.UUID) (model.Account, error) {
	return model.Account{}, store.ErrNotFound
}

func (f *fakeInvites) UpsertAccount(_ context.Context, a model.Account) (model.Account, error) {
	defer f.hit()()
	a.ID = uuid.New()
	return a, nil
}

func (f *fakeInvites) EnsureTask(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (model.ProvisionTask, error) {
	return model.ProvisionTask{ID: uuid.New()}, nil
}

func (f *fakeInvites) UpdateTask(context.Context, model.ProvisionTask) error { return nil }

func (f *fakeInvites) InviteWithTasks(_ context.Context, id uuid.UUID) (model.Invite, []model.ProvisionTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	inv, ok := f.invites[id]
	if !ok {
		return model.Invite{}, nil, store.ErrNotFound
	}
	return inv, nil, nil
}

// countConn is a connector that records what it was asked.
type countConn struct {
	mu     sync.Mutex
	inputs []connector.Input
}

func (c *countConn) Key() string         { return "switchyard" }
func (c *countConn) DisplayName() string { return "Switchyard" }
func (c *countConn) Icon() string        { return "" }
func (c *countConn) Provision(_ context.Context, in connector.Input) (connector.Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inputs = append(c.inputs, in)
	return connector.Result{ExternalID: "u-1"}, nil
}
func (c *countConn) Reconcile(context.Context, connector.Input) (connector.ReconcileResult, error) {
	return connector.ReconcileResult{}, nil
}
func (c *countConn) Deprovision(context.Context, connector.Input) error { return nil }

func (c *countConn) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.inputs)
}

// walkGo calls fn with every non-test Go file under root.
func walkGo(root string, fn func(path, src string)) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		fn(path, string(src))
		return nil
	})
}
