package ingest

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
)

// Kinds of identity handle.
const (
	KindEmail       = "email"
	KindAccountUUID = "account_uuid"
	KindDevice      = "device"
)

// KeyOf is the strongest handle a record gives, as "kind:value": the email if there is one, else the account id,
// else the device. A record with none is filed under "device:unknown" so that it still counts and can be assigned.
func KeyOf(r Record) string {
	switch {
	case r.Email != "":
		return KindEmail + ":" + r.Email
	case r.AccountUUID != "":
		return KindAccountUUID + ":" + r.AccountUUID
	case r.Device != "":
		return KindDevice + ":" + r.Device
	}
	return KindDevice + ":unknown"
}

// splitKey is the reverse of KeyOf.
func splitKey(key string) (kind, value string, ok bool) {
	kind, value, ok = strings.Cut(key, ":")
	if !ok || value == "" || (kind != KindEmail && kind != KindAccountUUID && kind != KindDevice) {
		return "", "", false
	}
	return kind, value, true
}

// resolver answers "which member is this?" for a batch, remembering what it asked.
type resolver struct {
	tx      pgx.Tx
	members map[string]string // email -> member id ("" when none)
	links   map[string]string // "kind:value" -> member id ("" when none)
}

func newResolver(tx pgx.Tx) *resolver {
	return &resolver{tx: tx, members: map[string]string{}, links: map[string]string{}}
}

func (r *resolver) memberByEmail(ctx context.Context, email string) (string, error) {
	if id, ok := r.members[email]; ok {
		return id, nil
	}
	var id string
	err := r.tx.QueryRow(ctx, `SELECT id::text FROM members WHERE email = $1`, email).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		id, err = "", nil
	}
	r.members[email] = id
	return id, err
}

func (r *resolver) memberByLink(ctx context.Context, kind, value string) (string, error) {
	k := kind + ":" + value
	if id, ok := r.links[k]; ok {
		return id, nil
	}
	var id string
	err := r.tx.QueryRow(ctx, `SELECT member_id::text FROM identity_links WHERE kind = $1 AND value = $2`, kind, value).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		id, err = "", nil
	}
	r.links[k] = id
	return id, err
}

// resolve finds the member a record belongs to, or "" when none matches: the email of a member first, then a link
// made for the email, the account id or the device.
func (r *resolver) resolve(ctx context.Context, rec Record) (string, error) {
	if rec.Email != "" {
		if id, err := r.memberByEmail(ctx, rec.Email); id != "" || err != nil {
			return id, err
		}
		if id, err := r.memberByLink(ctx, KindEmail, rec.Email); id != "" || err != nil {
			return id, err
		}
	}
	if rec.AccountUUID != "" {
		if id, err := r.memberByLink(ctx, KindAccountUUID, rec.AccountUUID); id != "" || err != nil {
			return id, err
		}
	}
	if rec.Device != "" {
		return r.memberByLink(ctx, KindDevice, rec.Device)
	}
	return "", nil
}

// learnAccount remembers that an account id belongs to the member a record's email matched, so that later records
// from the same account without an email still find them. A device id is not learned: one machine can have several
// people on it.
func (r *resolver) learnAccount(ctx context.Context, rec Record, memberID string) error {
	if rec.Email == "" || rec.AccountUUID == "" || memberID == "" {
		return nil
	}
	k := KindAccountUUID + ":" + rec.AccountUUID
	if r.links[k] != "" {
		return nil
	}
	tag, err := r.tx.Exec(ctx, `INSERT INTO identity_links (org_id, kind, value, member_id, origin)
		VALUES (current_org(), $1, $2, $3::uuid, 'auto') ON CONFLICT (org_id, kind, value) DO NOTHING`,
		KindAccountUUID, rec.AccountUUID, memberID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		r.links[k] = memberID
	}
	return nil
}

// Unmatched is an identity no member matched, with the usage waiting on it.
type Unmatched struct {
	Key       string    `json:"identity_key"`
	Status    string    `json:"status"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	Records   int64     `json:"records"`
	Tokens    int64     `json:"tokens"`
	CostMicro int64     `json:"cost_micros"`
	Tools     []string  `json:"tools"`
}

// ListUnmatched returns the queue, largest spend first.
func ListUnmatched(ctx context.Context, tx pgx.Tx) ([]Unmatched, error) {
	rows, err := tx.Query(ctx, `
		SELECT u.identity_key, u.status, u.first_seen, u.last_seen, count(r.*),
		       COALESCE(sum(r.input_tokens + r.output_tokens + r.cache_read_tokens + r.cache_write_tokens + r.reasoning_tokens), 0)::bigint,
		       COALESCE(sum(r.cost_micros), 0)::bigint, COALESCE(array_agg(DISTINCT r.tool_id) FILTER (WHERE r.tool_id IS NOT NULL), '{}')
		FROM unmatched_identities u
		LEFT JOIN usage_records r ON r.org_id = u.org_id AND r.identity_key = u.identity_key AND r.member_id IS NULL
		GROUP BY u.id
		ORDER BY 7 DESC, u.first_seen, u.identity_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Unmatched{}
	for rows.Next() {
		var u Unmatched
		if err := rows.Scan(&u.Key, &u.Status, &u.FirstSeen, &u.LastSeen, &u.Records, &u.Tokens, &u.CostMicro, &u.Tools); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// moveUsage points every record with the identity key at the member (or back at nobody, with memberID "") and
// rebuilds the rollups for the hours that held them.
func moveUsage(ctx context.Context, tx pgx.Tx, orgID, key, fromMember, toMember string) (int, error) {
	rows, err := tx.Query(ctx, `
		UPDATE usage_records SET member_id = NULLIF($3, '')::uuid
		WHERE identity_key = $1 AND member_id IS NOT DISTINCT FROM NULLIF($2, '')::uuid
		RETURNING date_trunc('hour', occurred_at AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'`, key, fromMember, toMember)
	if err != nil {
		return 0, err
	}
	var hours []time.Time
	n := 0
	for rows.Next() {
		var h time.Time
		if err := rows.Scan(&h); err != nil {
			rows.Close()
			return 0, err
		}
		hours = append(hours, h)
		n++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return n, Recompute(ctx, tx, orgID, hours)
}

// MapIdentity says that an unmatched identity is a member. The usage moves to them, the identity leaves the queue,
// and later records with the same handle match without asking again.
func MapIdentity(ctx context.Context, tx pgx.Tx, op org.Op, key, memberID string) (moved int, err error) {
	kind, value, ok := splitKey(key)
	if !ok || !db.IsUUID(memberID) {
		return 0, org.ErrInvalid
	}
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM unmatched_identities WHERE identity_key = $1 FOR UPDATE`, key).Scan(&status); err != nil {
		return 0, org.MapError(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO identity_links (org_id, kind, value, member_id, origin, created_by)
		VALUES ($1::uuid, $2, $3, $4::uuid, 'admin', NULLIF($5, '')::uuid)`,
		op.OrgID, kind, value, memberID, op.Actor.MemberID); err != nil {
		return 0, org.MapError(err)
	}
	if moved, err = moveUsage(ctx, tx, op.OrgID, key, "", memberID); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM unmatched_identities WHERE identity_key = $1`, key); err != nil {
		return 0, err
	}
	_, err = audit.Append(ctx, tx, op.OrgID, audit.Entry{Actor: op.Actor, Action: "identity.map",
		TargetType: "identity", TargetID: key, After: map[string]any{"member_id": memberID, "records_moved": moved}})
	return moved, err
}

// UnmapIdentity undoes a mapping made by an administrator: the link goes, the member's records with that handle go
// back to the queue, and the identity waits for a better answer.
func UnmapIdentity(ctx context.Context, tx pgx.Tx, op org.Op, key string) (moved int, err error) {
	kind, value, ok := splitKey(key)
	if !ok {
		return 0, org.ErrInvalid
	}
	var memberID string
	err = tx.QueryRow(ctx, `DELETE FROM identity_links WHERE kind = $1 AND value = $2 AND origin = 'admin'
		RETURNING member_id::text`, kind, value).Scan(&memberID)
	if err != nil {
		return 0, org.MapError(err)
	}
	if moved, err = moveUsage(ctx, tx, op.OrgID, key, memberID, ""); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO unmatched_identities (org_id, identity_key, first_seen, last_seen)
		SELECT $1::uuid, $2, COALESCE(min(occurred_at), now()), COALESCE(max(occurred_at), now())
		FROM usage_records WHERE identity_key = $2
		ON CONFLICT (org_id, identity_key) DO NOTHING`, op.OrgID, key); err != nil {
		return 0, err
	}
	_, err = audit.Append(ctx, tx, op.OrgID, audit.Entry{Actor: op.Actor, Action: "identity.unmap",
		TargetType: "identity", TargetID: key, Before: map[string]any{"member_id": memberID}, After: map[string]any{"records_moved": moved}})
	return moved, err
}

// SetIdentityStatus ignores an unmatched identity (stops it asking for attention) or reopens it. Its usage keeps
// counting against the organization either way.
func SetIdentityStatus(ctx context.Context, tx pgx.Tx, op org.Op, key, status string) error {
	if status != "open" && status != "ignored" {
		return org.ErrInvalid
	}
	tag, err := tx.Exec(ctx, `UPDATE unmatched_identities SET status = $2 WHERE identity_key = $1`, key, status)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return org.ErrNotFound
	}
	_, err = audit.Append(ctx, tx, op.OrgID, audit.Entry{Actor: op.Actor, Action: "identity." + status,
		TargetType: "identity", TargetID: key})
	return err
}

// Reconcile moves the usage of queued identities that a member now matches, for example because the member was
// added to the directory after their first records arrived. It returns how many identities were resolved.
func Reconcile(ctx context.Context, tx pgx.Tx, orgID string) (int, error) {
	rows, err := tx.Query(ctx, `SELECT identity_key FROM unmatched_identities`)
	if err != nil {
		return 0, err
	}
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return 0, err
		}
		keys = append(keys, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	res := newResolver(tx)
	resolved := 0
	for _, key := range keys {
		kind, value, ok := splitKey(key)
		if !ok {
			continue
		}
		rec := Record{}
		switch kind {
		case KindEmail:
			rec.Email = value
		case KindAccountUUID:
			rec.AccountUUID = value
		case KindDevice:
			rec.Device = value
		}
		memberID, err := res.resolve(ctx, rec)
		if err != nil {
			return resolved, err
		}
		if memberID == "" {
			continue
		}
		if _, err := moveUsage(ctx, tx, orgID, key, "", memberID); err != nil {
			return resolved, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM unmatched_identities WHERE identity_key = $1`, key); err != nil {
			return resolved, err
		}
		if _, err := audit.Append(ctx, tx, orgID, audit.Entry{Actor: audit.System("ingest"), Action: "identity.resolve",
			TargetType: "identity", TargetID: key, After: map[string]any{"member_id": memberID}}); err != nil {
			return resolved, err
		}
		resolved++
	}
	return resolved, nil
}
