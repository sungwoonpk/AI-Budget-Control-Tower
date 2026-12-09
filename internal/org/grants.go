package org

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
)

// Grant is a role held by a member, with an optional scope (the unit whose subtree the role covers).
type Grant struct {
	ID          string  `json:"id"`
	MemberID    string  `json:"member_id"`
	Role        string  `json:"role"`
	ScopeUnitID *string `json:"scope_unit_id"`
}

// lockOwners serializes changes that could remove the last owner.
func lockOwners(ctx context.Context, tx pgx.Tx, orgID string) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('owners:' || $1::text, 0))", orgID)
	return err
}

// requireAnotherOwner fails with ErrLastOwner unless an active owner other than excludeMemberID exists.
func requireAnotherOwner(ctx context.Context, tx pgx.Tx, excludeMemberID string) error {
	var others int
	err := tx.QueryRow(ctx, `
		SELECT count(*) FROM role_assignments r JOIN members m ON m.id = r.member_id
		WHERE r.role = 'owner' AND m.status = 'active' AND r.member_id <> $1::uuid`, excludeMemberID).Scan(&others)
	if err != nil {
		return err
	}
	if others == 0 {
		return ErrLastOwner
	}
	return nil
}

// GrantsOf returns the roles a member holds.
func GrantsOf(ctx context.Context, tx pgx.Tx, memberID string) ([]Grant, error) {
	rows, err := tx.Query(ctx, `SELECT id::text, member_id::text, role, scope_unit_id::text FROM role_assignments
		WHERE member_id = $1::uuid ORDER BY role, id`, memberID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Grant{}
	for rows.Next() {
		var g Grant
		if err := rows.Scan(&g.ID, &g.MemberID, &g.Role, &g.ScopeUnitID); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// ListGrants returns every grant in the organization.
func ListGrants(ctx context.Context, tx pgx.Tx) ([]Grant, error) {
	rows, err := tx.Query(ctx, `SELECT id::text, member_id::text, role, scope_unit_id::text FROM role_assignments
		ORDER BY member_id, role, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Grant{}
	for rows.Next() {
		var g Grant
		if err := rows.Scan(&g.ID, &g.MemberID, &g.Role, &g.ScopeUnitID); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// GrantRole gives a member a role. Granting the same role and scope twice returns ErrConflict.
func GrantRole(ctx context.Context, tx pgx.Tx, op Op, memberID, role string, scopeUnitID *string) (Grant, error) {
	g := Grant{MemberID: memberID, Role: role, ScopeUnitID: scopeUnitID}
	var grantedBy *string
	if op.Actor.MemberID != "" {
		grantedBy = &op.Actor.MemberID
	}
	err := tx.QueryRow(ctx, `
		INSERT INTO role_assignments (org_id, member_id, role, scope_unit_id, granted_by)
		VALUES ($1::uuid, $2::uuid, $3, $4::uuid, $5::uuid) RETURNING id::text`,
		op.OrgID, memberID, role, scopeUnitID, grantedBy).Scan(&g.ID)
	if err != nil {
		return Grant{}, mapErr(err)
	}
	_, err = audit.Append(ctx, tx, op.OrgID, audit.Entry{Actor: op.Actor, Action: "role.grant",
		TargetType: "member", TargetID: memberID, After: g})
	return g, err
}

// RevokeGrant removes a grant. Removing the last active owner is refused.
func RevokeGrant(ctx context.Context, tx pgx.Tx, op Op, grantID string) error {
	if err := lockOwners(ctx, tx, op.OrgID); err != nil {
		return err
	}
	var g Grant
	err := tx.QueryRow(ctx, `SELECT id::text, member_id::text, role, scope_unit_id::text FROM role_assignments
		WHERE id = $1::uuid FOR UPDATE`, grantID).Scan(&g.ID, &g.MemberID, &g.Role, &g.ScopeUnitID)
	if err != nil {
		return mapErr(err)
	}
	if g.Role == RoleOwner {
		if err := requireAnotherOwner(ctx, tx, g.MemberID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, "DELETE FROM role_assignments WHERE id = $1::uuid", grantID); err != nil {
		return mapErr(err)
	}
	_, err = audit.Append(ctx, tx, op.OrgID, audit.Entry{Actor: op.Actor, Action: "role.revoke",
		TargetType: "member", TargetID: g.MemberID, Before: g})
	return err
}
