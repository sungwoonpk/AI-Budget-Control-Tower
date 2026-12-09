package org

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
)

// Member is a person.
type Member struct {
	ID         string  `json:"id"`
	Email      string  `json:"email"`
	Name       string  `json:"name"`
	UnitID     string  `json:"unit_id"`
	ManagerID  *string `json:"manager_id"`
	Status     string  `json:"status"`
	ExternalID *string `json:"external_id,omitempty"`
}

// MemberInput is what a caller provides to add a member.
type MemberInput struct {
	Email      string
	Name       string
	UnitID     string
	ManagerID  *string
	ExternalID *string
	StartedOn  *time.Time
}

const memberColumns = "id::text, email, name, unit_id::text, manager_id::text, status, external_id"

func scanMember(row pgx.Row) (Member, error) {
	var m Member
	err := row.Scan(&m.ID, &m.Email, &m.Name, &m.UnitID, &m.ManagerID, &m.Status, &m.ExternalID)
	return m, err
}

// NormalizeEmail lower-cases and trims an address, the form every lookup and constraint uses.
func NormalizeEmail(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// GetMember returns a member by id.
func GetMember(ctx context.Context, tx pgx.Tx, id string) (Member, error) {
	m, err := scanMember(tx.QueryRow(ctx, "SELECT "+memberColumns+" FROM members WHERE id = $1::uuid", id))
	return m, mapErr(err)
}

// MemberByEmail returns a member by work email.
func MemberByEmail(ctx context.Context, tx pgx.Tx, email string) (Member, error) {
	m, err := scanMember(tx.QueryRow(ctx, "SELECT "+memberColumns+" FROM members WHERE email = $1", NormalizeEmail(email)))
	return m, mapErr(err)
}

// MemberFilter narrows ListMembers. UnitIDs limits to those units (nil means all). Limit defaults to 100, at most 500.
type MemberFilter struct {
	UnitIDs []string
	Status  string
	Limit   int
	Offset  int
}

// ListMembers returns members ordered by name, and the total that match the filter.
func ListMembers(ctx context.Context, tx pgx.Tx, f MemberFilter) ([]Member, int, error) {
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	where := "WHERE ($1::uuid[] IS NULL OR unit_id = ANY($1::uuid[])) AND ($2 = '' OR status = $2)"
	var total int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM members "+where, f.UnitIDs, f.Status).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := tx.Query(ctx, "SELECT "+memberColumns+" FROM members "+where+" ORDER BY name, id LIMIT $3 OFFSET $4",
		f.UnitIDs, f.Status, f.Limit, f.Offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Member{}
	for rows.Next() {
		m, err := scanMember(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, m)
	}
	return out, total, rows.Err()
}

// CreateMember adds a member.
func CreateMember(ctx context.Context, tx pgx.Tx, op Op, in MemberInput) (Member, error) {
	m := Member{Email: NormalizeEmail(in.Email), Name: strings.TrimSpace(in.Name), UnitID: in.UnitID,
		ManagerID: in.ManagerID, ExternalID: in.ExternalID, Status: "active"}
	err := tx.QueryRow(ctx, `
		INSERT INTO members (org_id, email, name, unit_id, manager_id, external_id, started_on)
		VALUES ($1::uuid, $2, $3, $4::uuid, $5::uuid, $6, $7) RETURNING id::text`,
		op.OrgID, m.Email, m.Name, m.UnitID, m.ManagerID, m.ExternalID, in.StartedOn).Scan(&m.ID)
	if err != nil {
		return Member{}, mapErr(err)
	}
	_, err = audit.Append(ctx, tx, op.OrgID, audit.Entry{Actor: op.Actor, Action: "member.create",
		TargetType: "member", TargetID: m.ID, After: m})
	return m, err
}

// MemberPatch lists the fields to change; nil leaves a field alone. ClearManager removes the manager.
type MemberPatch struct {
	Name         *string
	UnitID       *string
	ManagerID    *string
	ClearManager bool
	Status       *string
}

// UpdateMember changes a member. Deactivating the last active owner is refused.
func UpdateMember(ctx context.Context, tx pgx.Tx, op Op, id string, p MemberPatch) (Member, error) {
	before, err := scanMember(tx.QueryRow(ctx, "SELECT "+memberColumns+" FROM members WHERE id = $1::uuid FOR UPDATE", id))
	if err != nil {
		return Member{}, mapErr(err)
	}
	after := before
	if p.Name != nil {
		after.Name = strings.TrimSpace(*p.Name)
	}
	if p.UnitID != nil {
		after.UnitID = *p.UnitID
	}
	if p.ClearManager {
		after.ManagerID = nil
	} else if p.ManagerID != nil {
		after.ManagerID = p.ManagerID
	}
	if p.Status != nil {
		after.Status = *p.Status
	}
	if before.Status == "active" && after.Status == "inactive" {
		if err := lockOwners(ctx, tx, op.OrgID); err != nil {
			return Member{}, err
		}
		var isOwner bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM role_assignments WHERE member_id = $1::uuid AND role = 'owner')",
			id).Scan(&isOwner); err != nil {
			return Member{}, err
		}
		if isOwner {
			if err := requireAnotherOwner(ctx, tx, id); err != nil {
				return Member{}, err
			}
		}
	}
	_, err = tx.Exec(ctx, `UPDATE members SET name = $2, unit_id = $3::uuid, manager_id = $4::uuid, status = $5,
		ended_on = CASE WHEN $5 = 'inactive' THEN COALESCE(ended_on, current_date) ELSE NULL END, updated_at = now()
		WHERE id = $1::uuid`, id, after.Name, after.UnitID, after.ManagerID, after.Status)
	if err != nil {
		return Member{}, mapErr(err)
	}
	if after.Status == "inactive" {
		// A deactivated member must not keep working sessions or open sign-in links.
		if _, err := tx.Exec(ctx, "UPDATE sessions SET revoked_at = now() WHERE member_id = $1::uuid AND revoked_at IS NULL", id); err != nil {
			return Member{}, err
		}
	}
	_, err = audit.Append(ctx, tx, op.OrgID, audit.Entry{Actor: op.Actor, Action: "member.update",
		TargetType: "member", TargetID: id, Before: before, After: after})
	return after, err
}
