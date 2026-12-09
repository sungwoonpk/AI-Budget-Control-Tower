// Package org stores the company: organizations, the unit tree, members, role grants and seats. Every change is
// written together with its audit entry, in the caller's transaction.
package org

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
)

// Errors a caller can act on.
var (
	ErrNotFound  = errors.New("not found")
	ErrConflict  = errors.New("already exists")
	ErrInvalid   = errors.New("invalid")
	ErrLastOwner = errors.New("the organization needs at least one active owner")
)

// Roles a member can hold besides being a member.
const (
	RoleOwner   = "owner"
	RoleFinance = "finance"
	RoleManager = "manager"
	RoleAdmin   = "admin"
)

// Op is the context of a change: which organization, and who is making it.
type Op struct {
	OrgID string
	Actor audit.Actor
}

// Organization is a company.
type Organization struct {
	ID       string `json:"id"`
	Slug     string `json:"slug"`
	Name     string `json:"name"`
	Currency string `json:"currency"`
}

// mapErr turns database errors into the package's errors, keeping the database's message for the caller to show.
func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "23505":
			return fmt.Errorf("%w: %s", ErrConflict, constraintHint(pg))
		case "23503", "23514", "23502", "22P02":
			return fmt.Errorf("%w: %s", ErrInvalid, constraintHint(pg))
		}
	}
	return err
}

func constraintHint(pg *pgconn.PgError) string {
	if pg.ConstraintName != "" {
		return pg.ConstraintName
	}
	return strings.TrimSpace(pg.Message)
}

// CreateOrganization adds an organization. It runs as the schema owner, not inside an organization scope, because
// the organization does not exist yet.
func CreateOrganization(ctx context.Context, d *db.DB, slug, name, currency string) (Organization, error) {
	if currency == "" {
		currency = "USD"
	}
	o := Organization{Slug: slug, Name: name, Currency: currency}
	err := d.Pool().QueryRow(ctx,
		"INSERT INTO organizations (slug, name, currency) VALUES ($1, $2, $3) RETURNING id::text",
		slug, name, currency).Scan(&o.ID)
	return o, mapErr(err)
}

// OrganizationBySlug finds an organization before anyone has signed in.
func OrganizationBySlug(ctx context.Context, d *db.DB, slug string) (Organization, error) {
	var o Organization
	err := d.Anon(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT id::text, slug, name, currency FROM organizations WHERE slug = $1", slug).
			Scan(&o.ID, &o.Slug, &o.Name, &o.Currency)
	})
	return o, mapErr(err)
}

// Organizations lists every organization (used when a deployment has exactly one and a sign-in names none).
func Organizations(ctx context.Context, d *db.DB) ([]Organization, error) {
	var out []Organization
	err := d.Anon(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT id::text, slug, name, currency FROM organizations ORDER BY slug")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var o Organization
			if err := rows.Scan(&o.ID, &o.Slug, &o.Name, &o.Currency); err != nil {
				return err
			}
			out = append(out, o)
		}
		return rows.Err()
	})
	return out, err
}

// ToolsEnabled lists the tool ids the organization uses.
func ToolsEnabled(ctx context.Context, tx pgx.Tx) ([]string, error) {
	rows, err := tx.Query(ctx, "SELECT tool_id FROM org_tools ORDER BY tool_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// EnableTool turns a tool on for the organization. It is not an error if it is already on.
func EnableTool(ctx context.Context, tx pgx.Tx, op Op, toolID string) error {
	tag, err := tx.Exec(ctx, "INSERT INTO org_tools (org_id, tool_id) VALUES ($1::uuid, $2) ON CONFLICT DO NOTHING",
		op.OrgID, toolID)
	if err != nil {
		return mapErr(err)
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	_, err = audit.Append(ctx, tx, op.OrgID, audit.Entry{Actor: op.Actor, Action: "tool.enable",
		TargetType: "tool", TargetID: toolID, After: map[string]string{"tool_id": toolID}})
	return err
}

// OrganizationByID returns an organization by id.
func OrganizationByID(ctx context.Context, d *db.DB, id string) (Organization, error) {
	var o Organization
	err := d.Anon(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT id::text, slug, name, currency FROM organizations WHERE id = $1::uuid", id).
			Scan(&o.ID, &o.Slug, &o.Name, &o.Currency)
	})
	return o, mapErr(err)
}
