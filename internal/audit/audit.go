// Package audit writes and reads the append-only, hash-chained audit log.
//
// Entries are written in the same transaction as the change they describe, so a change and its record commit or roll
// back together. Never put secrets, tokens or content in before or after.
package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Actor is who made a change: a member, or a named system actor such as the simulator or a command line tool.
type Actor struct {
	MemberID string
	Label    string
}

// System returns an actor that is not a member.
func System(label string) Actor { return Actor{Label: label} }

// Member returns an actor that is a member.
func Member(id string) Actor { return Actor{MemberID: id} }

// Entry is one change to record.
type Entry struct {
	Actor      Actor
	Action     string // for example "member.create"
	TargetType string
	TargetID   string
	Before     any
	After      any
}

// Record is a stored entry.
type Record struct {
	Seq        int64           `json:"seq"`
	At         time.Time       `json:"at"`
	ActorID    *string         `json:"actor_member_id"`
	ActorLabel *string         `json:"actor_label"`
	Action     string          `json:"action"`
	TargetType string          `json:"target_type"`
	TargetID   string          `json:"target_id"`
	Before     json.RawMessage `json:"before"`
	After      json.RawMessage `json:"after"`
	Hash       string          `json:"hash"`
}

// Append writes an entry and returns its sequence number. tx must be an organization scoped transaction (db.InOrg).
func Append(ctx context.Context, tx pgx.Tx, orgID string, e Entry) (int64, error) {
	if e.Actor.MemberID == "" && e.Actor.Label == "" {
		return 0, errors.New("audit: an entry needs an actor")
	}
	before, err := marshal(e.Before)
	if err != nil {
		return 0, fmt.Errorf("audit: before: %w", err)
	}
	after, err := marshal(e.After)
	if err != nil {
		return 0, fmt.Errorf("audit: after: %w", err)
	}
	var actor, label *string
	if e.Actor.MemberID != "" {
		actor = &e.Actor.MemberID
	}
	if e.Actor.Label != "" {
		label = &e.Actor.Label
	}
	var seq int64
	err = tx.QueryRow(ctx, "SELECT audit_append($1::uuid, $2::uuid, $3, $4, $5, $6, $7::jsonb, $8::jsonb)",
		orgID, actor, label, e.Action, e.TargetType, e.TargetID, before, after).Scan(&seq)
	return seq, err
}

func marshal(v any) ([]byte, error) {
	if v == nil {
		return nil, nil
	}
	return json.Marshal(v)
}

// Verify checks the chain. It returns the sequence number of the first entry that does not match, or nil when the
// whole chain is intact.
func Verify(ctx context.Context, tx pgx.Tx, orgID string) (*int64, error) {
	var bad *int64
	err := tx.QueryRow(ctx, "SELECT audit_verify($1::uuid)", orgID).Scan(&bad)
	return bad, err
}

// List returns entries newest first. beforeSeq, when above zero, returns only entries with a lower sequence number.
func List(ctx context.Context, tx pgx.Tx, orgID string, limit int, beforeSeq int64) ([]Record, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := tx.Query(ctx, `
		SELECT seq, at, actor_member_id::text, actor_label, action, target_type, target_id, before_state, after_state,
		       encode(hash, 'hex')
		FROM audit_log
		WHERE org_id = $1::uuid AND ($3 = 0 OR seq < $3)
		ORDER BY seq DESC LIMIT $2`, orgID, limit, beforeSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Record{}
	for rows.Next() {
		var r Record
		if err := rows.Scan(&r.Seq, &r.At, &r.ActorID, &r.ActorLabel, &r.Action, &r.TargetType, &r.TargetID,
			&r.Before, &r.After, &r.Hash); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
