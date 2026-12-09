// Package auth decides who someone is (email links, single sign-on, sessions) and what they may do (roles and scope).
package auth

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
)

// Permission is one thing a role may allow.
type Permission string

// The permissions of the foundation. Later milestones add their own.
const (
	UnitsRead      Permission = "units.read"      // see the company tree
	UnitsWrite     Permission = "units.write"     // add, rename, move units
	DirectoryRead  Permission = "directory.read"  // list members of the units in scope
	DirectoryWrite Permission = "directory.write" // add and change members
	RolesWrite     Permission = "roles.write"     // grant and revoke roles
	SeatsRead      Permission = "seats.read"      // see seats of the members in scope
	SeatsWrite     Permission = "seats.write"     // open and close seats
	AuditRead      Permission = "audit.read"      // read the audit log
	IngestRead     Permission = "ingest.read"     // see tools, sources, the unmatched queue and prices
	IngestWrite    Permission = "ingest.write"    // enable tools, make and revoke source tokens, map identities
)

var all = []Permission{UnitsRead, UnitsWrite, DirectoryRead, DirectoryWrite, RolesWrite, SeatsRead, SeatsWrite, AuditRead,
	IngestRead, IngestWrite}

// rolePermissions is the whole policy in one table. Everyone may read the unit tree; a member's own record is handled
// by the handlers, not by a permission. Finance sees costs and reports (later milestones), not who is in a team.
// Admin runs settings and the directory but does not get usage. Finance may see how usage is collected and priced, not
// change it.
var rolePermissions = map[string][]Permission{
	org.RoleOwner:   all,
	org.RoleAdmin:   {UnitsRead, UnitsWrite, DirectoryRead, DirectoryWrite, RolesWrite, SeatsRead, SeatsWrite, AuditRead, IngestRead, IngestWrite},
	org.RoleManager: {UnitsRead, DirectoryRead, SeatsRead},
	org.RoleFinance: {UnitsRead, IngestRead},
}

// Identity is a signed-in member and the roles they hold.
type Identity struct {
	OrgID    string
	MemberID string
	Grants   []org.Grant
}

// Has reports whether any of the member's roles, at any scope, carries the permission.
func (id Identity) Has(p Permission) bool {
	if p == UnitsRead {
		return true
	}
	for _, g := range id.Grants {
		if slices.Contains(rolePermissions[g.Role], p) {
			return true
		}
	}
	return false
}

// Scope says which units a permission covers: the whole organization, or the subtrees under some units.
type Scope struct {
	All   bool
	Roots []string
}

// ScopeOf returns where the permission applies. A member without the permission gets an empty scope.
func (id Identity) ScopeOf(p Permission) Scope {
	var s Scope
	for _, g := range id.Grants {
		if !slices.Contains(rolePermissions[g.Role], p) {
			continue
		}
		if g.ScopeUnitID == nil {
			s.All = true
			continue
		}
		if !slices.Contains(s.Roots, *g.ScopeUnitID) {
			s.Roots = append(s.Roots, *g.ScopeUnitID)
		}
	}
	if s.All {
		s.Roots = nil
	}
	return s
}

// Units resolves a scope to the unit ids it covers. nil with All set means every unit.
func (s Scope) Units(ctx context.Context, tx pgx.Tx) (ids []string, all bool, err error) {
	if s.All {
		return nil, true, nil
	}
	seen := map[string]bool{}
	for _, root := range s.Roots {
		sub, err := org.Subtree(ctx, tx, root)
		if err != nil {
			return nil, false, err
		}
		for _, id := range sub {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	return ids, false, nil
}

// Allows reports whether the permission covers the unit.
func (id Identity) Allows(ctx context.Context, tx pgx.Tx, p Permission, unitID string) (bool, error) {
	s := id.ScopeOf(p)
	if s.All {
		return true, nil
	}
	ids, _, err := s.Units(ctx, tx)
	if err != nil {
		return false, err
	}
	return slices.Contains(ids, unitID), nil
}

// MayChangeRole reports whether the member may grant or revoke the given role. Only an owner can hand out or take
// away ownership; without this an admin could make themselves owner.
func (id Identity) MayChangeRole(role string) bool {
	if !id.Has(RolesWrite) {
		return false
	}
	if role == org.RoleOwner {
		for _, g := range id.Grants {
			if g.Role == org.RoleOwner {
				return true
			}
		}
		return false
	}
	return true
}

// Permissions lists everything the member's roles carry, in a fixed order.
func (id Identity) Permissions() []Permission {
	var out []Permission
	for _, p := range all {
		if id.Has(p) {
			out = append(out, p)
		}
	}
	return out
}
