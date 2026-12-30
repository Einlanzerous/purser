// Package apitoken mints and hashes Purser's API tokens (SERV-551). It compares
// nothing: matching a presented value is internal/api's matchToken alone.
package apitoken

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"regexp"

	"github.com/Einlanzerous/purser/internal/model"
)

// secretBytes is the random part of a token.
const secretBytes = 32

var namePattern = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// ValidateName reports why a name cannot be given to a token.
func ValidateName(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("apitoken: name %q must be 1 to 32 of a-z, 0-9 and -", name)
	}
	switch name {
	case model.ActorCLI, model.ActorLegacy, model.ActorUnauthenticated:
		return fmt.Errorf("apitoken: name %q is reserved", name)
	}
	return nil
}

// Prefix is what a token of this scope starts with. It is for a person reading
// a secret store; what a token may do comes from its row.
func Prefix(scope model.TokenScope) string { return "prsr" + string(scope) + "_" }

// Generate mints a new token. The caller shows it once and stores Hash of it.
func Generate(scope model.TokenScope) (string, error) {
	if !scope.Valid() {
		return "", fmt.Errorf("apitoken: unknown scope %q", scope)
	}
	b := make([]byte, secretBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("apitoken: random: %w", err)
	}
	return Prefix(scope) + base64.RawURLEncoding.EncodeToString(b), nil
}

// Hash is the stored form: the SHA-256 of the whole token, in hex.
func Hash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
