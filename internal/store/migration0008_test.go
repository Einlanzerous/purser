package store

import (
	"context"
	"io/fs"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Einlanzerous/purser/internal/testdb"
	"github.com/Einlanzerous/purser/migrations"
)

// The statements 0.21 writes with, copied from it. They name no 0008 column, and
// must go on working after a rollback onto a migrated database.
const (
	v021Invite = `
		INSERT INTO invite (person_id, delivery, role) VALUES ($1, $2, $3)
		RETURNING id, person_id, delivery, role, delivered_at, created_at`
	v021Upsert = `
		INSERT INTO service_resource (service_key, hostname, kind, external_id, parent_id, status)
		VALUES ($1, $2, $3, $4, $5, 'active')
		ON CONFLICT (lower(hostname), kind) DO UPDATE SET
			service_key = EXCLUDED.service_key,
			external_id = EXCLUDED.external_id,
			parent_id   = EXCLUDED.parent_id,
			status      = 'active',
			updated_at  = now()
		RETURNING id, service_key, hostname, kind, external_id, parent_id, status,
		          created_at, updated_at, removed_at`
	v021Remove = `
		UPDATE service_resource SET
			status     = 'removed',
			removed_at = CASE
				WHEN status <> 'removed' OR removed_at IS NULL THEN now()
				ELSE removed_at
			END,
			updated_at = now()
		WHERE hostname = $1`
)

func v021Writes(t *testing.T, pool *pgxpool.Pool, email, host string) {
	t.Helper()
	ctx := context.Background()
	var person string
	if err := pool.QueryRow(ctx,
		`INSERT INTO person (name, email, type) VALUES ('Ada', $1, 'human') RETURNING id`, email).Scan(&person); err != nil {
		t.Fatalf("person: %v", err)
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{v021Invite, []any{person, "copypaste", "member"}},
		{v021Upsert, []any{"argosy", host, "dns_record", "id-1", "zone"}},
		{v021Upsert, []any{"argosy", host, "dns_record", "id-2", "zone"}},
		{v021Remove, []any{host}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("0.21 statement: %v", err)
		}
	}
}

func count(t *testing.T, pool *pgxpool.Pool, sql string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func TestMigration0008_UpAndDownOnAPopulatedDatabase(t *testing.T) {
	ctx := context.Background()
	pool, err := Connect(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	// A database as 0.21 left it: migrations up to 0007, with rows.
	if _, err := pool.Exec(ctx, `CREATE TABLE schema_migrations (
		version TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	migs, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migs {
		if m.version < "0008" {
			if err := applyOne(ctx, pool, m); err != nil {
				t.Fatalf("%s: %v", m.name, err)
			}
		}
	}
	v021Writes(t, pool, "before@example.com", "before.example.com")

	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	const unnamed = `SELECT (SELECT count(*) FROM invite WHERE created_by IS NULL)
		+ (SELECT count(*) FROM service_resource WHERE created_by IS NULL AND changed_by IS NULL)`
	if got := count(t, pool, unnamed); got != 2 {
		t.Errorf("%d existing rows are NULL, want 2", got)
	}
	v021Writes(t, pool, "after@example.com", "after.example.com")

	down, err := fs.ReadFile(migrations.FS, "0008_api_token.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(down)); err != nil {
		t.Fatalf("down: %v", err)
	}
	if got := count(t, pool, `SELECT count(*) FROM information_schema.columns
		WHERE column_name IN ('created_by', 'changed_by', 'token_sha256')`); got != 0 {
		t.Errorf("%d columns of 0008 survive the down file", got)
	}
	if got := count(t, pool, `SELECT (SELECT count(*) FROM invite) + (SELECT count(*) FROM service_resource)`); got != 4 {
		t.Errorf("%d rows after down, want 4", got)
	}
	v021Writes(t, pool, "down@example.com", "down.example.com")
	// And up again.
	up, err := fs.ReadFile(migrations.FS, "0008_api_token.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(up)); err != nil {
		t.Fatalf("up again: %v", err)
	}
}
