package db_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/testdb"
)

var ctx = context.Background()

func TestIsUUID(t *testing.T) {
	for s, want := range map[string]bool{
		"3f2b8c1e-0a4d-4c55-9b7e-6d1f2a3b4c5d":  true,
		"3F2B8C1E-0A4D-4C55-9B7E-6D1F2A3B4C5D":  false, // lower case only: one spelling per id
		"3f2b8c1e0a4d4c559b7e6d1f2a3b4c5d":      false,
		"":                                      false,
		"3f2b8c1e-0a4d-4c55-9b7e-6d1f2a3b4c5d ": false,
		"'; drop table members; --":             false,
	} {
		if got := db.IsUUID(s); got != want {
			t.Errorf("IsUUID(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestOpenFailsClearly(t *testing.T) {
	if _, err := db.Open(ctx, "not a url"); err == nil {
		t.Error("a malformed URL was accepted")
	}
	if _, err := db.Open(ctx, "postgres://u:p@127.0.0.1:1/db?connect_timeout=1"); err == nil || !strings.Contains(err.Error(), "database") {
		t.Errorf("an unreachable database: %v", err)
	}
}

func TestInOrgRejectsABadOrganizationID(t *testing.T) {
	d := testdb.New(t)
	err := d.InOrg(ctx, "x'; --", func(pgx.Tx) error { t.Error("fn ran"); return nil })
	if !errors.Is(err, db.ErrBadOrg) {
		t.Errorf("got %v", err)
	}
}

func TestInOrgRollsBackAndSurfacesTheError(t *testing.T) {
	d := testdb.New(t)
	var org string
	if err := d.Pool().QueryRow(ctx, "INSERT INTO organizations (slug, name) VALUES ('acme', 'Acme') RETURNING id::text").Scan(&org); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	err := d.InOrg(ctx, org, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO org_units (org_id, name, kind) VALUES ($1::uuid, 'Company', 'company')", org); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
	var n int
	if err := d.Pool().QueryRow(ctx, "SELECT count(*) FROM org_units").Scan(&n); err != nil || n != 0 {
		t.Errorf("a failed transaction left %d units (%v)", n, err)
	}
}

func TestMigrationsAreRecordedAndGuarded(t *testing.T) {
	d := testdb.New(t)
	var versions int
	if err := d.Pool().QueryRow(ctx, "SELECT count(*) FROM schema_migrations").Scan(&versions); err != nil || versions < 1 {
		t.Fatalf("recorded migrations: %d, %v", versions, err)
	}
	// Editing a migration after it was applied must be noticed, not silently ignored.
	if _, err := d.Pool().Exec(ctx, "UPDATE schema_migrations SET checksum = 'edited' WHERE version = 1"); err != nil {
		t.Fatal(err)
	}
	if err := d.Migrate(ctx); err == nil || !strings.Contains(err.Error(), "edited after it was applied") {
		t.Errorf("an edited migration: %v", err)
	}
}

func TestTheApplicationRoleCannotTouchTheSchemaOrOtherRoles(t *testing.T) {
	d := testdb.New(t)
	for _, q := range []string{
		"DROP TABLE members",
		"ALTER TABLE members DISABLE ROW LEVEL SECURITY",
		"ALTER TABLE audit_log DISABLE TRIGGER audit_log_no_change",
		"CREATE ROLE intruder",
		"INSERT INTO organizations (slug, name) VALUES ('x', 'X')",
		"INSERT INTO tools (id, name) VALUES ('x', 'X')",
		"UPDATE schema_migrations SET checksum = ''",
	} {
		err := d.Anon(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, q)
			return err
		})
		if err == nil {
			t.Errorf("%q was allowed to the application role", q)
		}
	}
}
