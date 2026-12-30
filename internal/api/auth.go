package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"

	"github.com/Einlanzerous/purser/internal/model"
)

// Who may call /v1 (SERV-551). Nothing here logs or returns a presented value,
// a hash or the Authorization header.

// TokenStore reads the issued tokens. *store.Store satisfies it.
type TokenStore interface {
	APITokenDigests(ctx context.Context) ([]model.APITokenDigest, error)
}

// Auth is what /v1 is checked against.
type Auth struct {
	Tokens TokenStore
	// LegacyToken is PURSER_API_TOKEN: while set it is accepted for every
	// scope. Empty is unset.
	LegacyToken string
	// AllowNoToken lets /v1 be served with no check while LegacyToken is empty
	// and no token has ever been issued.
	AllowNoToken bool
}

// legacyWarning is logged on every use of the old token. The change-over
// searches the journal for it, so the text is fixed.
const legacyWarning = "api: WARNING old PURSER_API_TOKEN used"

// open reports whether /v1 is served with no check. Revoked rows count, so
// revoking never reopens it.
func (a Auth) open(issued []model.APITokenDigest) bool {
	return a.LegacyToken == "" && a.AllowNoToken && len(issued) == 0
}

func (a Auth) issued(ctx context.Context) ([]model.APITokenDigest, error) {
	if a.Tokens == nil {
		return nil, errors.New("api: no token store wired")
	}
	return a.Tokens.APITokenDigests(ctx)
}

// Startup decides whether `serve` may start, and says what /v1 will accept. It
// refuses when nothing could authenticate and open mode was not asked for.
func (a Auth) Startup(ctx context.Context) ([]string, error) {
	issued, err := a.issued(ctx)
	if err != nil {
		return nil, err
	}
	names := map[model.TokenScope][]string{}
	live := 0
	for _, t := range issued {
		if !t.Revoked {
			names[t.Scope] = append(names[t.Scope], t.Name)
			live++
		}
	}
	if live == 0 && a.LegacyToken == "" && !a.AllowNoToken {
		return nil, errors.New("api: refusing to start: no live API token, PURSER_API_TOKEN is blank and PURSER_ALLOW_NO_TOKEN is not true. " +
			"Do one of: issue a token with `purser token issue` (with the server down, `docker compose run --rm --no-deps purser token issue …`), " +
			"set PURSER_API_TOKEN, or set PURSER_ALLOW_NO_TOKEN=true")
	}
	if a.open(issued) {
		return []string{"api: /v1 is OPEN, with no check: PURSER_ALLOW_NO_TOKEN is true, PURSER_API_TOKEN is blank and no token has ever been issued"}, nil
	}
	var out []string
	for _, scope := range model.TokenScopes {
		slices.Sort(names[scope])
		list := strings.Join(names[scope], ", ")
		if list == "" {
			list = "none"
		}
		out = append(out, fmt.Sprintf("api: %s tokens: %s", scope, list))
	}
	if a.LegacyToken != "" {
		out = append(out, "api: the old PURSER_API_TOKEN is set and is accepted for every scope")
	}
	return out, nil
}

type candidate struct {
	name   string
	scope  model.TokenScope
	legacy bool
	digest [sha256.Size]byte
}

// matchToken is the only comparison of a presented token. It compares SHA-256
// digests in constant time against every candidate, the old token included,
// and does not stop at a match. The last match wins.
func matchToken(presented string, candidates []candidate) (candidate, bool) {
	want := sha256.Sum256([]byte(presented))
	found := -1
	for i := range candidates {
		eq := subtle.ConstantTimeCompare(want[:], candidates[i].digest[:])
		found = subtle.ConstantTimeSelect(eq, i, found)
	}
	if found < 0 {
		return candidate{}, false
	}
	return candidates[found], true
}

// candidates is what a presented token may match: the live tokens, then the old
// one, so that it keeps every scope if it equals one of them.
func (a Auth) candidates(issued []model.APITokenDigest) []candidate {
	var out []candidate
	for _, t := range issued {
		if t.Revoked {
			continue
		}
		c := candidate{name: t.Name, scope: t.Scope}
		// A row whose hash does not decode matches nothing.
		if n, err := hex.Decode(c.digest[:], []byte(t.SHA256)); err != nil || n != len(c.digest) {
			continue
		}
		out = append(out, c)
	}
	if a.LegacyToken != "" {
		out = append(out, candidate{name: model.ActorLegacy, legacy: true, digest: sha256.Sum256([]byte(a.LegacyToken))})
	}
	return out
}

type actorKey struct{}

// actorFrom is who the request was authenticated as, for the rows it writes.
func actorFrom(ctx context.Context) string {
	actor, _ := ctx.Value(actorKey{}).(string)
	return actor
}

// require wraps a handler in the check for scope. The table is read on every
// request, so an issue or a revoke takes effect on the next one, and a table
// that cannot be read allows nothing.
func (s *Server) require(route string, scope model.TokenScope, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		deny := func(status int, reason, msg string) {
			log.Printf("api: %d on %s: %s", status, route, reason)
			writeError(w, status, msg)
		}
		issued, err := s.auth.issued(r.Context())
		if err != nil {
			deny(http.StatusServiceUnavailable, "the token table could not be read: "+err.Error(), "authentication unavailable")
			return
		}

		actor := model.ActorUnauthenticated
		if !s.auth.open(issued) {
			presented, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || presented == "" {
				deny(http.StatusUnauthorized, "no bearer token", "missing or invalid bearer token")
				return
			}
			c, ok := matchToken(presented, s.auth.candidates(issued))
			if !ok {
				deny(http.StatusUnauthorized, "unknown or revoked token", "missing or invalid bearer token")
				return
			}
			if !c.legacy && c.scope != scope {
				msg := fmt.Sprintf("this route needs a token with the %q scope", scope)
				deny(http.StatusForbidden, fmt.Sprintf("token %q has scope %q, not %q", c.name, c.scope, scope), msg)
				return
			}
			actor = c.name
			if c.legacy {
				log.Printf("%s on %s", legacyWarning, route)
			}
		}
		// Every route but the read one is a write, previews included.
		if scope != model.ScopeRead {
			log.Printf("api: %s accepted for %s", route, actor)
		}
		next(w, r.WithContext(context.WithValue(r.Context(), actorKey{}, actor)))
	}
}
