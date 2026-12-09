package server_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
)

type memberList struct {
	Members []org.Member `json:"members"`
	Total   int          `json:"total"`
}

func emails(l memberList) []string {
	var out []string
	for _, m := range l.Members {
		out = append(out, strings.TrimSuffix(m.Email, "@acme.test"))
	}
	slices.Sort(out)
	return out
}

func TestWhoSeesWhichMembers(t *testing.T) {
	h := newHarness(t)

	list := func(who, query string) (int, memberList) {
		r := h.as(who).get("/api/v1/members" + query)
		var l memberList
		if r.StatusCode == 200 {
			r.json(t, &l)
		}
		return r.StatusCode, l
	}

	t.Run("an owner and an admin see everyone", func(t *testing.T) {
		for _, who := range []string{"olivia", "adam"} {
			code, l := list(who, "")
			if code != 200 || l.Total != 7 {
				t.Errorf("%s: %d, %d members", who, code, l.Total)
			}
		}
	})
	t.Run("a manager sees the subtree they manage and nothing else", func(t *testing.T) {
		code, l := list("maya", "")
		if code != 200 || !slices.Equal(emails(l), []string{"maya", "pat"}) {
			t.Errorf("maya sees %v (%d)", emails(l), code)
		}
		code, l = list("nell", "")
		if code != 200 || !slices.Equal(emails(l), []string{"mia", "nell"}) {
			t.Errorf("nell sees %v (%d)", emails(l), code)
		}
	})
	t.Run("a manager cannot ask for a unit outside their scope", func(t *testing.T) {
		if code, _ := list("maya", "?unit="+h.units["ml"].ID); code != 404 {
			t.Errorf("maya asking for ml: %d", code)
		}
		if code, l := list("maya", "?unit="+h.units["platform"].ID); code != 200 || l.Total != 2 {
			t.Errorf("maya asking for platform: %d %d", code, l.Total)
		}
	})
	t.Run("an owner can narrow to a unit and its descendants", func(t *testing.T) {
		code, l := list("olivia", "?unit="+h.units["eng"].ID)
		if code != 200 || !slices.Equal(emails(l), []string{"maya", "mia", "nell", "pat"}) {
			t.Errorf("engineering: %v (%d)", emails(l), code)
		}
	})
	t.Run("plain members and finance cannot list the directory", func(t *testing.T) {
		for _, who := range []string{"pat", "fin"} {
			if code, _ := list(who, ""); code != 403 {
				t.Errorf("%s: %d", who, code)
			}
		}
	})
	t.Run("paging and filters validate their input", func(t *testing.T) {
		if code, l := list("olivia", "?limit=2&offset=1"); code != 200 || len(l.Members) != 2 || l.Total != 7 {
			t.Errorf("paging: %d %d of %d", code, len(l.Members), l.Total)
		}
		for _, q := range []string{"?limit=-1", "?limit=abc", "?limit=9999", "?status=gone"} {
			if code, _ := list("olivia", q); code != 400 {
				t.Errorf("%s: %d", q, code)
			}
		}
	})
}

func TestMemberPagesAndTheViewLog(t *testing.T) {
	h := newHarness(t)
	pat, mia := h.people["pat"].ID, h.people["mia"].ID

	t.Run("everyone can open their own page without it being logged", func(t *testing.T) {
		before := len(h.auditActions())
		if r := h.as("pat").get("/api/v1/members/" + pat); r.StatusCode != 200 {
			t.Errorf("own page: %d", r.StatusCode)
		}
		for _, a := range h.auditActions()[:len(h.auditActions())-before] {
			if strings.HasPrefix(a, "member.view") {
				t.Errorf("a self view was logged: %s", a)
			}
		}
	})
	t.Run("a manager opens a report's page and the view is recorded", func(t *testing.T) {
		if r := h.as("maya").get("/api/v1/members/" + pat); r.StatusCode != 200 {
			t.Fatalf("manager view: %d %s", r.StatusCode, r.body)
		}
		if !slices.Contains(h.auditActions(), "member.view:"+pat) {
			t.Errorf("the view was not logged: %v", h.auditActions())
		}
	})
	t.Run("pages outside someone's scope look like pages that do not exist", func(t *testing.T) {
		outside := h.as("maya").get("/api/v1/members/" + mia)
		missing := h.as("maya").get("/api/v1/members/00000000-0000-0000-0000-000000000000")
		if outside.StatusCode != 404 || missing.StatusCode != 404 || string(outside.body) != string(missing.body) {
			t.Errorf("outside %d %s / missing %d %s", outside.StatusCode, outside.body, missing.StatusCode, missing.body)
		}
		if r := h.as("pat").get("/api/v1/members/" + mia); r.StatusCode != 404 {
			t.Errorf("a peer's page: %d", r.StatusCode)
		}
		if r := h.as("pat").get("/api/v1/members/not-a-uuid"); r.StatusCode != 404 {
			t.Errorf("a malformed id: %d", r.StatusCode)
		}
	})
	t.Run("seats show on the page of someone whose seats the viewer may see", func(t *testing.T) {
		if r := h.as("adam").send("POST", "/api/v1/members/"+pat+"/seats", map[string]any{"tool_id": "cursor", "monthly_cost_cents": 4000, "started_on": "2026-11-01"}); r.StatusCode != 201 {
			t.Fatalf("open seat: %d %s", r.StatusCode, r.body)
		}
		for _, who := range []string{"pat", "maya", "adam"} {
			r := h.as(who).get("/api/v1/members/" + pat)
			if !strings.Contains(string(r.body), `"seats":[{`) {
				t.Errorf("%s does not see the seat: %s", who, r.body)
			}
		}
		if r := h.as("nell").get("/api/v1/members/" + pat); r.StatusCode != 404 {
			t.Errorf("another team's manager: %d", r.StatusCode)
		}
	})
}

func TestChangingTheDirectory(t *testing.T) {
	h := newHarness(t)
	body := map[string]any{"email": "New.Person@acme.test", "name": "New Person", "unit_id": h.units["platform"].ID}

	t.Run("an admin adds a member and the change is audited under their name", func(t *testing.T) {
		r := h.as("adam").send("POST", "/api/v1/members", body)
		var m org.Member
		r.json(t, &m)
		if r.StatusCode != 201 || m.Email != "new.person@acme.test" {
			t.Fatalf("create: %d %s", r.StatusCode, r.body)
		}
		if !slices.Contains(h.auditActions(), "member.create:"+m.ID) {
			t.Error("no audit entry")
		}
		// The same address again is a conflict, with no database details.
		dup := h.as("adam").send("POST", "/api/v1/members", body)
		if dup.StatusCode != 409 || strings.Contains(string(dup.body), "acme") && strings.Contains(string(dup.body), "key") {
			t.Errorf("duplicate: %d %s", dup.StatusCode, dup.body)
		}
	})
	t.Run("managers and members cannot add people", func(t *testing.T) {
		for _, who := range []string{"maya", "pat", "fin"} {
			if r := h.as(who).send("POST", "/api/v1/members", map[string]any{"email": who + "2@acme.test", "name": "X", "unit_id": h.units["platform"].ID}); r.StatusCode != 403 {
				t.Errorf("%s: %d", who, r.StatusCode)
			}
		}
	})
	t.Run("a bad request is a 400 or 422, never a 500", func(t *testing.T) {
		adam := h.as("adam")
		for name, c := range map[string]struct {
			body any
			want int
		}{
			"missing fields":      {map[string]any{"email": "x@acme.test"}, 400},
			"unknown field":       {map[string]any{"email": "x@acme.test", "name": "X", "unit_id": h.units["ml"].ID, "admin": true}, 400},
			"wrong type":          {map[string]any{"email": 5}, 400},
			"not json":            {"{nope", 400},
			"trailing data":       {`{"email":"x@acme.test"} {}`, 400},
			"unit does not exist": {map[string]any{"email": "x@acme.test", "name": "X", "unit_id": "00000000-0000-0000-0000-000000000000"}, 422},
			"unit is not an id":   {map[string]any{"email": "x@acme.test", "name": "X", "unit_id": "platform"}, 422},
			"bad email":           {map[string]any{"email": "no-at-sign", "name": "X", "unit_id": h.units["ml"].ID}, 422},
		} {
			if r := adam.send("POST", "/api/v1/members", c.body); r.StatusCode != c.want {
				t.Errorf("%s: %d %s, want %d", name, r.StatusCode, r.body, c.want)
			}
		}
		if r := adam.do("POST", "/api/v1/members", "{}", map[string]string{"X-CSRF-Token": adam.csrf, "Content-Type": "text/plain"}); r.StatusCode != 415 {
			t.Errorf("wrong content type: %d", r.StatusCode)
		}
		huge := `{"email":"x@acme.test","name":"` + strings.Repeat("a", 2<<20) + `"}`
		if r := adam.send("POST", "/api/v1/members", huge); r.StatusCode != 400 {
			t.Errorf("oversized body: %d", r.StatusCode)
		}
	})
	t.Run("moving a member and clearing the manager", func(t *testing.T) {
		pat := h.people["pat"].ID
		r := h.as("adam").send("PATCH", "/api/v1/members/"+pat, map[string]any{"unit_id": h.units["ml"].ID, "manager_id": h.people["nell"].ID})
		var m org.Member
		r.json(t, &m)
		if r.StatusCode != 200 || m.UnitID != h.units["ml"].ID || m.ManagerID == nil {
			t.Fatalf("move: %d %s", r.StatusCode, r.body)
		}
		r = h.as("adam").send("PATCH", "/api/v1/members/"+pat, map[string]any{"manager_id": nil})
		r.json(t, &m)
		if r.StatusCode != 200 || m.ManagerID != nil || m.UnitID != h.units["ml"].ID {
			t.Errorf("clear manager: %d %s", r.StatusCode, r.body)
		}
		if r := h.as("adam").send("PATCH", "/api/v1/members/"+pat, map[string]any{"status": "gone"}); r.StatusCode != 400 {
			t.Errorf("bad status: %d", r.StatusCode)
		}
	})
}

func TestUnitChanges(t *testing.T) {
	h := newHarness(t)
	adam := h.as("adam")
	r := adam.send("POST", "/api/v1/units", map[string]any{"parent_id": h.units["eng"].ID, "name": "Data", "cost_center": "CC-9"})
	var u org.Unit
	r.json(t, &u)
	if r.StatusCode != 201 || u.Name != "Data" {
		t.Fatalf("create: %d %s", r.StatusCode, r.body)
	}
	if r := adam.send("POST", "/api/v1/units", map[string]any{"parent_id": h.units["eng"].ID, "name": "Another root", "kind": "company"}); r.StatusCode != 400 {
		t.Errorf("second company unit: %d", r.StatusCode)
	}
	if r := adam.send("PATCH", "/api/v1/units/"+u.ID, map[string]any{"name": "Data Platform", "cost_center": nil}); r.StatusCode != 200 {
		t.Errorf("rename and clear cost center: %d %s", r.StatusCode, r.body)
	}
	if r := adam.send("PATCH", "/api/v1/units/"+h.units["eng"].ID, map[string]any{"parent_id": u.ID}); r.StatusCode != 422 {
		t.Errorf("a loop: %d %s", r.StatusCode, r.body)
	}
	if r := h.as("maya").send("PATCH", "/api/v1/units/"+h.units["platform"].ID, map[string]any{"name": "Mine"}); r.StatusCode != 403 {
		t.Errorf("a manager renaming a unit: %d", r.StatusCode)
	}
	// Everyone can read the tree.
	var tree struct{ Units []org.Unit }
	rr := h.as("pat").get("/api/v1/units")
	rr.json(t, &tree)
	if rr.StatusCode != 200 || len(tree.Units) != 5 {
		t.Errorf("tree: %d %d units", rr.StatusCode, len(tree.Units))
	}
}

func TestRolesCannotEscalate(t *testing.T) {
	h := newHarness(t)
	pat, adam := h.people["pat"].ID, h.people["adam"].ID

	t.Run("an admin cannot hand out ownership, not even to themselves", func(t *testing.T) {
		for _, id := range []string{pat, adam} {
			if r := h.as("adam").send("POST", "/api/v1/members/"+id+"/roles", map[string]any{"role": "owner"}); r.StatusCode != 403 {
				t.Errorf("admin granting owner to %s: %d", id, r.StatusCode)
			}
		}
	})
	t.Run("a manager and a member cannot grant anything", func(t *testing.T) {
		for _, who := range []string{"maya", "pat"} {
			if r := h.as(who).send("POST", "/api/v1/members/"+pat+"/roles", map[string]any{"role": "finance"}); r.StatusCode != 403 {
				t.Errorf("%s: %d", who, r.StatusCode)
			}
		}
	})
	t.Run("an owner grants and revokes, and both are audited", func(t *testing.T) {
		olivia := h.as("olivia")
		r := olivia.send("POST", "/api/v1/members/"+pat+"/roles", map[string]any{"role": "manager", "scope_unit_id": h.units["ml"].ID})
		var g org.Grant
		r.json(t, &g)
		if r.StatusCode != 201 || g.Role != "manager" {
			t.Fatalf("grant: %d %s", r.StatusCode, r.body)
		}
		if r := olivia.send("POST", "/api/v1/members/"+pat+"/roles", map[string]any{"role": "manager", "scope_unit_id": h.units["ml"].ID}); r.StatusCode != 409 {
			t.Errorf("the same grant twice: %d", r.StatusCode)
		}
		if r := olivia.send("POST", "/api/v1/members/"+pat+"/roles", map[string]any{"role": "manager"}); r.StatusCode != 422 {
			t.Errorf("a manager without scope: %d", r.StatusCode)
		}
		if r := olivia.send("POST", "/api/v1/members/"+pat+"/roles", map[string]any{"role": "wizard"}); r.StatusCode != 400 {
			t.Errorf("an unknown role: %d", r.StatusCode)
		}
		if r := olivia.send("DELETE", "/api/v1/members/"+pat+"/roles/"+g.ID, nil); r.StatusCode != 204 {
			t.Errorf("revoke: %d %s", r.StatusCode, r.body)
		}
		if r := olivia.send("DELETE", "/api/v1/members/"+pat+"/roles/"+g.ID, nil); r.StatusCode != 404 {
			t.Errorf("revoking twice: %d", r.StatusCode)
		}
		acts := strings.Join(h.auditActions(), " ")
		if !strings.Contains(acts, "role.grant:"+pat) || !strings.Contains(acts, "role.revoke:"+pat) {
			t.Errorf("audit: %s", acts)
		}
	})
	t.Run("an admin cannot take ownership away", func(t *testing.T) {
		var grants struct {
			Roles []org.Grant `json:"roles"`
		}
		r := h.as("olivia").get("/api/v1/members/" + h.people["olivia"].ID)
		r.json(t, &grants)
		var ownerGrant string
		for _, g := range grants.Roles {
			if g.Role == "owner" {
				ownerGrant = g.ID
			}
		}
		if r := h.as("adam").send("DELETE", "/api/v1/members/"+h.people["olivia"].ID+"/roles/"+ownerGrant, nil); r.StatusCode != 403 {
			t.Errorf("admin revoking owner: %d", r.StatusCode)
		}
		// Even the owner cannot remove the last owner.
		if r := h.as("olivia").send("DELETE", "/api/v1/members/"+h.people["olivia"].ID+"/roles/"+ownerGrant, nil); r.StatusCode != 409 || !strings.Contains(string(r.body), "last_owner") {
			t.Errorf("removing the last owner: %d %s", r.StatusCode, r.body)
		}
		if r := h.as("olivia").send("PATCH", "/api/v1/members/"+h.people["olivia"].ID, map[string]any{"status": "inactive"}); r.StatusCode != 409 {
			t.Errorf("deactivating the last owner: %d", r.StatusCode)
		}
	})
}

func TestAScopedAdminStaysInTheirSubtree(t *testing.T) {
	h := newHarness(t)
	// Olivia makes Maya an admin for the Platform subtree only.
	scope := h.units["platform"].ID
	if r := h.as("olivia").send("POST", "/api/v1/members/"+h.people["maya"].ID+"/roles", map[string]any{"role": "admin", "scope_unit_id": scope}); r.StatusCode != 201 {
		t.Fatalf("grant: %d %s", r.StatusCode, r.body)
	}
	maya := h.signIn("maya") // a fresh session picks up the new role

	if r := maya.send("POST", "/api/v1/members", map[string]any{"email": "p2@acme.test", "name": "P2", "unit_id": h.units["platform"].ID}); r.StatusCode != 201 {
		t.Errorf("adding inside the subtree: %d %s", r.StatusCode, r.body)
	}
	if r := maya.send("POST", "/api/v1/members", map[string]any{"email": "m2@acme.test", "name": "M2", "unit_id": h.units["ml"].ID}); r.StatusCode != 404 {
		t.Errorf("adding outside the subtree: %d", r.StatusCode)
	}
	if r := maya.send("PATCH", "/api/v1/members/"+h.people["pat"].ID, map[string]any{"unit_id": h.units["ml"].ID}); r.StatusCode != 404 {
		t.Errorf("moving a member out of the subtree: %d", r.StatusCode)
	}
	if r := maya.send("PATCH", "/api/v1/members/"+h.people["mia"].ID, map[string]any{"name": "Hijack"}); r.StatusCode != 404 {
		t.Errorf("editing someone outside the subtree: %d", r.StatusCode)
	}
	if r := maya.send("POST", "/api/v1/members/"+h.people["pat"].ID+"/roles", map[string]any{"role": "finance"}); r.StatusCode != 403 {
		t.Errorf("a scoped admin handing out a company-wide role: %d", r.StatusCode)
	}
	if r := maya.send("POST", "/api/v1/members/"+h.people["pat"].ID+"/roles", map[string]any{"role": "manager", "scope_unit_id": h.units["ml"].ID}); r.StatusCode != 404 {
		t.Errorf("a scoped admin granting a role over another subtree: %d", r.StatusCode)
	}
	if r := maya.send("POST", "/api/v1/members/"+h.people["pat"].ID+"/roles", map[string]any{"role": "manager", "scope_unit_id": h.units["platform"].ID}); r.StatusCode != 201 {
		t.Errorf("granting inside the subtree: %d %s", r.StatusCode, r.body)
	}
	if r := maya.get("/api/v1/audit"); r.StatusCode != 403 {
		t.Errorf("a scoped admin reading the whole audit log: %d", r.StatusCode)
	}
}

func TestAuditEndpoints(t *testing.T) {
	h := newHarness(t)
	for _, who := range []string{"maya", "pat", "fin"} {
		if r := h.as(who).get("/api/v1/audit"); r.StatusCode != 403 {
			t.Errorf("%s reading the audit log: %d", who, r.StatusCode)
		}
	}
	h.as("adam").send("POST", "/api/v1/units", map[string]any{"parent_id": h.units["eng"].ID, "name": "Data"})
	var out struct {
		Entries []struct {
			Seq    int64   `json:"seq"`
			Action string  `json:"action"`
			Actor  *string `json:"actor_member_id"`
		} `json:"entries"`
	}
	r := h.as("olivia").get("/api/v1/audit?limit=5")
	r.json(t, &out)
	if r.StatusCode != 200 || len(out.Entries) != 5 || out.Entries[0].Seq <= out.Entries[1].Seq {
		t.Fatalf("list: %d %s", r.StatusCode, r.body)
	}
	var found bool
	for _, e := range out.Entries {
		if e.Action == "unit.create" && e.Actor != nil && *e.Actor == h.people["adam"].ID {
			found = true
		}
	}
	if !found {
		t.Errorf("the unit.create by adam is not in %+v", out.Entries)
	}
	var v struct {
		Intact bool `json:"intact"`
	}
	r = h.as("adam").get("/api/v1/audit/verify")
	r.json(t, &v)
	if r.StatusCode != 200 || !v.Intact {
		t.Errorf("verify: %d %s", r.StatusCode, r.body)
	}
	if r := h.as("adam").get("/api/v1/audit?limit=x"); r.StatusCode != 400 {
		t.Errorf("bad limit: %d", r.StatusCode)
	}
}
