package sim

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
)

// Load writes a generated company into the database as a new organization, in one transaction, with every change
// audited under the actor "simulator". It returns the organization.
func Load(ctx context.Context, d *db.DB, c Company) (org.Organization, error) {
	o, err := org.CreateOrganization(ctx, d, c.Config.Slug, c.Config.Name, "USD")
	if err != nil {
		return org.Organization{}, fmt.Errorf("create the organization: %w", err)
	}
	op := org.Op{OrgID: o.ID, Actor: audit.System("simulator")}
	err = d.InOrg(ctx, o.ID, func(tx pgx.Tx) error {
		units := map[string]string{} // key -> id
		for _, u := range c.Units {
			in := org.UnitInput{Name: u.Name, Kind: u.Kind}
			if u.ParentKey != "" {
				parent := units[u.ParentKey]
				in.ParentID = &parent
			}
			if u.CostCenter != "" {
				cc := u.CostCenter
				in.CostCenter = &cc
			}
			created, err := org.CreateUnit(ctx, tx, op, in)
			if err != nil {
				return fmt.Errorf("unit %s: %w", u.Name, err)
			}
			units[u.Key] = created.ID
		}
		for _, tool := range c.Config.Tools {
			if err := org.EnableTool(ctx, tx, op, tool); err != nil {
				return fmt.Errorf("tool %s: %w", tool, err)
			}
		}
		members := map[string]string{} // key -> id
		for _, p := range c.People {
			in := org.MemberInput{Email: p.Email, Name: p.Name, UnitID: units[p.UnitKey]}
			if p.ManagerKey != "" {
				m := members[p.ManagerKey]
				in.ManagerID = &m
			}
			started := p.StartedOn
			in.StartedOn = &started
			m, err := org.CreateMember(ctx, tx, op, in)
			if err != nil {
				return fmt.Errorf("member %s: %w", p.Email, err)
			}
			members[p.Key] = m.ID
			for _, r := range p.Roles {
				var scope *string
				if r.ScopeKey != "" {
					s := units[r.ScopeKey]
					scope = &s
				}
				if _, err := org.GrantRole(ctx, tx, op, m.ID, r.Role, scope); err != nil {
					return fmt.Errorf("role %s of %s: %w", r.Role, p.Email, err)
				}
			}
		}
		for _, s := range c.Seats {
			seat, err := org.OpenSeat(ctx, tx, op, members[s.PersonKey], s.Tool, s.Cents, s.From)
			if err != nil {
				return fmt.Errorf("seat %s of %s: %w", s.Tool, s.PersonKey, err)
			}
			if s.To != nil {
				if err := org.CloseSeat(ctx, tx, op, seat.ID, *s.To); err != nil {
					return err
				}
			}
		}
		for _, p := range c.People {
			if p.EndedOn == nil {
				continue
			}
			inactive := "inactive"
			if _, err := org.UpdateMember(ctx, tx, op, members[p.Key], org.MemberPatch{Status: &inactive}); err != nil {
				return fmt.Errorf("deactivate %s: %w", p.Email, err)
			}
			// UpdateMember stamps today's date; the simulated company left on its own date.
			if _, err := tx.Exec(ctx, "UPDATE members SET ended_on = $2 WHERE id = $1::uuid", members[p.Key], *p.EndedOn); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		// The organization row was created outside the scoped transaction; remove it so a retry starts clean.
		_, _ = d.Pool().Exec(context.WithoutCancel(ctx), "DELETE FROM organizations WHERE id = $1::uuid", o.ID)
		return org.Organization{}, err
	}
	return o, nil
}
