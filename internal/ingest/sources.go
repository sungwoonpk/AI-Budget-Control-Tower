package ingest

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/auth"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
)

// ErrBadSourceToken is returned for any token that is malformed, unknown or revoked, so a caller cannot tell which.
var ErrBadSourceToken = errors.New("ingest: invalid source token")

// Source is one credential for one tool's telemetry.
type Source struct {
	ID             string     `json:"id"`
	ToolID         string     `json:"tool_id"`
	Name           string     `json:"name"`
	TokenHint      string     `json:"token_hint"`
	UsageSource    string     `json:"usage_source"`
	CreatedAt      time.Time  `json:"created_at"`
	RevokedAt      *time.Time `json:"revoked_at"`
	LastReceivedAt *time.Time `json:"last_received_at"`
	LastProblemAt  *time.Time `json:"last_problem_at"`
	LastProblem    *string    `json:"last_problem"`
}

const sourceColumns = `s.id::text, s.tool_id, s.name, s.token_hint, ot.usage_source, s.created_at, s.revoked_at,
	s.last_received_at, s.last_problem_at, s.last_problem`

func scanSource(row pgx.Row) (Source, error) {
	var s Source
	err := row.Scan(&s.ID, &s.ToolID, &s.Name, &s.TokenHint, &s.UsageSource, &s.CreatedAt, &s.RevokedAt,
		&s.LastReceivedAt, &s.LastProblemAt, &s.LastProblem)
	return s, err
}

// CreateSource makes a credential for a tool the organization has enabled. The token is returned once and never
// stored; only its hash is.
func CreateSource(ctx context.Context, tx pgx.Tx, op org.Op, toolID, name string) (Source, string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 100 {
		return Source{}, "", org.ErrInvalid
	}
	secret, err := auth.NewSecret()
	if err != nil {
		return Source{}, "", err
	}
	var id string
	err = tx.QueryRow(ctx, `INSERT INTO sources (org_id, tool_id, name, token_hash, token_hint, created_by)
		VALUES ($1::uuid, $2, $3, $4, $5, NULLIF($6, '')::uuid) RETURNING id::text`,
		op.OrgID, toolID, name, auth.HashSecret(secret), secret[len(secret)-4:], op.Actor.MemberID).Scan(&id)
	if err != nil {
		// The foreign key to org_tools fails when the tool is not enabled.
		return Source{}, "", org.MapError(err)
	}
	src, err := GetSource(ctx, tx, id)
	if err != nil {
		return Source{}, "", err
	}
	_, err = audit.Append(ctx, tx, op.OrgID, audit.Entry{Actor: op.Actor, Action: "source.create",
		TargetType: "source", TargetID: id, After: src})
	return src, auth.FormatToken(op.OrgID, secret), err
}

// GetSource returns one source.
func GetSource(ctx context.Context, tx pgx.Tx, id string) (Source, error) {
	if !db.IsUUID(id) {
		return Source{}, org.ErrNotFound
	}
	s, err := scanSource(tx.QueryRow(ctx, `SELECT `+sourceColumns+` FROM sources s
		JOIN org_tools ot ON ot.org_id = s.org_id AND ot.tool_id = s.tool_id WHERE s.id = $1::uuid`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Source{}, org.ErrNotFound
	}
	return s, err
}

// ListSources returns every source, live ones first.
func ListSources(ctx context.Context, tx pgx.Tx) ([]Source, error) {
	rows, err := tx.Query(ctx, `SELECT `+sourceColumns+` FROM sources s
		JOIN org_tools ot ON ot.org_id = s.org_id AND ot.tool_id = s.tool_id
		ORDER BY (s.revoked_at IS NOT NULL), s.tool_id, s.created_at, s.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Source{}
	for rows.Next() {
		s, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// RevokeSource stops a credential from being accepted. Usage it already delivered stays.
func RevokeSource(ctx context.Context, tx pgx.Tx, op org.Op, id string) error {
	src, err := GetSource(ctx, tx, id)
	if err != nil {
		return err
	}
	if src.RevokedAt != nil {
		return org.ErrConflict
	}
	if _, err := tx.Exec(ctx, `UPDATE sources SET revoked_at = now() WHERE id = $1::uuid`, id); err != nil {
		return err
	}
	_, err = audit.Append(ctx, tx, op.OrgID, audit.Entry{Actor: op.Actor, Action: "source.revoke",
		TargetType: "source", TargetID: id, Before: src})
	return err
}

// SetUsageSource chooses which signal counts for a tool: "events" or "metrics".
func SetUsageSource(ctx context.Context, tx pgx.Tx, op org.Op, toolID, usageSource string) error {
	if usageSource != FromEvents && usageSource != FromMetrics {
		return org.ErrInvalid
	}
	var before string
	err := tx.QueryRow(ctx, `SELECT usage_source FROM org_tools WHERE tool_id = $1 FOR UPDATE`, toolID).Scan(&before)
	if errors.Is(err, pgx.ErrNoRows) {
		return org.ErrNotFound
	}
	if err != nil {
		return err
	}
	if before == usageSource {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE org_tools SET usage_source = $2 WHERE tool_id = $1`, toolID, usageSource); err != nil {
		return err
	}
	_, err = audit.Append(ctx, tx, op.OrgID, audit.Entry{Actor: op.Actor, Action: "tool.usage_source",
		TargetType: "tool", TargetID: toolID, Before: map[string]string{"usage_source": before},
		After: map[string]string{"usage_source": usageSource}})
	return err
}

// Authenticate finds the live source a token belongs to. The organization comes from the token itself.
func Authenticate(ctx context.Context, d *db.DB, token string) (orgID string, src Source, err error) {
	orgID, secret, err := auth.SplitToken(token)
	if err != nil {
		return "", Source{}, ErrBadSourceToken
	}
	err = d.InOrg(ctx, orgID, func(tx pgx.Tx) error {
		s, err := scanSource(tx.QueryRow(ctx, `SELECT `+sourceColumns+` FROM sources s
			JOIN org_tools ot ON ot.org_id = s.org_id AND ot.tool_id = s.tool_id
			WHERE s.token_hash = $1 AND s.revoked_at IS NULL`, auth.HashSecret(secret)))
		if err != nil {
			return err
		}
		src = s
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", Source{}, ErrBadSourceToken
	}
	if err != nil {
		return "", Source{}, err
	}
	return orgID, src, nil
}

// ToolStatus is a tool as one organization sees it.
type ToolStatus struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Enabled     bool   `json:"enabled"`
	UsageSource string `json:"usage_source"`
}

// ListTools returns every tool the product knows, with whether the organization has enabled it.
func ListTools(ctx context.Context, tx pgx.Tx) ([]ToolStatus, error) {
	rows, err := tx.Query(ctx, `SELECT t.id, t.name, ot.tool_id IS NOT NULL, COALESCE(ot.usage_source, 'events')
		FROM tools t LEFT JOIN org_tools ot ON ot.tool_id = t.id ORDER BY t.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ToolStatus{}
	for rows.Next() {
		var t ToolStatus
		if err := rows.Scan(&t.ID, &t.Name, &t.Enabled, &t.UsageSource); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
