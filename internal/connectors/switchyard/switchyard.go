// Package switchyard is Purser's connector for Switchyard (the self-hosted
// Jira replacement). Provisioning a person means: create a Switchyard user with
// their email set (the SSO join key — Switchyard's Cloudflare Access SSO maps
// the CF-verified email to users.email and never auto-provisions), then mint a
// one-time API token to hand back as the credential.
//
// It talks to Switchyard's /v1 REST API (contract: switchyard/openapi.yaml):
//
//	POST   /v1/users                      -> create user
//	GET    /v1/users                      -> list (used to reconcile a name/email conflict)
//	POST   /v1/users/{id}/tokens          -> mint an API token (sw_… returned once)
//	GET    /v1/users/{id}/tokens          -> list tokens (offboarding)
//	DELETE /v1/users/{id}/tokens/{tokenId} -> revoke one (offboarding)
package switchyard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/Einlanzerous/purser/internal/connector"
)

// Config configures the Switchyard connector.
type Config struct {
	// BaseURL is the internal API base, e.g. http://switchyard:4002 on
	// construct_net. The /v1 prefix is appended by the connector.
	BaseURL string
	// Token is an admin-capable Switchyard token (sw_…) owned by an owner-human
	// or agent user, scoped `admin` (or at least users:manage). Typically the
	// instance BOOTSTRAP_TOKEN.
	Token string
	// LoginURL is the public URL shown to the invited person, e.g.
	// https://switchyard.zerogravity.industries.
	LoginURL string
	// HTTPClient is optional; defaults to a 15s-timeout client.
	HTTPClient *http.Client
}

// Connector provisions Switchyard users + tokens.
type Connector struct {
	cfg  Config
	http *http.Client
}

// New builds the connector. BaseURL and Token are required.
func New(cfg Config) (*Connector, error) {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, errors.New("switchyard: BaseURL is required")
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("switchyard: Token is required")
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	return &Connector{cfg: cfg, http: hc}, nil
}

func (c *Connector) Key() string         { return "switchyard" }
func (c *Connector) DisplayName() string { return "Switchyard" }
func (c *Connector) Icon() string        { return "🚉" }

type user struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

type tokenResponse struct {
	Token string `json:"token"`
}

// Provision creates (or reconciles) the Switchyard user and mints an API token.
func (c *Connector) Provision(ctx context.Context, in connector.Input) (connector.Result, error) {
	u, err := c.ensureUser(ctx, in)
	if err != nil {
		return connector.Result{}, err
	}

	// Distinct idempotency keys per operation so a relay that scopes idempotency
	// by key value alone can't cross-return a create-user response for a token
	// mint (or vice-versa).
	token, err := c.mintToken(ctx, u.ID, in.InviteRef+":token", resolveScopes(in))
	if err != nil {
		return connector.Result{}, err
	}

	res := connector.Result{
		ExternalID:  u.ID,
		Username:    u.Name,
		Secret:      token,
		SecretLabel: "API token (fallback — LAN/direct only)",
		LoginURL:    c.cfg.LoginURL,
		Instructions: "Open the URL and sign in with the email one-time-PIN — you'll go " +
			"straight in, no token to paste. The token above is only for LAN/direct access, " +
			"or if SSO is ever unavailable.",
	}

	// Assign project memberships (PRSR-7). Best-effort: the account + token
	// already exist, so a membership hiccup is surfaced in the block rather than
	// failing the whole provision.
	if len(in.Projects) > 0 {
		summary, err := c.assignProjects(ctx, u.ID, in.Projects)
		res.Extra = map[string]string{}
		if err != nil {
			res.Extra["Access"] = "membership assignment error: " + err.Error()
		} else if summary != "" {
			res.Extra["Access"] = summary
		}
	}
	return res, nil
}

// resolveInstanceRole picks the Switchyard instance role: an explicit
// InstanceRole wins, else it derives from the Role preset (admin→owner).
func resolveInstanceRole(in connector.Input) string {
	if r := strings.ToLower(strings.TrimSpace(in.InstanceRole)); r != "" {
		return r
	}
	if strings.EqualFold(in.Role, "admin") {
		return "owner"
	}
	return "member"
}

// resolveScopes picks the token scopes: an explicit Scopes list wins, else it
// derives from the Role preset.
func resolveScopes(in connector.Input) []string {
	if len(in.Scopes) > 0 {
		return in.Scopes
	}
	if strings.EqualFold(in.Role, "admin") {
		return adminScopes
	}
	return memberScopes
}

// ensureUser creates the user, or reconciles an existing one on a 409 conflict
// (name/email already taken) by finding it in the user list — making Provision
// safe to retry.
func (c *Connector) ensureUser(ctx context.Context, in connector.Input) (user, error) {
	body := map[string]any{
		"name":          in.PersonName,
		"type":          "human",
		"instance_role": resolveInstanceRole(in),
	}
	if in.Email != "" {
		body["email"] = in.Email
	}

	status, raw, err := c.do(ctx, http.MethodPost, "/v1/users", in.InviteRef+":user", body)
	if err != nil {
		return user{}, err
	}
	switch status {
	case http.StatusCreated, http.StatusOK:
		var u user
		if err := json.Unmarshal(raw, &u); err != nil {
			return user{}, fmt.Errorf("switchyard: decode created user: %w", err)
		}
		return u, nil
	case http.StatusConflict:
		if in.NewOnly {
			// Switchyard answers the same 409 for a taken name, so the error says so.
			return user{}, fmt.Errorf("switchyard: the name or email is taken: %w", connector.ErrAccountExists)
		}
		// Name or email already exists — reconcile to that user.
		if u, ok, err := c.findUser(ctx, in.PersonName, in.Email); err != nil {
			return user{}, err
		} else if ok {
			return u, nil
		}
		return user{}, fmt.Errorf("switchyard: user conflict but no match found for %q/%q", in.PersonName, in.Email)
	default:
		return user{}, apiError("create user", status, raw)
	}
}

// findUser pages the user list looking for a match by email (preferred) or name.
func (c *Connector) findUser(ctx context.Context, name, email string) (user, bool, error) {
	email = strings.ToLower(email)
	cursor := ""
	for pageNum := 0; pageNum < 100; pageNum++ { // bounded: avoid runaway pagination
		path := "/v1/users?limit=100"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		status, raw, err := c.do(ctx, http.MethodGet, path, "", nil)
		if err != nil {
			return user{}, false, err
		}
		if status != http.StatusOK {
			return user{}, false, apiError("list users", status, raw)
		}
		var list struct {
			Items []user `json:"items"`
			Page  struct {
				NextCursor *string `json:"next_cursor"`
			} `json:"page"`
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			return user{}, false, fmt.Errorf("switchyard: decode user list: %w", err)
		}
		for _, u := range list.Items {
			if email != "" && strings.ToLower(u.Email) == email {
				return u, true, nil
			}
			if email == "" && strings.EqualFold(u.Name, name) {
				return u, true, nil
			}
		}
		if list.Page.NextCursor == nil || *list.Page.NextCursor == "" {
			break
		}
		cursor = *list.Page.NextCursor
	}
	return user{}, false, nil
}

var (
	adminScopes  = []string{"admin"}
	memberScopes = []string{"tickets:read", "tickets:write", "comments:write", "attachments:write"}
)

func (c *Connector) mintToken(ctx context.Context, userID, inviteRef string, scopes []string) (string, error) {
	body := map[string]any{
		"name":   "purser-provisioned",
		"kind":   "personal",
		"scopes": scopes,
	}
	status, raw, err := c.do(ctx, http.MethodPost, "/v1/users/"+userID+"/tokens", inviteRef, body)
	if err != nil {
		return "", err
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return "", apiError("mint token", status, raw)
	}
	var tr tokenResponse
	if err := json.Unmarshal(raw, &tr); err != nil {
		return "", fmt.Errorf("switchyard: decode token: %w", err)
	}
	if tr.Token == "" {
		return "", errors.New("switchyard: token response had no secret")
	}
	return tr.Token, nil
}

// assignProjects applies the project grants to the user idempotently. A "*"
// grant is the default role for every project; specific-key grants override it.
// Returns a short human summary (e.g. "viewer ×13, editor ×1") for the block.
func (c *Connector) assignProjects(ctx context.Context, userID string, grants []connector.ProjectGrant) (string, error) {
	defaultRole := ""
	overrides := map[string]string{}
	for _, g := range grants {
		if g.Key == "*" {
			defaultRole = g.Role
		} else if g.Key != "" {
			overrides[g.Key] = g.Role
		}
	}

	targets := map[string]string{}
	if defaultRole != "" {
		keys, err := c.listProjectKeys(ctx)
		if err != nil {
			return "", err
		}
		for _, k := range keys {
			targets[k] = defaultRole
		}
	}
	for k, r := range overrides {
		targets[k] = r
	}

	roleCounts := map[string]int{}
	var failed int
	for key, role := range targets {
		if err := c.assignOne(ctx, key, userID, role); err != nil {
			failed++
			continue
		}
		roleCounts[role]++
	}

	roles := make([]string, 0, len(roleCounts))
	for r := range roleCounts {
		roles = append(roles, r)
	}
	sort.Strings(roles)
	parts := make([]string, 0, len(roles))
	for _, r := range roles {
		parts = append(parts, fmt.Sprintf("%s ×%d", r, roleCounts[r]))
	}
	summary := strings.Join(parts, ", ")
	if failed > 0 {
		summary += fmt.Sprintf(" (%d failed)", failed)
	}
	return summary, nil
}

// assignOne grants userID the role on a project, idempotently: POST to add, and
// if the user is already a member (or the add otherwise fails), PATCH the role.
func (c *Connector) assignOne(ctx context.Context, projectKey, userID, role string) error {
	status, _, err := c.do(ctx, http.MethodPost, "/v1/projects/"+projectKey+"/members", "",
		map[string]any{"user_id": userID, "role": role})
	if err != nil {
		return err
	}
	if status == http.StatusCreated || status == http.StatusOK {
		return nil
	}
	status2, raw2, err := c.do(ctx, http.MethodPatch, "/v1/projects/"+projectKey+"/members/"+userID, "",
		map[string]any{"role": role})
	if err != nil {
		return err
	}
	if status2 == http.StatusOK || status2 == http.StatusCreated {
		return nil
	}
	return apiError("assign "+projectKey, status2, raw2)
}

// listProjectKeys returns every project key. The endpoint returns a bare array;
// an {items:[…]} wrapper is tolerated too.
func (c *Connector) listProjectKeys(ctx context.Context) ([]string, error) {
	status, raw, err := c.do(ctx, http.MethodGet, "/v1/projects", "", nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, apiError("list projects", status, raw)
	}
	var keys []string
	var arr []struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(raw, &arr); err == nil && len(arr) > 0 {
		for _, p := range arr {
			if p.Key != "" {
				keys = append(keys, p.Key)
			}
		}
		return keys, nil
	}
	var wrap struct {
		Items []struct {
			Key string `json:"key"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return nil, fmt.Errorf("switchyard: decode projects: %w", err)
	}
	for _, p := range wrap.Items {
		if p.Key != "" {
			keys = append(keys, p.Key)
		}
	}
	return keys, nil
}

// Reconcile is a no-op today: an existing Switchyard user needs no periodic
// repair from Purser's side.
// Reconcile reports whether the Switchyard user already exists, by list lookup
// only (PRSR-15).
//
// This is the connector where the distinction matters most: Provision calls
// ensureUser and then unconditionally mints a token, so re-provisioning someone
// who already has access hands them a second API token. Reconcile deliberately
// stops after the lookup — no user created, no token minted — which is what
// makes a Switchyard backfill safe to run against real people.
func (c *Connector) Reconcile(ctx context.Context, in connector.Input) (connector.ReconcileResult, error) {
	// A person with no address can only be guessed at here, never verified:
	// findUser falls back to matching on display name, and two people
	// legitimately share one. Both answers are then wrong in a way that writes —
	// "yes" records this person against a stranger's account, "no" marks a real
	// one stale and re-arms provisioning for a second token. So answer neither.
	// The audit files an unanswerable question as an error and writes nothing,
	// which is the same contract Cloudflare, Lyceum and Argosy already hold to.
	//
	// Only a person row predating PRSR-23 can reach this: `invite` requires an
	// address now, so every Provision and every new person carries one.
	if strings.TrimSpace(in.Email) == "" {
		return connector.ReconcileResult{}, errors.New("switchyard: an email is required to reconcile")
	}
	u, found, err := c.findUser(ctx, in.PersonName, in.Email)
	if err != nil {
		return connector.ReconcileResult{}, err
	}
	if !found {
		return connector.ReconcileResult{Exists: false}, nil
	}
	return connector.ReconcileResult{Exists: true, ExternalID: u.ID, Username: u.Name}, nil
}

// Deprovision revokes every live API token the person holds, and leaves the
// user row alone (PRSR-17).
//
// Revoke rather than delete is the deliberate reading here. A Switchyard user
// owns authored content — tickets, comments, external refs — and deleting them
// would orphan or cascade work Purser has no business destroying to accomplish
// "this person should not have access". Their tokens are what grants API access,
// so revoking those is the whole of what offboarding needs from this connector.
//
// The *other* way in is SSO, and this connector cannot close it: Switchyard's
// Cloudflare Access SSO matches the CF-verified email to users.email, so the gate
// is Cloudflare's Access group, not anything here. Offboarding both is what
// actually cuts access — which is why `purser offboard` runs across services
// rather than per-connector, and why an offboard that skips cloudflare leaves a
// working login behind. Said plainly because the half-done case looks finished.
//
// Idempotent by construction: it revokes only tokens whose revoked_at is null, so
// a re-run finds nothing to do and succeeds. A person with no Switchyard user at
// all is also a success — there is no access to take away.
func (c *Connector) Deprovision(ctx context.Context, in connector.Input) error {
	userID, recorded, err := c.resolveUserID(ctx, in)
	if err != nil {
		return err
	}
	if userID == "" {
		return nil // no such user upstream; nothing to revoke
	}

	tokens, found, err := c.liveTokens(ctx, userID)
	if err != nil {
		return err
	}
	// A 404 against the id Purser *recorded* does not mean "no access" — it means
	// the record is wrong. Treating it as success would mark the account
	// deprovisioned while the real user's tokens stay live, and the next run would
	// skip them: silent, permanent, and worse than a failure. So fall back to the
	// email lookup, which is the authority, and revoke whatever that finds.
	if !found && recorded {
		looked, _, err := c.lookupUserID(ctx, in)
		if err != nil {
			return err
		}
		if looked == "" {
			return nil // genuinely no user upstream
		}
		if looked == userID {
			return fmt.Errorf("switchyard: user %s vanished between lookup and token read", userID)
		}
		userID = looked
		if tokens, found, err = c.liveTokens(ctx, userID); err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("switchyard: user %s has no token list", userID)
		}
	}

	for _, t := range tokens {
		path := "/v1/users/" + url.PathEscape(userID) + "/tokens/" + url.PathEscape(t.ID)
		status, raw, err := c.do(ctx, http.MethodDelete, path, "", nil)
		if err != nil {
			return err
		}
		// 404 here means someone else revoked it between the list and now, which
		// is the outcome we wanted anyway.
		if status != http.StatusNoContent && status != http.StatusOK && status != http.StatusNotFound {
			return apiError("revoke token "+t.ID, status, raw)
		}
	}
	return nil
}

// resolveUserID picks the upstream user this offboard is about, preferring the
// id Purser recorded when it provisioned them.
//
// Falling back to a lookup is safe *only* because an email is required: findUser
// matches on email first and drops to display name only when the address is
// empty, and a display-name match on this path would revoke a same-named
// stranger's tokens. So the empty address is refused rather than guessed at,
// exactly as Reconcile refuses it.
// It also reports whether the id came from the record, so the caller can tell a
// wrong record from a genuinely absent user when the id turns out not to exist.
func (c *Connector) resolveUserID(ctx context.Context, in connector.Input) (id string, recorded bool, err error) {
	if id := strings.TrimSpace(in.ExternalID); id != "" {
		return id, true, nil
	}
	id, _, err = c.lookupUserID(ctx, in)
	return id, false, err
}

// lookupUserID finds the user by email, refusing to answer without one.
func (c *Connector) lookupUserID(ctx context.Context, in connector.Input) (string, bool, error) {
	if strings.TrimSpace(in.Email) == "" {
		return "", false, errors.New("switchyard: an email is required to deprovision")
	}
	u, found, err := c.findUser(ctx, in.PersonName, in.Email)
	if err != nil || !found {
		return "", false, err
	}
	return u.ID, true, nil
}

// token is one API token as the list endpoint reports it. RevokedAt is the field
// that makes a re-run cheap and correct.
type token struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	RevokedAt *string `json:"revoked_at"`
}

// liveTokens lists the user's tokens that have not already been revoked. found
// is false when the user id itself is unknown upstream — reported separately
// from "no live tokens", because those mean opposite things about the record.
func (c *Connector) liveTokens(ctx context.Context, userID string) (live []token, found bool, err error) {
	status, raw, err := c.do(ctx, http.MethodGet, "/v1/users/"+url.PathEscape(userID)+"/tokens", "", nil)
	if err != nil {
		return nil, false, err
	}
	if status == http.StatusNotFound {
		return nil, false, nil
	}
	if status != http.StatusOK {
		return nil, false, apiError("list tokens", status, raw)
	}
	var list struct {
		Items []token `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, false, fmt.Errorf("switchyard: decode token list: %w", err)
	}
	live = make([]token, 0, len(list.Items))
	for _, t := range list.Items {
		if t.RevokedAt == nil {
			live = append(live, t)
		}
	}
	return live, true, nil
}

// do performs a JSON request against the Switchyard API and returns the status
// code and raw body. inviteRef, when non-empty, is sent as Idempotency-Key.
func (c *Connector) do(ctx context.Context, method, path, inviteRef string, body any) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("switchyard: marshal body: %w", err)
		}
		reader = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.BaseURL+path, reader)
	if err != nil {
		return 0, nil, fmt.Errorf("switchyard: new request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if inviteRef != "" {
		req.Header.Set("Idempotency-Key", inviteRef)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("switchyard: %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("switchyard: read body: %w", err)
	}
	return resp.StatusCode, raw, nil
}

// apiError renders a Switchyard error envelope ({"error":{code,message}}) or the
// raw body into a Go error.
func apiError(op string, status int, raw []byte) error {
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err == nil && env.Error.Message != "" {
		return fmt.Errorf("switchyard: %s: %d %s: %s", op, status, env.Error.Code, env.Error.Message)
	}
	return fmt.Errorf("switchyard: %s: %d: %s", op, status, strings.TrimSpace(string(raw)))
}
