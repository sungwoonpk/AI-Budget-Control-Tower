package org_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/testdb"
)

var ctx = context.Background()

type fixture struct {
	d    *db.DB
	org  org.Organization
	op   org.Op
	root org.Unit
}

func newFixture(t *testing.T, slug string, d *db.DB) fixture {
	t.Helper()
	if d == nil {
		d = testdb.New(t)
	}
	o, err := org.CreateOrganization(ctx, d, slug, slug+" inc", "USD")
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{d: d, org: o, op: org.Op{OrgID: o.ID, Actor: audit.System("test")}}
	f.in(t, func(tx pgx.Tx) error {
		var err error
		f.root, err = org.CreateUnit(ctx, tx, f.op, org.UnitInput{Name: "Company", Kind: "company"})
		return err
	})
	return f
}

func (f fixture) in(t *testing.T, fn func(tx pgx.Tx) error) {
	t.Helper()
	if err := f.d.InOrg(ctx, f.org.ID, fn); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) member(t *testing.T, email string, unit string) org.Member {
	t.Helper()
	var m org.Member
	f.in(t, func(tx pgx.Tx) error {
		var err error
		m, err = org.CreateMember(ctx, tx, f.op, org.MemberInput{Email: email, Name: email, UnitID: unit})
		return err
	})
	return m
}

func TestMigrateIsIdempotent(t *testing.T) {
	d := testdb.New(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("second run: %v", err)
	}
}

func TestRowLevelSecurityKeepsOrganizationsApart(t *testing.T) {
	d := testdb.New(t)
	a := newFixture(t, "acme", d)
	b := newFixture(t, "birch", d)
	a.member(t, "ann@acme.test", a.root.ID)
	b.member(t, "bob@birch.test", b.root.ID)

	a.in(t, func(tx pgx.Tx) error {
		ms, total, err := org.ListMembers(ctx, tx, org.MemberFilter{})
		if err != nil {
			return err
		}
		if total != 1 || len(ms) != 1 || ms[0].Email != "ann@acme.test" {
			t.Errorf("organization a sees %v (total %d)", ms, total)
		}
		// Asking for the other organization's row by id finds nothing.
		other, _ := org.MemberByEmail(ctx, tx, "bob@birch.test")
		if other.ID != "" {
			t.Errorf("organization a found a member of b: %v", other)
		}
		return nil
	})

	// Without an organization in the session, tenant tables show nothing at all.
	err := d.Anon(ctx, func(tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM members").Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			t.Errorf("an unscoped session saw %d members", n)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Writing a row for another organization is refused, whatever the query says.
	err = d.InOrg(ctx, a.org.ID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "INSERT INTO org_units (org_id, name) VALUES ($1::uuid, 'sneaky')", b.org.ID)
		return err
	})
	if err == nil {
		t.Error("an insert into another organization was allowed")
	}
}

func TestUnitTreeRules(t *testing.T) {
	f := newFixture(t, "acme", nil)
	var eng, platform org.Unit
	f.in(t, func(tx pgx.Tx) error {
		cc := "CC-100"
		var err error
		eng, err = org.CreateUnit(ctx, tx, f.op, org.UnitInput{ParentID: &f.root.ID, Name: "Engineering", Kind: "department", CostCenter: &cc})
		if err != nil {
			return err
		}
		platform, err = org.CreateUnit(ctx, tx, f.op, org.UnitInput{ParentID: &eng.ID, Name: "Platform"})
		return err
	})

	f.in(t, func(tx pgx.Tx) error {
		units, err := org.ListUnits(ctx, tx)
		if err != nil {
			return err
		}
		for _, u := range units {
			switch u.Name {
			case "Platform":
				if u.EffectiveCostCenter == nil || *u.EffectiveCostCenter != "CC-100" {
					t.Errorf("platform should inherit CC-100, got %v", u.EffectiveCostCenter)
				}
			case "Company":
				if u.EffectiveCostCenter != nil {
					t.Errorf("company has no cost center, got %v", *u.EffectiveCostCenter)
				}
			}
		}
		ids, err := org.Subtree(ctx, tx, eng.ID)
		if err != nil {
			return err
		}
		if len(ids) != 2 {
			t.Errorf("subtree of engineering has %d units, want 2", len(ids))
		}
		return nil
	})

	t.Run("a second root is refused", func(t *testing.T) {
		err := f.d.InOrg(ctx, f.org.ID, func(tx pgx.Tx) error {
			_, err := org.CreateUnit(ctx, tx, f.op, org.UnitInput{Name: "Another company"})
			return err
		})
		if !errors.Is(err, org.ErrConflict) {
			t.Errorf("got %v, want a conflict", err)
		}
	})
	t.Run("duplicate sibling names are refused", func(t *testing.T) {
		err := f.d.InOrg(ctx, f.org.ID, func(tx pgx.Tx) error {
			_, err := org.CreateUnit(ctx, tx, f.op, org.UnitInput{ParentID: &eng.ID, Name: "platform"})
			return err
		})
		if !errors.Is(err, org.ErrConflict) {
			t.Errorf("got %v, want a conflict", err)
		}
	})
	t.Run("a unit cannot move under its own descendant", func(t *testing.T) {
		err := f.d.InOrg(ctx, f.org.ID, func(tx pgx.Tx) error {
			_, err := org.UpdateUnit(ctx, tx, f.op, eng.ID, org.UnitPatch{ParentID: &platform.ID})
			return err
		})
		if !errors.Is(err, org.ErrInvalid) {
			t.Errorf("got %v, want invalid", err)
		}
	})
	t.Run("a parent from another organization is refused", func(t *testing.T) {
		other := newFixture(t, "birch", f.d)
		err := f.d.InOrg(ctx, f.org.ID, func(tx pgx.Tx) error {
			_, err := org.CreateUnit(ctx, tx, f.op, org.UnitInput{ParentID: &other.root.ID, Name: "Cross"})
			return err
		})
		if err == nil {
			t.Error("a unit under another organization's unit was allowed")
		}
	})
}

func TestMembersAndRoles(t *testing.T) {
	f := newFixture(t, "acme", nil)
	ann := f.member(t, "Ann@Acme.Test ", f.root.ID)
	if ann.Email != "ann@acme.test" {
		t.Errorf("email was not normalized: %q", ann.Email)
	}
	err := f.d.InOrg(ctx, f.org.ID, func(tx pgx.Tx) error {
		_, err := org.CreateMember(ctx, tx, f.op, org.MemberInput{Email: "ann@acme.test", Name: "Another Ann", UnitID: f.root.ID})
		return err
	})
	if !errors.Is(err, org.ErrConflict) {
		t.Errorf("duplicate email: got %v, want a conflict", err)
	}

	t.Run("a manager role needs a scope and an owner must not have one", func(t *testing.T) {
		for _, c := range []struct {
			role  string
			scope *string
		}{{org.RoleManager, nil}, {org.RoleOwner, &f.root.ID}} {
			err := f.d.InOrg(ctx, f.org.ID, func(tx pgx.Tx) error {
				_, err := org.GrantRole(ctx, tx, f.op, ann.ID, c.role, c.scope)
				return err
			})
			if !errors.Is(err, org.ErrInvalid) {
				t.Errorf("%s with scope %v: got %v, want invalid", c.role, c.scope, err)
			}
		}
	})

	t.Run("the last active owner cannot be removed or deactivated", func(t *testing.T) {
		var g org.Grant
		f.in(t, func(tx pgx.Tx) error {
			var err error
			g, err = org.GrantRole(ctx, tx, f.op, ann.ID, org.RoleOwner, nil)
			return err
		})
		err := f.d.InOrg(ctx, f.org.ID, func(tx pgx.Tx) error { return org.RevokeGrant(ctx, tx, f.op, g.ID) })
		if !errors.Is(err, org.ErrLastOwner) {
			t.Errorf("revoke: got %v, want ErrLastOwner", err)
		}
		inactive := "inactive"
		err = f.d.InOrg(ctx, f.org.ID, func(tx pgx.Tx) error {
			_, err := org.UpdateMember(ctx, tx, f.op, ann.ID, org.MemberPatch{Status: &inactive})
			return err
		})
		if !errors.Is(err, org.ErrLastOwner) {
			t.Errorf("deactivate: got %v, want ErrLastOwner", err)
		}

		// With a second owner, the first can go.
		bob := f.member(t, "bob@acme.test", f.root.ID)
		f.in(t, func(tx pgx.Tx) error {
			_, err := org.GrantRole(ctx, tx, f.op, bob.ID, org.RoleOwner, nil)
			return err
		})
		f.in(t, func(tx pgx.Tx) error { return org.RevokeGrant(ctx, tx, f.op, g.ID) })
	})

	t.Run("deactivating a member ends their sessions", func(t *testing.T) {
		cat := f.member(t, "cat@acme.test", f.root.ID)
		f.in(t, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO sessions (org_id, member_id, token_hash, csrf_token, auth_method, expires_at)
				VALUES ($1::uuid, $2::uuid, '\x01', 'c', 'email', now() + interval '1 day')`, f.org.ID, cat.ID)
			return err
		})
		inactive := "inactive"
		f.in(t, func(tx pgx.Tx) error {
			_, err := org.UpdateMember(ctx, tx, f.op, cat.ID, org.MemberPatch{Status: &inactive})
			return err
		})
		f.in(t, func(tx pgx.Tx) error {
			var live int
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM sessions WHERE member_id = $1::uuid AND revoked_at IS NULL", cat.ID).Scan(&live); err != nil {
				return err
			}
			if live != 0 {
				t.Errorf("%d sessions still live", live)
			}
			return nil
		})
	})
}

func TestSeats(t *testing.T) {
	f := newFixture(t, "acme", nil)
	ann := f.member(t, "ann@acme.test", f.root.ID)
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	// A tool must be enabled for the organization before it can have seats.
	err := f.d.InOrg(ctx, f.org.ID, func(tx pgx.Tx) error {
		_, err := org.OpenSeat(ctx, tx, f.op, ann.ID, "cursor", 4000, day)
		return err
	})
	if !errors.Is(err, org.ErrInvalid) {
		t.Fatalf("seat of a tool that is off: got %v, want invalid", err)
	}

	var seat org.Seat
	f.in(t, func(tx pgx.Tx) error {
		if err := org.EnableTool(ctx, tx, f.op, "cursor"); err != nil {
			return err
		}
		if err := org.EnableTool(ctx, tx, f.op, "cursor"); err != nil { // enabling twice is fine
			return err
		}
		var err error
		seat, err = org.OpenSeat(ctx, tx, f.op, ann.ID, "cursor", 4000, day)
		return err
	})
	err = f.d.InOrg(ctx, f.org.ID, func(tx pgx.Tx) error {
		_, err := org.OpenSeat(ctx, tx, f.op, ann.ID, "cursor", 4000, day)
		return err
	})
	if !errors.Is(err, org.ErrConflict) {
		t.Errorf("second open seat of one tool: got %v, want a conflict", err)
	}
	f.in(t, func(tx pgx.Tx) error { return org.CloseSeat(ctx, tx, f.op, seat.ID, day.AddDate(0, 0, 9)) })
	f.in(t, func(tx pgx.Tx) error {
		_, err := org.OpenSeat(ctx, tx, f.op, ann.ID, "cursor", 4000, day.AddDate(0, 0, 10))
		return err
	})
}

func TestAuditLogIsChainedAndAppendOnly(t *testing.T) {
	f := newFixture(t, "acme", nil)
	for _, e := range []string{"a@acme.test", "b@acme.test", "c@acme.test"} {
		f.member(t, e, f.root.ID)
	}

	f.in(t, func(tx pgx.Tx) error {
		bad, err := audit.Verify(ctx, tx, f.org.ID)
		if err != nil {
			return err
		}
		if bad != nil {
			t.Errorf("a fresh chain reports a break at %d", *bad)
		}
		recs, err := audit.List(ctx, tx, f.org.ID, 100, 0)
		if err != nil {
			return err
		}
		// One unit.create and three member.create entries, newest first.
		if len(recs) != 4 || recs[0].Seq != 4 || recs[3].Action != "unit.create" {
			t.Errorf("unexpected log: %+v", recs)
		}
		return nil
	})

	t.Run("the application cannot change or delete an entry", func(t *testing.T) {
		for _, q := range []string{"UPDATE audit_log SET action = 'x'", "DELETE FROM audit_log", "TRUNCATE audit_log"} {
			err := f.d.InOrg(ctx, f.org.ID, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, q)
				return err
			})
			if err == nil {
				t.Errorf("%q was allowed", q)
			}
		}
	})

	t.Run("a change made behind the application's back breaks the chain", func(t *testing.T) {
		// The schema owner can switch the trigger off. The chain then shows where the log was changed.
		pool := f.d.Pool()
		for _, q := range []string{
			"ALTER TABLE audit_log DISABLE TRIGGER audit_log_no_change",
			"UPDATE audit_log SET target_id = 'forged' WHERE seq = 2",
			"ALTER TABLE audit_log ENABLE TRIGGER audit_log_no_change",
		} {
			if _, err := pool.Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		f.in(t, func(tx pgx.Tx) error {
			bad, err := audit.Verify(ctx, tx, f.org.ID)
			if err != nil {
				return err
			}
			if bad == nil || *bad != 2 {
				t.Errorf("verify reported %v, want a break at 2", bad)
			}
			return nil
		})
	})

	t.Run("a removed entry breaks the chain", func(t *testing.T) {
		g := newFixture(t, "birch", f.d)
		for _, e := range []string{"a@birch.test", "b@birch.test"} {
			g.member(t, e, g.root.ID)
		}
		pool := f.d.Pool()
		for _, q := range []string{
			"ALTER TABLE audit_log DISABLE TRIGGER audit_log_no_change",
			"DELETE FROM audit_log WHERE seq = 2 AND org_id = '" + g.org.ID + "'",
			"ALTER TABLE audit_log ENABLE TRIGGER audit_log_no_change",
		} {
			if _, err := pool.Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		g.in(t, func(tx pgx.Tx) error {
			bad, err := audit.Verify(ctx, tx, g.org.ID)
			if err != nil {
				return err
			}
			if bad == nil || *bad != 2 {
				t.Errorf("verify reported %v, want a break at 2", bad)
			}
			return nil
		})
	})

	t.Run("an entry needs an actor and cannot be written for another organization", func(t *testing.T) {
		err := f.d.InOrg(ctx, f.org.ID, func(tx pgx.Tx) error {
			_, err := audit.Append(ctx, tx, f.org.ID, audit.Entry{Action: "x", TargetType: "t", TargetID: "1"})
			return err
		})
		if err == nil {
			t.Error("an entry without an actor was accepted")
		}
		other := newFixture(t, "cedar", f.d)
		err = f.d.InOrg(ctx, f.org.ID, func(tx pgx.Tx) error {
			_, err := audit.Append(ctx, tx, other.org.ID, audit.Entry{Actor: audit.System("t"), Action: "x", TargetType: "t", TargetID: "1"})
			return err
		})
		if err == nil {
			t.Error("an entry for another organization was accepted")
		}
	})
}

func TestAuditEntriesRollBackWithTheirChange(t *testing.T) {
	f := newFixture(t, "acme", nil)
	_ = f.d.InOrg(ctx, f.org.ID, func(tx pgx.Tx) error {
		if _, err := org.CreateMember(ctx, tx, f.op, org.MemberInput{Email: "x@acme.test", Name: "X", UnitID: f.root.ID}); err != nil {
			return err
		}
		return errors.New("abort")
	})
	f.in(t, func(tx pgx.Tx) error {
		recs, err := audit.List(ctx, tx, f.org.ID, 100, 0)
		if err != nil {
			return err
		}
		if len(recs) != 1 { // only the root unit
			t.Errorf("rolled back change left %d audit entries", len(recs))
		}
		return nil
	})
}
