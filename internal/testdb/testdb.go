// Package testdb gives a test a database of its own.
//
// The store tests share the database PURSER_TEST_DATABASE_URL names and
// truncate it, and `go test ./...` runs packages side by side, so a test
// elsewhere that needs a database creates a fresh one.
package testdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
)

// New creates an empty database, drops it when the test ends, and returns its
// DSN. It skips the test when PURSER_TEST_DATABASE_URL is unset.
func New(t *testing.T) string {
	t.Helper()
	base := os.Getenv("PURSER_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("PURSER_TEST_DATABASE_URL not set; skipping DB-backed test")
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("testdb: PURSER_TEST_DATABASE_URL must be a URL")
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	name := "purser_t_" + hex.EncodeToString(b)

	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("testdb: connect: %v", err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("testdb: create: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("testdb: drop: %v", err)
		}
		_ = admin.Close(ctx)
	})
	u.Path = "/" + name
	return u.String()
}
