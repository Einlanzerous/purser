package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Einlanzerous/purser/internal/model"
)

// ErrTokenExists is returned when a name already holds a live token of a scope.
var ErrTokenExists = errors.New("store: that name already holds a live token of this scope")

// InsertAPIToken records an issued token by its hash.
func (s *Store) InsertAPIToken(ctx context.Context, name string, scope model.TokenScope, sha256Hex string) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO api_token (name, scope, token_sha256) VALUES ($1, $2, $3)`,
		name, string(scope), sha256Hex)
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.ConstraintName == "api_token_live_name_scope_key" {
		return ErrTokenExists
	}
	if err != nil {
		// Not wrapped: a constraint violation's detail quotes the hash.
		if pg != nil {
			return fmt.Errorf("store: insert api token: SQLSTATE %s on %s", pg.Code, pg.ConstraintName)
		}
		return fmt.Errorf("store: insert api token: %w", err)
	}
	return nil
}

// RevokeAPIToken revokes the live token a name holds for a scope, or returns
// ErrNotFound. The row stays.
func (s *Store) RevokeAPIToken(ctx context.Context, name string, scope model.TokenScope) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE api_token SET revoked_at = now() WHERE name = $1 AND scope = $2 AND revoked_at IS NULL`,
		name, string(scope))
	if err != nil {
		return fmt.Errorf("store: revoke api token: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ListAPITokens returns every token ever issued, oldest first. It does not
// select the hash.
func (s *Store) ListAPITokens(ctx context.Context) ([]model.APIToken, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT name, scope, created_at, revoked_at FROM api_token ORDER BY created_at, name, scope`)
	if err != nil {
		return nil, fmt.Errorf("store: list api tokens: %w", err)
	}
	defer rows.Close()
	var out []model.APIToken
	for rows.Next() {
		var t model.APIToken
		if err := rows.Scan(&t.Name, &t.Scope, &t.CreatedAt, &t.RevokedAt); err != nil {
			return nil, fmt.Errorf("store: scan api token: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// APITokenDigests returns every issued token's hash, revoked ones included:
// that one was ever issued matters as much as which are live. There is no
// lookup by hash; the comparison is the caller's, in constant time.
func (s *Store) APITokenDigests(ctx context.Context) ([]model.APITokenDigest, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT name, scope, token_sha256, revoked_at IS NOT NULL FROM api_token`)
	if err != nil {
		return nil, fmt.Errorf("store: api token digests: %w", err)
	}
	defer rows.Close()
	var out []model.APITokenDigest
	for rows.Next() {
		var t model.APITokenDigest
		if err := rows.Scan(&t.Name, &t.Scope, &t.SHA256, &t.Revoked); err != nil {
			return nil, fmt.Errorf("store: scan api token: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
