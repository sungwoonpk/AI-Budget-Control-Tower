package server

import (
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/auth"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
)

func (s *Server) me(w http.ResponseWriter, r *http.Request, p *principal) error {
	o, err := org.OrganizationByID(r.Context(), s.opts.DB, p.Identity.OrgID)
	if err != nil {
		return err
	}
	var m org.Member
	err = s.opts.DB.InOrg(r.Context(), o.ID, func(tx pgx.Tx) error {
		var err error
		m, err = org.GetMember(r.Context(), tx, p.Identity.MemberID)
		return err
	})
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{
		"organization": o,
		"member":       m,
		"roles":        p.Identity.Grants,
		"permissions":  p.Identity.Permissions(),
		"csrf_token":   p.Session.CSRF,
		"session":      map[string]any{"method": p.Session.Method, "expires_at": p.Session.ExpiresAt},
	})
	return nil
}

// inOrg runs fn in the member's organization.
func (s *Server) inOrg(r *http.Request, p *principal, fn func(tx pgx.Tx) error) error {
	return s.opts.DB.InOrg(r.Context(), p.Identity.OrgID, fn)
}

// allows turns a scope check into an error: 404 for a unit the member cannot see, so a response does not reveal
// what exists outside their scope.
func (s *Server) allows(r *http.Request, tx pgx.Tx, p *principal, perm auth.Permission, unitID string) error {
	ok, err := p.Identity.Allows(r.Context(), tx, perm, unitID)
	if err != nil {
		return err
	}
	if !ok {
		return errNotFound
	}
	return nil
}

// Units ------------------------------------------------------------------------------------------------------------

func (s *Server) listUnits(w http.ResponseWriter, r *http.Request, p *principal) error {
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		units, err := org.ListUnits(r.Context(), tx)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"units": units})
		return nil
	})
}

func (s *Server) createUnit(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := p.require(auth.UnitsWrite); err != nil {
		return err
	}
	var in struct {
		ParentID   string  `json:"parent_id"`
		Name       string  `json:"name"`
		Kind       string  `json:"kind"`
		CostCenter *string `json:"cost_center"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if in.ParentID == "" || in.Name == "" {
		return badRequest("parent_id and name are required.")
	}
	if in.Kind == "company" {
		return badRequest("An organization has one company unit, created with it.")
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		if err := s.allows(r, tx, p, auth.UnitsWrite, in.ParentID); err != nil {
			return err
		}
		u, err := org.CreateUnit(r.Context(), tx, p.op(), org.UnitInput{ParentID: &in.ParentID, Name: in.Name, Kind: in.Kind, CostCenter: in.CostCenter})
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusCreated, u)
		return nil
	})
}

func (s *Server) updateUnit(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := p.require(auth.UnitsWrite); err != nil {
		return err
	}
	var in struct {
		Name       *string          `json:"name"`
		ParentID   *string          `json:"parent_id"`
		CostCenter optional[string] `json:"cost_center"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		if err := s.allows(r, tx, p, auth.UnitsWrite, id); err != nil {
			return err
		}
		if in.ParentID != nil {
			if err := s.allows(r, tx, p, auth.UnitsWrite, *in.ParentID); err != nil {
				return err
			}
		}
		u, err := org.UpdateUnit(r.Context(), tx, p.op(), id, org.UnitPatch{Name: in.Name, ParentID: in.ParentID,
			CostCenter: in.CostCenter.Value, ClearCostCenter: in.CostCenter.Set && in.CostCenter.Value == nil})
		if err != nil {
			return err
		}
		writeJSON(w, 200, u)
		return nil
	})
}

// Members -----------------------------------------------------------------------------------------------------------

func intParam(r *http.Request, name string, def, max int) (int, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > max {
		return 0, badRequest(name + " must be a number between 0 and " + strconv.Itoa(max) + ".")
	}
	return n, nil
}

func (s *Server) listMembers(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := p.require(auth.DirectoryRead); err != nil {
		return err
	}
	limit, err := intParam(r, "limit", 100, 500)
	if err != nil {
		return err
	}
	offset, err := intParam(r, "offset", 0, 1_000_000)
	if err != nil {
		return err
	}
	status := r.URL.Query().Get("status")
	if status != "" && status != "active" && status != "inactive" {
		return badRequest("status must be active or inactive.")
	}
	unit := r.URL.Query().Get("unit")
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		f := org.MemberFilter{Status: status, Limit: limit, Offset: offset}
		scope := p.Identity.ScopeOf(auth.DirectoryRead)
		if unit != "" {
			if err := s.allows(r, tx, p, auth.DirectoryRead, unit); err != nil {
				return err
			}
			ids, err := org.Subtree(r.Context(), tx, unit)
			if err != nil {
				return err
			}
			f.UnitIDs = ids
		} else {
			ids, all, err := scope.Units(r.Context(), tx)
			if err != nil {
				return err
			}
			if !all {
				f.UnitIDs = ids
				if f.UnitIDs == nil {
					f.UnitIDs = []string{}
				}
			}
		}
		members, total, err := org.ListMembers(r.Context(), tx, f)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"members": members, "total": total})
		return nil
	})
}

type memberBody struct {
	Email      string  `json:"email"`
	Name       string  `json:"name"`
	UnitID     string  `json:"unit_id"`
	ManagerID  *string `json:"manager_id"`
	ExternalID *string `json:"external_id"`
}

func (s *Server) createMember(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := p.require(auth.DirectoryWrite); err != nil {
		return err
	}
	var in memberBody
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if in.Email == "" || in.Name == "" || in.UnitID == "" {
		return badRequest("email, name and unit_id are required.")
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		if err := s.allows(r, tx, p, auth.DirectoryWrite, in.UnitID); err != nil {
			return err
		}
		m, err := org.CreateMember(r.Context(), tx, p.op(), org.MemberInput{Email: in.Email, Name: in.Name, UnitID: in.UnitID,
			ManagerID: in.ManagerID, ExternalID: in.ExternalID, StartedOn: ptr(s.opts.Now())})
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusCreated, m)
		return nil
	})
}

func ptr[T any](v T) *T { return &v }

// pathID reads an id from the path. Something that is not a UUID cannot exist, so it is a 404, like any other
// id that is not there.
func pathID(r *http.Request, name string) (string, error) {
	id := r.PathValue(name)
	if !db.IsUUID(id) {
		return "", errNotFound
	}
	return id, nil
}

func (s *Server) getMember(w http.ResponseWriter, r *http.Request, p *principal) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	self := id == p.Identity.MemberID
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		m, err := org.GetMember(r.Context(), tx, id)
		if err != nil {
			return err
		}
		seesSeats := self
		if !self {
			ok, err := p.Identity.Allows(r.Context(), tx, auth.DirectoryRead, m.UnitID)
			if err != nil {
				return err
			}
			if !ok {
				return errNotFound
			}
			if seesSeats, err = p.Identity.Allows(r.Context(), tx, auth.SeatsRead, m.UnitID); err != nil {
				return err
			}
			// Looking at someone else's page is recorded, so it can be answered for later.
			if _, err := audit.Append(r.Context(), tx, p.Identity.OrgID, audit.Entry{Actor: audit.Member(p.Identity.MemberID),
				Action: "member.view", TargetType: "member", TargetID: id}); err != nil {
				return err
			}
		}
		grants, err := org.GrantsOf(r.Context(), tx, id)
		if err != nil {
			return err
		}
		out := map[string]any{"member": m, "roles": grants}
		if seesSeats {
			seats, err := org.ListSeats(r.Context(), tx, id)
			if err != nil {
				return err
			}
			out["seats"] = seats
		}
		writeJSON(w, 200, out)
		return nil
	})
}

func (s *Server) updateMember(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := p.require(auth.DirectoryWrite); err != nil {
		return err
	}
	var in struct {
		Name      *string          `json:"name"`
		UnitID    *string          `json:"unit_id"`
		ManagerID optional[string] `json:"manager_id"`
		Status    *string          `json:"status"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if in.Status != nil && *in.Status != "active" && *in.Status != "inactive" {
		return badRequest("status must be active or inactive.")
	}
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		current, err := org.GetMember(r.Context(), tx, id)
		if err != nil {
			return err
		}
		if err := s.allows(r, tx, p, auth.DirectoryWrite, current.UnitID); err != nil {
			return err
		}
		if in.UnitID != nil {
			if err := s.allows(r, tx, p, auth.DirectoryWrite, *in.UnitID); err != nil {
				return err
			}
		}
		m, err := org.UpdateMember(r.Context(), tx, p.op(), id, org.MemberPatch{Name: in.Name, UnitID: in.UnitID,
			ManagerID: in.ManagerID.Value, ClearManager: in.ManagerID.Set && in.ManagerID.Value == nil, Status: in.Status})
		if err != nil {
			return err
		}
		writeJSON(w, 200, m)
		return nil
	})
}

// Roles -------------------------------------------------------------------------------------------------------------

var validRoles = []string{org.RoleOwner, org.RoleFinance, org.RoleManager, org.RoleAdmin}

// mayChange checks everything about changing one grant: the role, the scope it names, and the member it is for.
func (s *Server) mayChange(r *http.Request, tx pgx.Tx, p *principal, memberUnit, role string, scopeUnit *string) error {
	if !p.Identity.MayChangeRole(role) {
		return errForbidden
	}
	scope := p.Identity.ScopeOf(auth.RolesWrite)
	if scopeUnit == nil {
		if !scope.All {
			return errForbidden // a role limited to part of the company cannot hand out company-wide roles
		}
	} else if err := s.allows(r, tx, p, auth.RolesWrite, *scopeUnit); err != nil {
		return err
	}
	return s.allows(r, tx, p, auth.RolesWrite, memberUnit)
}

func (s *Server) grantRole(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := p.require(auth.RolesWrite); err != nil {
		return err
	}
	var in struct {
		Role        string  `json:"role"`
		ScopeUnitID *string `json:"scope_unit_id"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if !slices.Contains(validRoles, in.Role) {
		return badRequest("role must be one of owner, finance, manager, admin.")
	}
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		m, err := org.GetMember(r.Context(), tx, id)
		if err != nil {
			return err
		}
		if err := s.mayChange(r, tx, p, m.UnitID, in.Role, in.ScopeUnitID); err != nil {
			return err
		}
		g, err := org.GrantRole(r.Context(), tx, p.op(), id, in.Role, in.ScopeUnitID)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusCreated, g)
		return nil
	})
}

func (s *Server) revokeRole(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := p.require(auth.RolesWrite); err != nil {
		return err
	}
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	grantID, err := pathID(r, "grant")
	if err != nil {
		return err
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		m, err := org.GetMember(r.Context(), tx, id)
		if err != nil {
			return err
		}
		grants, err := org.GrantsOf(r.Context(), tx, id)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(grants, func(g org.Grant) bool { return g.ID == grantID })
		if i < 0 {
			return errNotFound
		}
		if err := s.mayChange(r, tx, p, m.UnitID, grants[i].Role, grants[i].ScopeUnitID); err != nil {
			return err
		}
		if err := org.RevokeGrant(r.Context(), tx, p.op(), grantID); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}

// Seats -------------------------------------------------------------------------------------------------------------

func parseDay(s string) (time.Time, error) {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, badRequest("Dates look like 2026-12-09.")
	}
	return t, nil
}

func (s *Server) openSeat(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := p.require(auth.SeatsWrite); err != nil {
		return err
	}
	var in struct {
		ToolID           string `json:"tool_id"`
		MonthlyCostCents int    `json:"monthly_cost_cents"`
		StartedOn        string `json:"started_on"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if in.ToolID == "" || in.MonthlyCostCents < 0 {
		return badRequest("tool_id is required and monthly_cost_cents cannot be negative.")
	}
	start := s.opts.Now()
	if in.StartedOn != "" {
		var err error
		if start, err = parseDay(in.StartedOn); err != nil {
			return err
		}
	}
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		m, err := org.GetMember(r.Context(), tx, id)
		if err != nil {
			return err
		}
		if err := s.allows(r, tx, p, auth.SeatsWrite, m.UnitID); err != nil {
			return err
		}
		seat, err := org.OpenSeat(r.Context(), tx, p.op(), id, in.ToolID, in.MonthlyCostCents, start)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusCreated, seat)
		return nil
	})
}

func (s *Server) closeSeat(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := p.require(auth.SeatsWrite); err != nil {
		return err
	}
	var in struct {
		EndedOn string `json:"ended_on"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	end := s.opts.Now()
	if in.EndedOn != "" {
		var err error
		if end, err = parseDay(in.EndedOn); err != nil {
			return err
		}
	}
	seatID, err := pathID(r, "id")
	if err != nil {
		return err
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		seats, err := org.ListSeats(r.Context(), tx, "")
		if err != nil {
			return err
		}
		i := slices.IndexFunc(seats, func(x org.Seat) bool { return x.ID == seatID })
		if i < 0 {
			return errNotFound
		}
		m, err := org.GetMember(r.Context(), tx, seats[i].MemberID)
		if err != nil {
			return err
		}
		if err := s.allows(r, tx, p, auth.SeatsWrite, m.UnitID); err != nil {
			return err
		}
		if err := org.CloseSeat(r.Context(), tx, p.op(), seatID, end); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}

// Audit -------------------------------------------------------------------------------------------------------------

// requireOrgWideAudit allows only roles that read the audit log for the whole organization.
func requireOrgWideAudit(p *principal) error {
	if !p.Identity.ScopeOf(auth.AuditRead).All {
		return errForbidden
	}
	return nil
}

func (s *Server) listAudit(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := requireOrgWideAudit(p); err != nil {
		return err
	}
	limit, err := intParam(r, "limit", 100, 500)
	if err != nil {
		return err
	}
	before, err := intParam(r, "before", 0, 1<<31-1)
	if err != nil {
		return err
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		recs, err := audit.List(r.Context(), tx, p.Identity.OrgID, limit, int64(before))
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"entries": recs})
		return nil
	})
}

func (s *Server) verifyAudit(w http.ResponseWriter, r *http.Request, p *principal) error {
	if err := requireOrgWideAudit(p); err != nil {
		return err
	}
	return s.inOrg(r, p, func(tx pgx.Tx) error {
		bad, err := audit.Verify(r.Context(), tx, p.Identity.OrgID)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"intact": bad == nil, "first_broken_seq": bad})
		return nil
	})
}
