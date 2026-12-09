package org

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
)

// Seat is a fixed monthly license of one tool held by one member.
type Seat struct {
	ID               string     `json:"id"`
	MemberID         string     `json:"member_id"`
	ToolID           string     `json:"tool_id"`
	MonthlyCostCents int        `json:"monthly_cost_cents"`
	StartedOn        time.Time  `json:"started_on"`
	EndedOn          *time.Time `json:"ended_on"`
}

// ListSeats returns seats, optionally of one member (empty memberID means all), open seats first.
func ListSeats(ctx context.Context, tx pgx.Tx, memberID string) ([]Seat, error) {
	var mid *string
	if memberID != "" {
		mid = &memberID
	}
	rows, err := tx.Query(ctx, `
		SELECT id::text, member_id::text, tool_id, monthly_cost_cents, started_on, ended_on FROM seats
		WHERE $1::uuid IS NULL OR member_id = $1::uuid
		ORDER BY (ended_on IS NOT NULL), tool_id, started_on, id`, mid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Seat{}
	for rows.Next() {
		var s Seat
		if err := rows.Scan(&s.ID, &s.MemberID, &s.ToolID, &s.MonthlyCostCents, &s.StartedOn, &s.EndedOn); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// OpenSeat gives a member a seat of a tool the organization has enabled.
func OpenSeat(ctx context.Context, tx pgx.Tx, op Op, memberID, toolID string, monthlyCostCents int, startedOn time.Time) (Seat, error) {
	s := Seat{MemberID: memberID, ToolID: toolID, MonthlyCostCents: monthlyCostCents, StartedOn: startedOn}
	err := tx.QueryRow(ctx, `
		INSERT INTO seats (org_id, member_id, tool_id, monthly_cost_cents, started_on)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5) RETURNING id::text`,
		op.OrgID, memberID, toolID, monthlyCostCents, startedOn).Scan(&s.ID)
	if err != nil {
		return Seat{}, mapErr(err)
	}
	_, err = audit.Append(ctx, tx, op.OrgID, audit.Entry{Actor: op.Actor, Action: "seat.open",
		TargetType: "seat", TargetID: s.ID, After: s})
	return s, err
}

// CloseSeat ends an open seat on the given day.
func CloseSeat(ctx context.Context, tx pgx.Tx, op Op, seatID string, endedOn time.Time) error {
	var s Seat
	err := tx.QueryRow(ctx, `SELECT id::text, member_id::text, tool_id, monthly_cost_cents, started_on, ended_on
		FROM seats WHERE id = $1::uuid FOR UPDATE`, seatID).
		Scan(&s.ID, &s.MemberID, &s.ToolID, &s.MonthlyCostCents, &s.StartedOn, &s.EndedOn)
	if err != nil {
		return mapErr(err)
	}
	if s.EndedOn != nil {
		return ErrConflict
	}
	if _, err := tx.Exec(ctx, "UPDATE seats SET ended_on = $2 WHERE id = $1::uuid", seatID, endedOn); err != nil {
		return mapErr(err)
	}
	after := s
	after.EndedOn = &endedOn
	_, err = audit.Append(ctx, tx, op.OrgID, audit.Entry{Actor: op.Actor, Action: "seat.close",
		TargetType: "seat", TargetID: seatID, Before: s, After: after})
	return err
}
