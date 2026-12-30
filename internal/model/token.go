package model

import "time"

// Who made a row, when it was not a named API token. A token may not take one
// of these names.
const (
	// ActorCLI is the `docker exec` command line, which checks no token.
	ActorCLI = "cli"
	// ActorLegacy is the old single PURSER_API_TOKEN.
	ActorLegacy = "legacy"
	// ActorUnauthenticated is a request made while /v1 is open.
	ActorUnauthenticated = "unauthenticated"
)

// TokenScope is what one API token may do. They are separate kinds, not a
// ladder: no scope includes another (SERV-551).
type TokenScope string

const (
	// ScopeRead reads an invite's status.
	ScopeRead TokenScope = "read"
	// ScopeInvite runs an invite.
	ScopeInvite TokenScope = "invite"
	// ScopeEdge spins a service's edge up or down, previews included.
	ScopeEdge TokenScope = "edge"
)

// TokenScopes is every scope there is.
var TokenScopes = []TokenScope{ScopeRead, ScopeInvite, ScopeEdge}

// Valid reports whether s is one of TokenScopes.
func (s TokenScope) Valid() bool {
	return s == ScopeRead || s == ScopeInvite || s == ScopeEdge
}

// APIToken is one issued token, without its hash.
type APIToken struct {
	Name      string
	Scope     TokenScope
	CreatedAt time.Time
	RevokedAt *time.Time
}

// APITokenDigest is what authentication compares against.
type APITokenDigest struct {
	Name    string
	Scope   TokenScope
	SHA256  string // hex
	Revoked bool
}
