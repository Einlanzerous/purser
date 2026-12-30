package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Einlanzerous/purser/internal/model"
)

// Criterion 6: the admin preset is for the CLI. It is refused before a person
// or invite row is written.
func TestInvite_AdminRoleIsRefused(t *testing.T) {
	old := mint(t, model.ScopeRead)
	r := newRig(t, func(a *Auth) { a.LegacyToken = old })
	open := newRig(t, func(a *Auth) { a.AllowNoToken = true })
	open.tokens.rows = nil

	for _, role := range []string{"admin", "Admin", "ADMIN", "aDmIn", " admin", "owner"} {
		body := inviteBody("ada@example.com")
		body["role"] = role
		for name, tc := range map[string]struct {
			rig    *rig
			bearer string
		}{"named": {r, r.values[model.ScopeInvite]}, "old": {r, old}, "open": {open, ""}} {
			code, out := tc.rig.do(t, "POST", "/v1/invites", tc.bearer, body)
			if code != http.StatusBadRequest || !strings.Contains(out, "role") {
				t.Errorf("%s, role %q: %d %s", name, role, code, out)
			}
			if tc.rig.invites.calls != 0 || tc.rig.conn.count() != 0 {
				t.Fatalf("%s, role %q: something was written or called", name, role)
			}
		}
	}
	for i, role := range []string{"", "member", "Member"} {
		body := inviteBody(string(rune('a'+i)) + "@example.com")
		body["role"] = role
		if code, out := r.do(t, "POST", "/v1/invites", r.values[model.ScopeInvite], body); code != 200 {
			t.Errorf("role %q: %d %s", role, code, out)
		}
	}
}

// Criterion 7: an API invite onboards new people only.
func TestInvite_AnAlreadyRecordedEmailIsRefused(t *testing.T) {
	r := newRig(t, nil)
	bearer := r.values[model.ScopeInvite]
	if code, out := r.do(t, "POST", "/v1/invites", bearer, inviteBody("ada@example.com")); code != 200 {
		t.Fatalf("first invite: %d %s", code, out)
	}
	for _, in := range r.conn.inputs {
		if !in.NewOnly {
			t.Error("the connector was not told to refuse an existing account")
		}
	}
	invites, calls := len(r.invites.invites), r.conn.count()

	code, out := r.do(t, "POST", "/v1/invites", bearer, inviteBody("Ada@Example.com"))
	if code != http.StatusConflict || !strings.Contains(out, "purser invite") {
		t.Errorf("second invite: %d %s, want 409 naming the CLI", code, out)
	}
	if len(r.invites.invites) != invites || r.conn.count() != calls {
		t.Errorf("the refused invite wrote a row or called a connector")
	}
}

// The invite status says who made it, and null for one from before that was
// recorded.
func TestGetInvite_CreatedBy(t *testing.T) {
	r := newRig(t, nil)
	old := model.Invite{ID: uuid.New(), PersonID: uuid.New()}
	r.invites.invites[old.ID] = old
	code, out := r.do(t, "POST", "/v1/invites", r.values[model.ScopeInvite], inviteBody("ada@example.com"))
	if code != 200 {
		t.Fatalf("%d %s", code, out)
	}
	var made struct {
		InviteID string `json:"invite_id"`
	}
	if err := json.Unmarshal([]byte(out), &made); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]any{made.InviteID: "t-invite", old.ID.String(): nil} {
		code, out := r.do(t, "GET", "/v1/invites/"+id, r.values[model.ScopeRead], nil)
		var got map[string]any
		if err := json.Unmarshal([]byte(out), &got); err != nil || code != 200 {
			t.Fatalf("%d %s: %v", code, out, err)
		}
		if v, present := got["created_by"]; !present || v != want {
			t.Errorf("created_by = %v (present %v), want %v", v, present, want)
		}
	}
}
