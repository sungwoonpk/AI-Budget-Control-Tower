package auth

import (
	"slices"
	"testing"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
)

func id(grants ...org.Grant) Identity { return Identity{OrgID: "o", MemberID: "m", Grants: grants} }

func scoped(role, unit string) org.Grant { return org.Grant{Role: role, ScopeUnitID: &unit} }
func wide(role string) org.Grant         { return org.Grant{Role: role} }

func TestPermissionsByRole(t *testing.T) {
	cases := []struct {
		name string
		id   Identity
		want map[Permission]bool
	}{
		{"plain member", id(), map[Permission]bool{UnitsRead: true}},
		{"owner", id(wide(org.RoleOwner)), map[Permission]bool{UnitsRead: true, UnitsWrite: true, DirectoryRead: true,
			DirectoryWrite: true, RolesWrite: true, SeatsRead: true, SeatsWrite: true, AuditRead: true, IngestRead: true, IngestWrite: true}},
		{"admin", id(wide(org.RoleAdmin)), map[Permission]bool{UnitsRead: true, UnitsWrite: true, DirectoryRead: true,
			DirectoryWrite: true, RolesWrite: true, SeatsRead: true, SeatsWrite: true, AuditRead: true, IngestRead: true, IngestWrite: true}},
		{"manager", id(scoped(org.RoleManager, "u1")), map[Permission]bool{UnitsRead: true, DirectoryRead: true, SeatsRead: true}},
		{"finance", id(wide(org.RoleFinance)), map[Permission]bool{UnitsRead: true, IngestRead: true}},
	}
	for _, c := range cases {
		for _, p := range all {
			if got := c.id.Has(p); got != c.want[p] {
				t.Errorf("%s: Has(%s) = %v, want %v", c.name, p, got, c.want[p])
			}
		}
	}
}

func TestScopeIsTheUnionOfGrants(t *testing.T) {
	s := id(scoped(org.RoleManager, "u1"), scoped(org.RoleManager, "u2"), scoped(org.RoleManager, "u1")).ScopeOf(DirectoryRead)
	if s.All || !slices.Equal(s.Roots, []string{"u1", "u2"}) {
		t.Errorf("two managed units: %+v", s)
	}
	// An organization-wide grant of the same permission wins over scoped ones.
	s = id(scoped(org.RoleManager, "u1"), wide(org.RoleAdmin)).ScopeOf(DirectoryRead)
	if !s.All || s.Roots != nil {
		t.Errorf("manager and admin: %+v", s)
	}
	// A role that does not carry the permission adds nothing.
	s = id(wide(org.RoleFinance)).ScopeOf(DirectoryRead)
	if s.All || len(s.Roots) != 0 {
		t.Errorf("finance reading the directory: %+v", s)
	}
}

func TestOnlyAnOwnerChangesOwnership(t *testing.T) {
	admin := id(wide(org.RoleAdmin))
	if admin.MayChangeRole(org.RoleOwner) {
		t.Error("an admin can hand out ownership")
	}
	if !admin.MayChangeRole(org.RoleManager) || !admin.MayChangeRole(org.RoleAdmin) {
		t.Error("an admin should manage the other roles")
	}
	if !id(wide(org.RoleOwner)).MayChangeRole(org.RoleOwner) {
		t.Error("an owner cannot hand out ownership")
	}
	if id(scoped(org.RoleManager, "u1")).MayChangeRole(org.RoleManager) {
		t.Error("a manager can grant roles")
	}
}
