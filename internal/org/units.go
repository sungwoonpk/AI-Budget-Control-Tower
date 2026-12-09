package org

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
)

// Unit is a node in the company tree.
type Unit struct {
	ID                  string  `json:"id"`
	ParentID            *string `json:"parent_id"`
	Name                string  `json:"name"`
	Kind                string  `json:"kind"`
	CostCenter          *string `json:"cost_center"`
	EffectiveCostCenter *string `json:"effective_cost_center"`
}

// UnitInput is what a caller provides to create a unit.
type UnitInput struct {
	ParentID   *string
	Name       string
	Kind       string
	CostCenter *string
}

// ListUnits returns the whole tree flat, ordered by name, with each unit's effective cost center (its own, or the
// nearest ancestor's).
func ListUnits(ctx context.Context, tx pgx.Tx) ([]Unit, error) {
	rows, err := tx.Query(ctx, `
		WITH RECURSIVE up AS (
			SELECT id AS origin, parent_id, cost_center, 0 AS depth FROM org_units
			UNION ALL
			SELECT up.origin, p.parent_id, p.cost_center, up.depth + 1
			FROM org_units p JOIN up ON p.id = up.parent_id
		)
		SELECT u.id::text, u.parent_id::text, u.name, u.kind, u.cost_center,
		       (SELECT cost_center FROM up WHERE up.origin = u.id AND up.cost_center IS NOT NULL
		        ORDER BY depth LIMIT 1)
		FROM org_units u ORDER BY u.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Unit{}
	for rows.Next() {
		var u Unit
		if err := rows.Scan(&u.ID, &u.ParentID, &u.Name, &u.Kind, &u.CostCenter, &u.EffectiveCostCenter); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// GetUnit returns one unit.
func GetUnit(ctx context.Context, tx pgx.Tx, id string) (Unit, error) {
	var u Unit
	err := tx.QueryRow(ctx, "SELECT id::text, parent_id::text, name, kind, cost_center FROM org_units WHERE id = $1::uuid", id).
		Scan(&u.ID, &u.ParentID, &u.Name, &u.Kind, &u.CostCenter)
	return u, mapErr(err)
}

// Subtree returns the id of the unit and of every unit below it.
func Subtree(ctx context.Context, tx pgx.Tx, id string) ([]string, error) {
	rows, err := tx.Query(ctx, `
		WITH RECURSIVE t AS (
			SELECT id FROM org_units WHERE id = $1::uuid
			UNION ALL
			SELECT u.id FROM org_units u JOIN t ON u.parent_id = t.id
		) SELECT id::text FROM t`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// CreateUnit adds a unit under a parent. The first unit of an organization has no parent and is its company.
func CreateUnit(ctx context.Context, tx pgx.Tx, op Op, in UnitInput) (Unit, error) {
	if in.Kind == "" {
		in.Kind = "team"
	}
	in.Name = strings.TrimSpace(in.Name)
	u := Unit{ParentID: in.ParentID, Name: in.Name, Kind: in.Kind, CostCenter: in.CostCenter}
	err := tx.QueryRow(ctx, `
		INSERT INTO org_units (org_id, parent_id, name, kind, cost_center)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5) RETURNING id::text`,
		op.OrgID, in.ParentID, in.Name, in.Kind, in.CostCenter).Scan(&u.ID)
	if err != nil {
		return Unit{}, mapErr(err)
	}
	_, err = audit.Append(ctx, tx, op.OrgID, audit.Entry{Actor: op.Actor, Action: "unit.create",
		TargetType: "unit", TargetID: u.ID, After: u})
	return u, err
}

// UnitPatch lists the fields to change; nil leaves a field alone. To clear a cost center, set ClearCostCenter.
type UnitPatch struct {
	Name            *string
	ParentID        *string
	CostCenter      *string
	ClearCostCenter bool
}

// UpdateUnit renames, moves or relabels a unit. Moving a unit under its own descendant is refused by the database.
func UpdateUnit(ctx context.Context, tx pgx.Tx, op Op, id string, p UnitPatch) (Unit, error) {
	var before Unit
	err := tx.QueryRow(ctx, `SELECT id::text, parent_id::text, name, kind, cost_center FROM org_units
		WHERE id = $1::uuid FOR UPDATE`, id).Scan(&before.ID, &before.ParentID, &before.Name, &before.Kind, &before.CostCenter)
	if err != nil {
		return Unit{}, mapErr(err)
	}
	after := before
	if p.Name != nil {
		n := strings.TrimSpace(*p.Name)
		after.Name = n
	}
	if p.ParentID != nil {
		if before.ParentID == nil {
			return Unit{}, ErrInvalid
		}
		after.ParentID = p.ParentID
	}
	if p.ClearCostCenter {
		after.CostCenter = nil
	} else if p.CostCenter != nil {
		after.CostCenter = p.CostCenter
	}
	_, err = tx.Exec(ctx, "UPDATE org_units SET name = $2, parent_id = $3::uuid, cost_center = $4 WHERE id = $1::uuid",
		id, after.Name, after.ParentID, after.CostCenter)
	if err != nil {
		return Unit{}, mapErr(err)
	}
	_, err = audit.Append(ctx, tx, op.OrgID, audit.Entry{Actor: op.Actor, Action: "unit.update",
		TargetType: "unit", TargetID: id, Before: before, After: after})
	return after, err
}
