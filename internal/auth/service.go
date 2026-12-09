package auth

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
)

// Method says how a session was started.
const (
	MethodEmail = "email"
	MethodOIDC  = "oidc"
)

// Service holds sign-in links and sessions. Times come from Now so tests can move the clock.
type Service struct {
	DB  *db.DB
	Now func() time.Time

	LinkTTL      time.Duration // how long an emailed link works
	SessionTTL   time.Duration // absolute lifetime of a session
	IdleTTL      time.Duration // a session unused this long ends
	LinksPerHour int           // email links one member can request in an hour
}

// NewService returns a service with the defaults: links last 15 minutes, sessions 12 hours or 2 hours idle, and five
// links an hour per member.
func NewService(d *db.DB) *Service {
	return &Service{DB: d, Now: time.Now, LinkTTL: 15 * time.Minute, SessionTTL: 12 * time.Hour,
		IdleTTL: 2 * time.Hour, LinksPerHour: 5}
}

// Session is a signed-in browser.
type Session struct {
	ID        string
	OrgID     string
	MemberID  string
	CSRF      string
	Method    string
	ExpiresAt time.Time
}

// RequestLink creates a sign-in link for the member with this email, if there is an active one and they have not
// asked too often. ok is false when no link was made; callers must answer the same way either way so the response
// does not reveal which emails exist.
func (s *Service) RequestLink(ctx context.Context, orgID, email string) (token string, member org.Member, ok bool, err error) {
	now := s.Now()
	err = s.DB.InOrg(ctx, orgID, func(tx pgx.Tx) error {
		m, err := org.MemberByEmail(ctx, tx, email)
		if errors.Is(err, org.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if m.Status != "active" {
			return nil
		}
		var recent int
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM login_tokens WHERE member_id = $1::uuid AND created_at > $2",
			m.ID, now.Add(-time.Hour)).Scan(&recent); err != nil {
			return err
		}
		if recent >= s.LinksPerHour {
			return nil
		}
		secret, err := newSecret()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO login_tokens (org_id, member_id, token_hash, created_at, expires_at)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5)`, orgID, m.ID, hashSecret(secret), now, now.Add(s.LinkTTL)); err != nil {
			return err
		}
		token, member, ok = formatToken(orgID, secret), m, true
		return nil
	})
	return token, member, ok, err
}

// ConsumeLink exchanges a sign-in link for a session. A link works once.
func (s *Service) ConsumeLink(ctx context.Context, token string) (Session, string, error) {
	orgID, secret, err := parseToken(token)
	if err != nil {
		return Session{}, "", err
	}
	now := s.Now()
	var sess Session
	var cookie string
	err = s.DB.InOrg(ctx, orgID, func(tx pgx.Tx) error {
		var id, memberID string
		var expires time.Time
		var used *time.Time
		err := tx.QueryRow(ctx, `SELECT id::text, member_id::text, expires_at, used_at FROM login_tokens
			WHERE token_hash = $1 FOR UPDATE`, hashSecret(secret)).Scan(&id, &memberID, &expires, &used)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrBadToken
		}
		if err != nil {
			return err
		}
		if used != nil || !now.Before(expires) {
			return ErrBadToken
		}
		if _, err := tx.Exec(ctx, "UPDATE login_tokens SET used_at = $2 WHERE id = $1::uuid", id, now); err != nil {
			return err
		}
		m, err := org.GetMember(ctx, tx, memberID)
		if err != nil {
			return err
		}
		if m.Status != "active" {
			return ErrBadToken
		}
		sess, cookie, err = s.createSession(ctx, tx, orgID, memberID, MethodEmail)
		return err
	})
	if errors.Is(err, ErrBadToken) {
		return Session{}, "", ErrBadToken
	}
	return sess, cookie, err
}

// StartSession opens a session for an active member after the caller has proven who they are (single sign-on).
func (s *Service) StartSession(ctx context.Context, orgID, memberID, method string) (Session, string, error) {
	var sess Session
	var cookie string
	err := s.DB.InOrg(ctx, orgID, func(tx pgx.Tx) error {
		m, err := org.GetMember(ctx, tx, memberID)
		if err != nil {
			return err
		}
		if m.Status != "active" {
			return ErrBadToken
		}
		sess, cookie, err = s.createSession(ctx, tx, orgID, memberID, method)
		return err
	})
	return sess, cookie, err
}

func (s *Service) createSession(ctx context.Context, tx pgx.Tx, orgID, memberID, method string) (Session, string, error) {
	secret, err := newSecret()
	if err != nil {
		return Session{}, "", err
	}
	csrf, err := newSecret()
	if err != nil {
		return Session{}, "", err
	}
	now := s.Now()
	sess := Session{OrgID: orgID, MemberID: memberID, CSRF: csrf, Method: method, ExpiresAt: now.Add(s.SessionTTL)}
	err = tx.QueryRow(ctx, `INSERT INTO sessions (org_id, member_id, token_hash, csrf_token, auth_method, created_at,
		last_seen_at, expires_at) VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $6, $7) RETURNING id::text`,
		orgID, memberID, hashSecret(secret), csrf, method, now, sess.ExpiresAt).Scan(&sess.ID)
	if err != nil {
		return Session{}, "", err
	}
	if _, err := audit.Append(ctx, tx, orgID, audit.Entry{Actor: audit.Member(memberID), Action: "session.start",
		TargetType: "session", TargetID: sess.ID, After: map[string]string{"method": method}}); err != nil {
		return Session{}, "", err
	}
	return sess, formatToken(orgID, secret), nil
}

// touchEvery limits how often a busy session writes its last-seen time.
const touchEvery = time.Minute

// Lookup finds the session for a cookie value and loads the member's roles. Expired, idle, revoked and unknown
// sessions, and sessions of deactivated members, all give ErrBadToken.
func (s *Service) Lookup(ctx context.Context, cookie string) (Session, Identity, error) {
	orgID, secret, err := parseToken(cookie)
	if err != nil {
		return Session{}, Identity{}, err
	}
	now := s.Now()
	var sess Session
	var id Identity
	err = s.DB.InOrg(ctx, orgID, func(tx pgx.Tx) error {
		var lastSeen time.Time
		var revoked *time.Time
		var status string
		err := tx.QueryRow(ctx, `SELECT s.id::text, s.member_id::text, s.csrf_token, s.auth_method, s.expires_at,
			s.last_seen_at, s.revoked_at, m.status
			FROM sessions s JOIN members m ON m.id = s.member_id WHERE s.token_hash = $1`, hashSecret(secret)).
			Scan(&sess.ID, &sess.MemberID, &sess.CSRF, &sess.Method, &sess.ExpiresAt, &lastSeen, &revoked, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrBadToken
		}
		if err != nil {
			return err
		}
		if revoked != nil || status != "active" || !now.Before(sess.ExpiresAt) || now.Sub(lastSeen) > s.IdleTTL {
			return ErrBadToken
		}
		sess.OrgID = orgID
		if now.Sub(lastSeen) > touchEvery {
			if _, err := tx.Exec(ctx, "UPDATE sessions SET last_seen_at = $2 WHERE id = $1::uuid", sess.ID, now); err != nil {
				return err
			}
		}
		grants, err := org.GrantsOf(ctx, tx, sess.MemberID)
		if err != nil {
			return err
		}
		id = Identity{OrgID: orgID, MemberID: sess.MemberID, Grants: grants}
		return nil
	})
	if err != nil {
		return Session{}, Identity{}, err
	}
	return sess, id, nil
}

// Revoke ends a session.
func (s *Service) Revoke(ctx context.Context, sess Session) error {
	return s.DB.InOrg(ctx, sess.OrgID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE sessions SET revoked_at = $2 WHERE id = $1::uuid AND revoked_at IS NULL", sess.ID, s.Now())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		_, err = audit.Append(ctx, tx, sess.OrgID, audit.Entry{Actor: audit.Member(sess.MemberID), Action: "session.end",
			TargetType: "session", TargetID: sess.ID})
		return err
	})
}

// CSRFMatches reports whether a request's token equals the session's.
func (sess Session) CSRFMatches(got string) bool { return got != "" && equal(sess.CSRF, got) }
