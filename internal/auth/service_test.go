package auth_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/auth"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/testdb"
)

var ctx = context.Background()

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

type env struct {
	d     *db.DB
	svc   *auth.Service
	clock *clock
	org   org.Organization
	ann   org.Member
	unit  org.Unit
	op    org.Op
}

func newEnv(t *testing.T) *env {
	t.Helper()
	d := testdb.New(t)
	o, err := org.CreateOrganization(ctx, d, "acme", "Acme", "USD")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{d: d, org: o, clock: &clock{t: time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)}}
	e.svc = auth.NewService(d)
	e.svc.Now = e.clock.now
	e.op = org.Op{OrgID: o.ID, Actor: audit.System("test")}
	if err := d.InOrg(ctx, o.ID, func(tx pgx.Tx) error {
		var err error
		if e.unit, err = org.CreateUnit(ctx, tx, e.op, org.UnitInput{Name: "Company", Kind: "company"}); err != nil {
			return err
		}
		e.ann, err = org.CreateMember(ctx, tx, e.op, org.MemberInput{Email: "ann@acme.test", Name: "Ann", UnitID: e.unit.ID})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestEmailLinkSignsInOnce(t *testing.T) {
	e := newEnv(t)
	token, m, ok, err := e.svc.RequestLink(ctx, e.org.ID, " Ann@ACME.test ")
	if err != nil || !ok || m.ID != e.ann.ID {
		t.Fatalf("request: %v %v %v", m, ok, err)
	}
	sess, cookie, err := e.svc.ConsumeLink(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	if sess.MemberID != e.ann.ID || sess.Method != auth.MethodEmail || cookie == "" || sess.CSRF == "" {
		t.Errorf("session: %+v", sess)
	}
	if _, _, err := e.svc.ConsumeLink(ctx, token); !errors.Is(err, auth.ErrBadToken) {
		t.Errorf("a link worked twice: %v", err)
	}
	got, ident, err := e.svc.Lookup(ctx, cookie)
	if err != nil || got.ID != sess.ID || ident.MemberID != e.ann.ID {
		t.Errorf("lookup: %+v %+v %v", got, ident, err)
	}
}

func TestLinkRefusals(t *testing.T) {
	e := newEnv(t)

	t.Run("an unknown email gets no link", func(t *testing.T) {
		_, _, ok, err := e.svc.RequestLink(ctx, e.org.ID, "nobody@acme.test")
		if err != nil || ok {
			t.Errorf("ok=%v err=%v", ok, err)
		}
	})
	t.Run("an expired link fails", func(t *testing.T) {
		token, _, _, _ := e.svc.RequestLink(ctx, e.org.ID, "ann@acme.test")
		e.clock.advance(16 * time.Minute)
		if _, _, err := e.svc.ConsumeLink(ctx, token); !errors.Is(err, auth.ErrBadToken) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("malformed, unknown and foreign tokens fail the same way", func(t *testing.T) {
		for _, tok := range []string{"", "x", e.org.ID + ".short", e.org.ID + "." + string(make([]byte, 43)),
			"00000000-0000-0000-0000-000000000000.aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"} {
			if _, _, err := e.svc.ConsumeLink(ctx, tok); !errors.Is(err, auth.ErrBadToken) {
				t.Errorf("%q: got %v", tok, err)
			}
		}
	})
	t.Run("a member can only ask for a few links an hour", func(t *testing.T) {
		e := newEnv(t)
		for i := 0; i < 5; i++ {
			if _, _, ok, _ := e.svc.RequestLink(ctx, e.org.ID, "ann@acme.test"); !ok {
				t.Fatalf("request %d refused", i+1)
			}
		}
		if _, _, ok, _ := e.svc.RequestLink(ctx, e.org.ID, "ann@acme.test"); ok {
			t.Error("a sixth link in an hour was made")
		}
		e.clock.advance(61 * time.Minute)
		if _, _, ok, _ := e.svc.RequestLink(ctx, e.org.ID, "ann@acme.test"); !ok {
			t.Error("the limit did not lift after an hour")
		}
	})
	t.Run("an inactive member gets no link and an open link stops working", func(t *testing.T) {
		e := newEnv(t)
		token, _, _, _ := e.svc.RequestLink(ctx, e.org.ID, "ann@acme.test")
		inactive := "inactive"
		if err := e.d.InOrg(ctx, e.org.ID, func(tx pgx.Tx) error {
			_, err := org.UpdateMember(ctx, tx, e.op, e.ann.ID, org.MemberPatch{Status: &inactive})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.svc.ConsumeLink(ctx, token); !errors.Is(err, auth.ErrBadToken) {
			t.Errorf("link of an inactive member: %v", err)
		}
		if _, _, ok, _ := e.svc.RequestLink(ctx, e.org.ID, "ann@acme.test"); ok {
			t.Error("a link was made for an inactive member")
		}
	})
	t.Run("a link only works in its own organization", func(t *testing.T) {
		other, err := org.CreateOrganization(ctx, e.d, "birch", "Birch", "USD")
		if err != nil {
			t.Fatal(err)
		}
		if _, _, ok, _ := e.svc.RequestLink(ctx, other.ID, "ann@acme.test"); ok {
			t.Error("organization birch made a link for acme's member")
		}
	})
}

func TestSessionLifetime(t *testing.T) {
	e := newEnv(t)
	start := func() (auth.Session, string) {
		token, _, _, _ := e.svc.RequestLink(ctx, e.org.ID, "ann@acme.test")
		s, c, err := e.svc.ConsumeLink(ctx, token)
		if err != nil {
			t.Fatal(err)
		}
		return s, c
	}

	t.Run("idle sessions end", func(t *testing.T) {
		_, cookie := start()
		e.clock.advance(119 * time.Minute)
		if _, _, err := e.svc.Lookup(ctx, cookie); err != nil {
			t.Fatalf("just inside the idle limit: %v", err)
		}
		e.clock.advance(121 * time.Minute)
		if _, _, err := e.svc.Lookup(ctx, cookie); !errors.Is(err, auth.ErrBadToken) {
			t.Errorf("past the idle limit: %v", err)
		}
	})
	t.Run("use keeps a session alive, but not past the absolute limit", func(t *testing.T) {
		_, cookie := start()
		for i := 0; i < 11; i++ {
			e.clock.advance(time.Hour)
			if _, _, err := e.svc.Lookup(ctx, cookie); err != nil {
				t.Fatalf("hour %d: %v", i+1, err)
			}
		}
		e.clock.advance(61 * time.Minute)
		if _, _, err := e.svc.Lookup(ctx, cookie); !errors.Is(err, auth.ErrBadToken) {
			t.Errorf("past 12 hours: %v", err)
		}
	})
	t.Run("signing out ends the session", func(t *testing.T) {
		s, cookie := start()
		if err := e.svc.Revoke(ctx, s); err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.svc.Lookup(ctx, cookie); !errors.Is(err, auth.ErrBadToken) {
			t.Errorf("after revoke: %v", err)
		}
		if err := e.svc.Revoke(ctx, s); err != nil {
			t.Errorf("revoking twice: %v", err)
		}
	})
	t.Run("a tampered cookie fails", func(t *testing.T) {
		_, cookie := start()
		if _, _, err := e.svc.Lookup(ctx, cookie+"x"); !errors.Is(err, auth.ErrBadToken) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("the CSRF token is checked in constant time and must match", func(t *testing.T) {
		s, _ := start()
		if !s.CSRFMatches(s.CSRF) || s.CSRFMatches("") || s.CSRFMatches(s.CSRF+"x") {
			t.Error("CSRFMatches is wrong")
		}
	})
	t.Run("only a hash of the secret is stored", func(t *testing.T) {
		token, _, _, _ := e.svc.RequestLink(ctx, e.org.ID, "ann@acme.test")
		_ = e.d.InOrg(ctx, e.org.ID, func(tx pgx.Tx) error {
			var n int
			// The secret is the part of the token after the organization id.
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM login_tokens WHERE encode(token_hash, 'escape') LIKE '%' || $1 || '%'",
				token[37:]).Scan(&n); err != nil {
				return err
			}
			if n != 0 {
				t.Error("a token secret is stored in the clear")
			}
			return nil
		})
	})
}
