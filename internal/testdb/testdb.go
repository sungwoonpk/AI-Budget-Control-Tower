// Package testdb gives each test its own migrated database on the PostgreSQL server named by
// TOWER_TEST_DATABASE_URL. Tests that need it are skipped when the variable is unset.
package testdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
)

// EnvVar names the variable holding an admin connection URL (a role that can create databases and roles).
const EnvVar = "TOWER_TEST_DATABASE_URL"

// New creates a database, migrates it, and drops it when the test ends.
func New(t testing.TB) *db.DB {
	t.Helper()
	adminURL := os.Getenv(EnvVar)
	if adminURL == "" {
		t.Skipf("%s is not set; start a PostgreSQL and set it to run this test", EnvVar)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatalf("connect to the admin database: %v", err)
	}
	defer func() { _ = admin.Close(ctx) }()

	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	name := "tower_t_" + hex.EncodeToString(suffix[:])

	// Roles belong to the whole server, so creating them while other test packages migrate their own databases would
	// race. One lock on the admin database orders those steps.
	if _, err := admin.Exec(ctx, "SELECT pg_advisory_lock(7203114402)"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s", name)); err != nil {
		t.Fatalf("create the test database: %v", err)
	}
	database, err := db.Open(ctx, withDatabase(t, adminURL, name))
	if err != nil {
		t.Fatal(err)
	}
	migrateErr := database.Migrate(ctx)
	if _, err := admin.Exec(ctx, "SELECT pg_advisory_unlock(7203114402)"); err != nil {
		t.Fatal(err)
	}
	if migrateErr != nil {
		t.Fatalf("migrate: %v", migrateErr)
	}

	t.Cleanup(func() {
		database.Close()
		cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer ccancel()
		c, err := pgx.Connect(cctx, adminURL)
		if err != nil {
			t.Logf("could not clean up %s: %v", name, err)
			return
		}
		defer func() { _ = c.Close(cctx) }()
		if _, err := c.Exec(cctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", name)); err != nil {
			t.Logf("could not drop %s: %v", name, err)
		}
	})
	return database
}

func withDatabase(t testing.TB, raw, name string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %s: %v", EnvVar, err)
	}
	u.Path = "/" + name
	return u.String()
}
