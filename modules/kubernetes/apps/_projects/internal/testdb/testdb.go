// Package testdb gives each PostgreSQL test a database of its own.
//
// Why: the *_db_test suites used to share the one database in
// PROJECTS_TEST_DATABASE_URL, or each carried a copy of a "create my own
// database" helper (12 copies, some falling back to sharing). Packages run in
// parallel under `go test ./...`, so shared tests raced on migrations and on
// each other's rows, and the red runs taught agents to ignore failures. One
// helper, one fresh database per test, no fallback: if the server cannot
// create a database the test fails instead of silently sharing.
//
// It does not import internal/db (whose own tests use it), so callers run
// db.Migrate and db.SeedDefaults themselves.
package testdb

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// EnvURL names the variable holding the admin connection URL. Tests skip
// when it is unset, so `go test ./...` without PostgreSQL still passes.
const EnvURL = "PROJECTS_TEST_DATABASE_URL"

var seq atomic.Int64

// URL returns the test server URL, skipping t when it is unset.
func URL(t testing.TB) string {
	t.Helper()
	url := os.Getenv(EnvURL)
	if url == "" {
		t.Skip(EnvURL + " not set")
	}
	return url
}

// New creates an empty database on the test server, returns a pool on it,
// and drops it when t ends. It skips t when EnvURL is unset.
func New(t testing.TB) *pgxpool.Pool {
	t.Helper()
	url := URL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatalf("testdb: connect: %v", err)
	}
	name := fmt.Sprintf("projects_test_%d_%d_%d", os.Getpid(), time.Now().UnixNano(), seq.Add(1))
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		admin.Close()
		t.Fatalf("testdb: create database: %v", err)
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		admin.Close()
		t.Fatalf("testdb: parse url: %v", err)
	}
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		admin.Close()
		t.Fatalf("testdb: connect to %s: %v", name, err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		admin.Close()
	})
	return pool
}
